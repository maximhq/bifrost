# E2E API tests (Newman / Postman)

End-to-end API tests for the Bifrost API using Postman collections and [Newman](https://www.npmjs.com/package/newman) (CLI).

## Immediate registration of management-created provider prefixes

Folder 378 (`provider-prefix-registration`) creates fresh providers with discovery
disabled and a virtual key weighted toward a competitor. The first native chat
and streamed `/openai` Responses requests must retain the new provider prefix,
even when the upstream returns `503`. A missing-key case must return `400` without
rerouting. Each case removes its providers and virtual key.

Start the local fixture and isolated gateway described in
[Provider 5xx failover](#provider-5xx-failover-and-429-retry-hint-propagation), setting
`BIFROST_SETUP_TOKEN=provider-registration-local-token` on that gateway. Then run:

```bash
newman run tests/e2e/api/collections/provider-harness.json \
  --folder "378. Management-created provider prefixes route immediately (provider-prefix-registration)" \
  --env-var baseUrl=http://127.0.0.1:8790 \
  --env-var providerErrorFixture=1 \
  --env-var providerErrorFixtureUrl=http://127.0.0.1:8791 \
  --env-var setupToken=provider-registration-local-token \
  --timeout-request 15000 --timeout-script 15000
```

The folder is skipped unless `providerErrorFixture=1`. Inline-script regression
checks are included in `node tests/e2e/api/collections/collection-scripts.test.mjs`.

## Provider secret redaction

The API management collection's `Provider Secret Redaction` folder covers every
standard provider, including each provider's credential and alias fields. It uses
disabled keys and a synthetic canary, with no inference requests. The script tests
also compare the fixtures against the Go provider registry and secret-field definitions.

The gateway process must have this exact environment variable set before startup:

```bash
export BIFROST_SECRET_REDACTION_CANARY=synthetic-secretvar-harness-canary-0123456789
```

Run the focused checks against your test gateway:

```bash
node tests/e2e/api/collections/collection-scripts.test.mjs
newman run tests/e2e/api/collections/bifrost-api-management.postman_collection.json \
  --folder "Provider Secret Redaction" \
  --env-var base_url=http://localhost:8080 \
  --timeout-script 120000
```

For an authenticated gateway, also pass `--env-var "admin_auth_header=$ADMIN_AUTH_HEADER"`.
The folder forwards this header to its setup, assertion, and cleanup requests.
The normal API runner runs both auth modes; the release API integration job and
its local wrapper supply the canary before starting the gateway.

Each case creates a uniquely named disabled key, checks create/get/list/update/delete
responses, and verifies cleanup. Existing keys and providers are preserved; providers
created by a case are deleted afterward. Missing fields, missing references, unset or
mismatched canaries, unexpected HTTP statuses, and failed cleanup fail the test.
Use only the documented synthetic canary, never a real credential.

## Gemini call IDs and signature replay

Folder 471 uses a local Gemini fixture to force IDs that a live model rarely
returns. The first call has no ID. A later chunk supplies an explicit ID equal
to the first call's fallback. The tests replay results in reverse order and
check which call receives each signature. They also check the Chat stream role
and replay tool IDs containing punctuation through Anthropic Messages.

Run the following commands from the repository root in three terminals.
Start the fixture first.

```sh
node tests/e2e/api/runners/gemini-call-id-fixture.mjs
```

Start an isolated gateway using the dummy key and loopback endpoint.
On a fresh checkout, the gateway needs at least one file in its embedded UI
directory. The placeholder below lets it compile without building the UI.

```sh
fixture_dir=$(mktemp -d)
cp tests/e2e/api/provider_config/gemini-call-id.config.json "$fixture_dir/config.json"
mkdir -p transports/bifrost-http/ui
touch transports/bifrost-http/ui/.tmp
go run ./transports/bifrost-http -app-dir "$fixture_dir" -host 127.0.0.1 -port 18082
```

Run the entire folder in order so each replay uses its preceding response.
The collection skips these requests unless the fixture flag is set.

```sh
newman run tests/e2e/api/collections/provider-harness.json \
  --folder "471. Gemini tool call IDs and signature replay (gemini call ids)" \
  --env-var baseUrl=http://127.0.0.1:18082 \
  --env-var geminiCallIDFixture=1
```

Stop the fixture and gateway with Ctrl+C when finished.

## Azure streaming preamble fallback

These two deterministic cases use a local SSE fixture and an isolated gateway.
They make no live provider calls. Run the following commands from the repository root.

Start the fixture in one terminal:

```bash
node tests/e2e/api/runners/azure-stream-preamble-fixture.mjs
```

Start a separate gateway in another terminal:

```bash
azure_fixture_dir=$(mktemp -d)
cp tests/e2e/api/provider_config/azure-stream-preamble.config.json "$azure_fixture_dir/config.json"
go run ./transports/bifrost-http -app-dir "$azure_fixture_dir" -host 127.0.0.1 -port 8790
```

Run the cases in a third terminal:

```bash
newman run tests/e2e/api/collections/provider-harness.json \
  --folder "74. Azure streaming preamble fallback" \
  --env-var baseUrl=http://127.0.0.1:8790 \
  --env-var azureStreamPreambleFixture=1
```

The fixture emits metadata followed by an error for `preamble-error`, then returns
`hello` for the configured fallback, `preamble-success`. Azure paths (`/openai/v1/*`)
fail with a rate limit; direct OpenAI paths (`/v1/*`) fail with `server_is_overloaded`
and no HTTP status, as a real overloaded OpenAI stream does. For both providers, Chat
Completions and Responses must return only the successful attempt's events and a
terminal result.
The cases are skipped unless `azureStreamPreambleFixture=1`.

The same fixture and profile also serve folder `453. Chat->Responses streaming
commentary phase (local fixture) (#10755 / PR #10789)`: the fixture answers `gpt-5.3-codex` on the
responses route with a phase `commentary` message followed by a phase
`final_answer` message carrying the same text (or, with the
`x-bf-eh-fixture-scenario: tool-call` header, a commentary message followed by a
function call; or, with `x-bf-eh-fixture-scenario: diverge`, a commentary preamble
followed by a different final_answer text; or, with
`x-bf-eh-fixture-scenario: done-without-terminal`, a commentary preamble after
which the body ends on `[DONE]`, 20 ms after the last event, with no `response.completed`). The cases send a streaming chat completion with
`x-bf-compat: ["convert_chat_to_responses"]` and pin that the converted chat
stream contains the duplicated text once, keeps pre-tool-call commentary as
reply content, sends a divergent preamble before its final text, and still
sends a held preamble when the body ends on `[DONE]` alone. Run them
against the same fixture and gateway:

```bash
newman run tests/e2e/api/collections/provider-harness.json \
  --folder "453. Chat->Responses streaming commentary phase (local fixture) (#10755 / PR #10789)" \
  --env-var baseUrl=http://127.0.0.1:8790 \
  --env-var azureStreamPreambleFixture=1
```

Stop the fixture and isolated gateway with Ctrl+C after testing.

## Fixed-length response truncation

Folder 196 pins Content-Length validation through both native and OpenAI SDK chat streaming
routes. The local fixture sends valid SSE with `finish_reason: "stop"`, declares 100 extra
bytes, then closes without a `Connection: close` header. The gateway must emit a structured
`unexpected EOF` error. A control case with the exact body length must complete normally.
The connection-disposal regression is covered by the Go transport tests. These cases make
no live provider calls and are skipped unless `providerErrorFixture=1`.

Run from the repository root. Check that ports 8790 and 8791 are free before starting:

```bash
lsof -nP -iTCP:8790 -iTCP:8791 -sTCP:LISTEN
```

Start the fixture in one terminal:

```bash
node tests/e2e/api/runners/provider-error-fixture.mjs
```

Prepare a fresh isolated profile and start the gateway in another terminal:

```bash
mkdir -p tmp
TASK_CONTENT_LENGTH_APP_DIR=$(mktemp -d "$PWD/tmp/content-length-truncation.XXXXXX")
cp tests/e2e/api/provider_config/provider-error-fixture.config.json "$TASK_CONTENT_LENGTH_APP_DIR/config.json"
printf '%s\n' "$TASK_CONTENT_LENGTH_APP_DIR" > tmp/content-length-truncation-app-dir
printf '%s\n' '{"values":[{"key":"providerErrorFixture","value":"1","enabled":true}]}' > tmp/content-length-truncation.env.json
make dev PORT=8790 APP_DIR="$TASK_CONTENT_LENGTH_APP_DIR"
```

The isolated profile obtains pricing metadata from the fixture and uses dummy provider
keys. It does not require the backing services used by the normal integration profile.
After `/health` responds, run the three cases in a third terminal:

```bash
make run-provider-harness-test PROVIDER=openai FEATURE="content-length truncation" BASE_URL=http://localhost:8790 ENV_FILE=tmp/content-length-truncation.env.json COMPAT=off DB_VERIFY=0 SKIP_STREAM_CANCEL=1
```

Stop the fixture and isolated gateway with Ctrl+C after testing.

## Sonnet 5.5 caller request surface

These fourteen deterministic cases use a local synthetic Anthropic endpoint and an
isolated gateway. They make no live provider calls, need no key, no quota and no
subscription entitlement, and they assert **what Bifrost forwards** — a passing
case is not evidence that the live Claude API accepts any of these request shapes.
Run the following commands from the repository root.

Start the fixture in one terminal:

```bash
node tests/e2e/api/runners/anthropic-request-surface-fixture.mjs
```

Start a separate gateway in another terminal:

```bash
surface_fixture_dir=$(mktemp -d)
cp tests/e2e/api/provider_config/anthropic-request-surface.config.json "$surface_fixture_dir/config.json"
go run ./transports/bifrost-http -app-dir "$surface_fixture_dir" -host 127.0.0.1 -port 8792
```

Run the cases in a third terminal:

```bash
newman run tests/e2e/api/collections/provider-harness.json \
  --folder "288. Sonnet 5.5 caller request surface (sonnet-5-5-surface)" \
  --env-var baseUrl=http://127.0.0.1:8792 \
  --env-var anthropicRequestSurfaceFixture=1
```

Each request carries its case name in the user message. The fixture looks the case
up in `runners/lib/anthropic-request-surface.mjs`, compares the reasoning and
sampling surface it received — `thinking` and its `budget_tokens`,
`output_config.effort`, `temperature`, `top_p`, `top_k`, and the
`interleaved-thinking-2025-05-14` beta header — against the request the caller
sent, and answers 200 only on an exact match. Otherwise it answers 400 naming
every field that drifted, so a wrong forwarded request fails loudly instead of
passing on an uninspected 200.

Four cases are red before the caller-request-surface fix and green after:
`between_tools` thinking carrying a sibling `thinking.display`; `enabled` +
`budget_tokens` on both the typed path and the `claude-cli` raw path; and a
caller-sent effort. Ten are invariance controls that must pass on both trees:
bare `between_tools` on unary, streaming and `count_tokens`, the raw path's
already-correct sampling tuple, the three typed sampling cases, and
`claude-sonnet-5` keeping its adaptive rewrite, its raw-path asymmetry and its
dropped count sampling. `count_tokens` still deletes `temperature` for every
model on both paths; the count cases pin that deletion rather than change it.

The three typed sampling cases are controls rather than fixes: this model family
is adaptive-only, and the typed converter drops `temperature`/`top_p` and deletes
`top_k` for it because the provider is recorded as rejecting the three. This
change therefore leaves sampling stripped and expects the same wire stock
produces. The `sampling-raw` control still forwards all three, so the typed/raw
divergence stays visible in the table rather than being resolved in the direction
that could only add provider rejections.

The three bare `between_tools` cases are controls rather than fixes because
upstream PR #7665 landed while this change was in review: it carries
`thinking.type` through the neutral reasoning parameters, so that shape is
already forwarded. What those parameters still cannot carry is a sibling
`thinking.display`, which stock's typed path drops and its raw path forwards —
that is the one `between_tools` case still counted as a fix above: red on the
stock tree, green on this one. The `stock` column in
`runners/lib/anthropic-request-surface.mjs` records both baselines so this
distinction is checked rather than described.

Folder `118. Claude Sonnet 5.5 between_tools thinking type (between-tools)`
already covers bare `between_tools` against live providers through
`x-bf-send-back-raw-request`, and this folder does not duplicate it: its three
bare `between_tools` cases are the controls described above, and the eleven
others pin shapes folder 118 does not send — a sibling `thinking.display`, the
legacy `enabled` + `budget_tokens` form, a caller-sent effort beside a restored
thinking, and the `temperature`/`top_p`/`top_k` tuple. The two folders also
carry different feature keywords (`between-tools` and `sonnet-5-5-surface`), so
a scoped run selects one or the other.

The cases are skipped unless `anthropicRequestSurfaceFixture=1`.

The fixture's verdict logic is pure and covered offline by
`runners/lib/anthropic-request-surface.test.mjs` (`make test-harness-runner-lib`),
which drives every case three ways: the request the caller sent is accepted, each
single-field drift off it is rejected, and the body upstream forwards today is
rejected for exactly the four cases above. The same file drives the fixture's
HTTP handler directly, with no port bound, so an unknown or malformed request
target is answered 404 rather than thrown on — a throw there rejects the async
listener's promise, answers nothing, and takes the fixture down mid-folder.

## Rate limits that leave cached read tokens out

Folder `447. Rate limits that leave cached read tokens out (cached read rate limit) [SERIAL]` runs
against local synthetic Anthropic and Bedrock endpoints and an isolated gateway. It makes
no live provider calls and needs no key. The fixture answers every request with 100
uncached input tokens, 9000 cache reads, 300 cache writes and 20 output tokens: Anthropic
Messages unary or streamed on port 8801, and Bedrock Converse, ConverseStream (AWS event
stream frames), InvokeModel and InvokeModelWithResponseStream (Anthropic events in base64
`chunk` frames) over TLS on port 8804, with a plain-HTTP control port on
8805 (`GET /__connects` lists the Bedrock requests it answered). The Bedrock provider takes
endpoint overrides and a trusted CA but no plain-HTTP base URL, so the fixture mints a CA
at start and writes the gateway config with it. The fixture also serves the empty pricing
and model-parameters datasheets a fresh gateway downloads at boot (`GET /pricing.json` and
`GET /model-parameters.json` on 8801), and the config points the gateway at them, so the
run itself needs no outbound network.

The gateway config is written by the fixture from
`tests/e2e/api/provider_config/cached-read-rate-limit.config.json`, with its ports and CA filled
in. It seeds the governance through startup config: keys whose request is charged to a limit that
counts cached reads (by default, or with `exclude_cached_read_tokens: false`) and to a limit
that leaves them out, a Bedrock key charged the same way, plus two keys with a 2000-token cap,
one leaving reads out and one counting them.

Run the folder with one command from the repository root:

```bash
make run-cached-read-rate-limit-harness [BINARY=path/to/bifrost-http] [FIXTURE_PORT=8801] [HARNESS_PORT=8802]
```

The fixture listens on `FIXTURE_PORT`, its Bedrock endpoint on `FIXTURE_PORT`+3 and its control
port on `FIXTURE_PORT`+4; the gateway listens on `HARNESS_PORT`. Each run uses a fresh private
app dir: the runner (`runners/run-cached-read-rate-limit-harness.sh`) starts the fixture and
waits until it has written the gateway config, starts the gateway and waits for `/health`,
checks that the gateway it started owns the listening port, runs the folder with Newman, and
on every exit, an interrupt included, stops everything and removes the directory. It refuses
to start when any of its ports is already in use. Read the script to run one step on its own.
CI does not run the folder. The folder is tagged `[SERIAL]`: its cap cases depend on the
requests before them, so a filtered run of the provider harness (`FEATURE=`, `RERUN_FAILED=1`)
that selects any of its requests runs the whole folder.

Prerequisites, set up once while online: Node.js at the version in the repository's `.nvmrc`
(the fixture needs `crc32` from `node:zlib`, which older releases lack, and the runner refuses
a Node without it), `newman` and `newman-reporter-htmlextra` installed globally (the target
installs them with `npm install -g` when they are missing), and a gateway binary. Pass one
with `BINARY=` to skip the build; without it the target runs `make build LOCAL=1`, which needs
the Go workspace (`make setup-workspace`, once), and builds the UI with the Go module and npm
caches. The runner also uses `openssl` (the fixture mints its TLS certificates with it),
`curl`, `nc`, and `ss` or `lsof`: it checks for each before starting anything and fails by
name when one is missing. With those in place the run needs no provider credentials and no
outbound access.

Each case reads a key's counters from memory (`?from_memory=true`), sends one request,
polls until the request is counted, and asserts what each limit charged: the gross for a
limit that counts cached reads, the gross minus the reads for one that leaves them out,
and one request on both. The cap cases admit three requests under a cap that leaves
reads out and refuse the second request under the same cap counting them. The Bedrock
cases send native `/bedrock` Converse, ConverseStream, InvokeModel and
InvokeModelWithResponseStream (thinking on for both Invoke cases, so the provider calls
InvokeModel and InvokeModelWithResponseStream upstream), re-read each stream's counters
two seconds after it was counted to show it was charged once, and read the fixture's control port to show each
case reached its own runtime API. The set-through-the-API cases create a key through the
governance API whose own limit leaves reads out and whose Anthropic provider limit names no
flag, then update it twice: caps only on the key limit (the flag is kept) with the flag set on
the provider limit, then an explicit `false` on the key limit with caps only on the provider
limit. After each write they read each limit's flag from memory and check that one request is
charged gross minus reads to each limit that leaves reads out and gross to the other; the key
is deleted at the end. The new-provider-config cases, after the Bedrock call count, create a
key with no provider configs and add a Bedrock provider config through an update whose rate
limit names only `exclude_cached_read_tokens`: no limit is stored. A later update gives that
config a cap without the flag, and one Converse request is charged the gross, cached reads
included. The cap cases
need unused caps, which each run of the target provides with its fresh gateway. The cases are skipped unless
`cachedReadRateLimitFixture=1`. The fixture's handler is covered offline by
`runners/lib/cached-read-rate-limit.test.mjs` (`make test-harness-runner-lib`).

## Extra-content-only stream deltas

Folder 266 pins that OpenAI-compatible chat streams forward chunks whose delta carries only
`extra_content`. The fixture model `upstream-extra-content` streams `hello`, one
`extra_content`-only delta before `finish_reason: "stop"`, and one after it. On the native and
OpenAI SDK chat routes, both payloads must arrive in order and the stream must still end with
`finish_reason` and `[DONE]`. These cases make no live provider calls and are skipped unless
`providerErrorFixture=1`.

Start the fixture and the isolated gateway as in
[Fixed-length response truncation](#fixed-length-response-truncation), then run:

```bash
make run-provider-harness-test PROVIDER=openai FEATURE="extra content deltas" BASE_URL=http://localhost:8790 ENV_FILE=tmp/content-length-truncation.env.json COMPAT=off DB_VERIFY=0 SKIP_STREAM_CANCEL=1
```

## Provider-reported zero cost

Folder 391 pins that a provider's zero `usage.cost` reaches the client as
`"cost": {"total_cost": 0}` and not as `"cost": {}`. The fixture model `upstream-zero-cost`
answers like `upstream-ok` and reports `usage.cost: 0`. The native `/v1/chat/completions` cases
check the non-streaming response and the streamed usage chunk; the OpenAI SDK route case checks
that the bare `cost: 0` is still there. These cases make no live provider calls and are skipped
unless `providerErrorFixture=1`.

Start the fixture and the isolated gateway as in
[Fixed-length response truncation](#fixed-length-response-truncation), then run:

```bash
make run-provider-harness-test PROVIDER=openai FEATURE="zero provider cost" BASE_URL=http://localhost:8790 ENV_FILE=tmp/content-length-truncation.env.json COMPAT=off DB_VERIFY=0 SKIP_STREAM_CANCEL=1
```

## Streams the provider fails bill nothing

Folder 430 pins that the turn a provider fails mid-stream is not billed for the usage it
reported before failing. Three things on such an error are still accounted: the finished
earlier turns of an injected-tool loop, usage the error itself already carries, and a stored
run a background create started, which job accounting settles once. The fixture model
`upstream-usage-truncated` is priced in the fixture's datasheet; streamed, it sends `hello` and a
usage frame, then ends with no `finish_reason` and no `[DONE]`, which the gateway reports as a
truncated upstream stream. On the native and OpenAI SDK chat routes the log row must be an error
with no cost. The control case requests the same model without streaming and must be logged with
cost 0.012, which proves the price loaded. Only a turn Bifrost ended (client cancellation, the
request deadline, an idle timeout, a line over the reader's size limit) bills the usage reported so far; `run-stream-cancellation.mjs`
covers cancellation. These cases make no live provider calls and are skipped unless `providerErrorFixture=1`.

The cases read `/api/logs`, so the gateway needs the setup token the augmented collection sends.
Start the fixture as in [Fixed-length response truncation](#fixed-length-response-truncation),
start the gateway with `BIFROST_SETUP_TOKEN=bifrost-e2e-setup-token` in front of its `make dev`
line, then run:

```bash
make run-provider-harness-test PROVIDER=openai FEATURE="stream failure billing" BASE_URL=http://localhost:8790 ENV_FILE=tmp/content-length-truncation.env.json COMPAT=off DB_VERIFY=0 SKIP_STREAM_CANCEL=1
```

## Provider-reported zero cost

Folder 440 pins that a provider's zero `usage.cost` reaches the client as
`"cost": {"total_cost": 0}` and not as `"cost": {}`. The fixture model `upstream-zero-cost`
answers like `upstream-ok` and reports `usage.cost: 0`. The native `/v1/chat/completions` cases
check the non-streaming response and the streamed usage chunk; the OpenAI SDK route case checks
that the bare `cost: 0` is still there. These cases make no live provider calls and are skipped
unless `providerErrorFixture=1`.

Start the fixture and the isolated gateway as in
[Fixed-length response truncation](#fixed-length-response-truncation), then run:

```bash
make run-provider-harness-test PROVIDER=openai FEATURE="zero provider cost" BASE_URL=http://localhost:8790 ENV_FILE=tmp/content-length-truncation.env.json COMPAT=off DB_VERIFY=0 SKIP_STREAM_CANCEL=1
```

## Provider 5xx failover and 429 retry-hint propagation

These deterministic cases use a local HTTP fixture and an isolated gateway. They make no live
provider calls. Run the following commands from the repository root.

Start the fixture in one terminal:

```bash
node tests/e2e/api/runners/provider-error-fixture.mjs
```

Start a separate gateway in another terminal:

```bash
error_fixture_dir=$(mktemp -d)
cp tests/e2e/api/provider_config/provider-error-fixture.config.json "$error_fixture_dir/config.json"
go run ./transports/bifrost-http -app-dir "$error_fixture_dir" -host 127.0.0.1 -port 8790
```

Run the cases in a third terminal:

```bash
newman run tests/e2e/api/collections/provider-harness.json \
  --folder "154. Provider 5xx failover and 429 retry-hint propagation (provider error fixture)" \
  --env-var baseUrl=http://127.0.0.1:8790 \
  --env-var providerErrorFixture=1
```

The fixture answers by model name: `upstream-500` returns HTTP 500, `upstream-503` returns HTTP 503,
`upstream-429` returns 429 with `Retry-After: 7`, `upstream-429-ms` returns 429 with
`retry-after-ms: 2500`, `upstream-ok` returns a chat completion, and `upstream-slow` returns the
same completion after two seconds. A request with `"stream": true` that a model answers with a
completion gets it as server-sent chunks ending in `data: [DONE]`. Bifrost does not emit a
`Retry-After` HTTP header; it carries the provider hint in the error body as
`extra_fields.retry_after_ms`, which the cases assert. The fixture also counts hits per model
(`GET /__hits`, `POST /__reset`), so a failover case can prove the primary was tried once and the
fallback once. A model may carry a `~tag` suffix (`upstream-500~run-1-a1`): the part before `~`
picks the behaviour and the hit is counted under the full name, so a case counts its own attempts.
`test-key` is the only credential it accepts: a request whose `Authorization` header carries any
other bearer is refused with 401, as a provider refuses a caller's direct key.

The fixture also answers `POST /v1/audio/transcriptions` the way OpenAI answers audio with no
speech: `upstream-transcribe-empty` returns 200 with an empty body and `upstream-transcribe-newline`
returns 200 with `"\n"`, whatever the `response_format`. Folder 341 runs on these, so swap its name
into `--folder` above to run it.
The same gateway config also registers an Azure key; the fixture answers model `azure-filtered` on
`/openai/v1/chat/completions` with Azure `prompt_filter_results` and per-choice `content_filter_results`,
which is how the dropped-annotation defect was measured.
The cases are skipped unless `providerErrorFixture=1`.

Cases 154.9 and 154.10 (`anthropic error code`) use the same isolated profile's Anthropic key.
The fixture answers `/v1/messages` for `upstream-anthropic-error-code` with an
Anthropic-style HTTP 429 envelope containing `error.code: "quota_exceeded"`.
Case 154.9 sends `POST /v1/chat/completions` and case 154.10 sends `POST /v1/responses`
through Bifrost; both assert the outward 429, code, type and message. They require no
live provider credentials. `/anthropic/v1/messages` has no case: Anthropic's own error
envelope has no `code` field, so that route drops the code by design.

Validate and select just these cases from the repository root:

```bash
mkdir -p tmp
node tests/e2e/api/runners/augment-provider-harness.mjs --source tests/e2e/api/collections/provider-harness.json --out tmp/anthropic-error-code-augmented.json
node tests/e2e/api/runners/filter-collection.mjs --source tmp/anthropic-error-code-augmented.json --out tmp/anthropic-error-code-filtered.json --provider anthropic --feature "anthropic error code"
```

With the fixture and isolated gateway started as above, run:

```bash
newman run tmp/anthropic-error-code-filtered.json \
  --env-var baseUrl=http://127.0.0.1:8790 \
  --env-var providerErrorFixture=1
```

The fixture also serves the two datasheets a fresh gateway downloads on first start (the config's `framework.pricing` URLs point at it), including the model-parameters row that makes `gpt-5-pro` Responses-only, which is what makes folder 160's chat request convert. The run therefore needs no network. Starting the gateway with `HTTPS_PROXY=http://127.0.0.1:9` is a cheap proof: loopback is exempt from proxying, so only an accidental external call would fail.

Stop the fixture and isolated gateway with Ctrl+C after testing.

Folder 185 (`routing-error-fixture`) uses the same fixture for routing cases that need an upstream to
fail on demand: a 500 retried three times, a first token held past a 500ms deadline, a caller key
the upstream refuses. Its rows create their own run-scoped providers whose base URL is the fixture,
and need the management API, governance, the logs and the gateway's OpenAI key, so they run against
an ordinary gateway rather than the isolated one, for example the python integration profile on
port 8080, with the fixture running next to it:

```bash
newman run tests/e2e/api/collections/provider-harness.json \
  --folder "185. Routing retries, first-token cutoffs and refused keys against the provider error fixture (routing-error-fixture)" \
  --env-var baseUrl=http://127.0.0.1:8080 \
  --env-var providerErrorFixture=1 \
  --env-var providerErrorFixtureUrl=http://127.0.0.1:8791 \
  --env-var openaiKey="$OPENAI_API_KEY"
```

When the gateway needs a setup token for its management API, run the folder through
`make run-provider-harness-test FEATURE=routing-error-fixture ENV_FILE=<an environment setting
providerErrorFixture=1>` instead, which adds the token to every management call.

## Vertex endpoint selection and header forwarding

These deterministic cases use a local TLS-intercepting proxy and an isolated gateway. No traffic
leaves the machine and no Google credentials are used. Vertex hardcodes `https://<host>/...`, so the
fixture is the gateway's HTTP proxy: it mints a throwaway CA, terminates TLS for whatever host the
gateway CONNECTs to, records the decrypted request, and answers with a canned Gemini or Claude body.

Start the fixture; it writes the gateway config (one Vertex key per region, a service account whose
`token_uri` points back at the fixture, and the proxy plus the CA the gateway must trust):

```bash
vertex_fixture_dir=${TMPDIR:-/tmp}/bifrost-vertex-fixture
mkdir -p "$vertex_fixture_dir"
node tests/e2e/api/runners/vertex-endpoint-fixture.mjs --app-dir "$vertex_fixture_dir" --port 8792
```

Start an isolated gateway on that directory in another terminal (a shell variable does not carry across
terminals, so set the same path there first):

```bash
vertex_fixture_dir=${TMPDIR:-/tmp}/bifrost-vertex-fixture
go run ./transports/bifrost-http -app-dir "$vertex_fixture_dir" -host 127.0.0.1 -port 8793
```

Run the cases in a third terminal:

```bash
newman run tests/e2e/api/collections/provider-harness.json \
  --folder "161. Vertex endpoint selection and header forwarding (vertex endpoint fixture)" \
  --env-var baseUrl=http://127.0.0.1:8793 \
  --env-var vertexEndpointFixture=1
```

Keys are picked with `x-bf-api-key`. The cases assert the host, the `locations/<region>` path segment
and the headers Vertex would have received: global, `us`/`eu` multi-region, `us-east5`, a regional key
that stays single-region for Gemini, Claude promoted to the `us` pool from an unpinned
`us-central1` key and kept on `us-central1` with `force_single_region`, the OAuth token path, the
service-tier shared request type header (global endpoint only), and extra-header forwarding, which
is how Provisioned Throughput spend-limit ids (`x-goog-spend-limit-id`) are sent.
The fixture also serves the pricing and model-parameters datasheets a fresh gateway downloads on first start. The model-parameters row `claude-opus-4-7: { provider: vertex, vertex_multi_region_only: true }` is load-bearing: the promotion from an unpinned `us-central1` key to the `us` pool (161.7) is decided by that catalog flag, so without it exactly that case fails. As with the Bedrock fixture, start the gateway with `HTTPS_PROXY=http://127.0.0.1:9` to prove nothing leaves the machine.

The cases are skipped unless `vertexEndpointFixture=1`.

Stop the fixture and isolated gateway with Ctrl+C after testing.

## Bedrock passthrough for operations without native routes

These deterministic cases use a local TLS fixture and an isolated gateway. No traffic leaves the
machine and no AWS credentials are used. The Bedrock provider honours per-service endpoint overrides and
a trusted CA but not `proxy_config`, so the fixture is a TLS server the gateway is pointed at directly.
It overrides every Bedrock service endpoint, and serves empty pricing datasheets, so the gateway
starts offline.

Start the fixture; it writes the gateway config (one Bedrock key with throwaway credentials in
`us-west-2`, the endpoint overrides, and the fixture CA as `network_config.ca_cert_pem`):

```bash
bedrock_fixture_dir=${TMPDIR:-/tmp}/bifrost-bedrock-fixture
mkdir -p "$bedrock_fixture_dir"
node tests/e2e/api/runners/bedrock-endpoint-fixture.mjs --app-dir "$bedrock_fixture_dir" --port 8794
```

Start an isolated gateway on that directory in another terminal, setting `bedrock_fixture_dir` to the same
path there first. Set `HTTPS_PROXY` to a dead port as a
tripwire: the Bedrock client honours it and loopback is exempt, so only an accidental external call
would fail, and it would fail closed:

```bash
bedrock_fixture_dir=${TMPDIR:-/tmp}/bifrost-bedrock-fixture
HTTPS_PROXY=http://127.0.0.1:9 HTTP_PROXY=http://127.0.0.1:9 \
  go run ./transports/bifrost-http -app-dir "$bedrock_fixture_dir" -host 127.0.0.1 -port 8797
```

Run the cases in a third terminal:

```bash
newman run tests/e2e/api/collections/provider-harness.json \
  --folder "162. Bedrock passthrough for operations without native routes (bedrock passthrough fixture)" \
  --env-var baseUrl=http://127.0.0.1:8797 \
  --env-var bedrockEndpointFixture=1
```

`/bedrock_passthrough` forwards exactly InvokeAgent, knowledge-base Retrieve (both
bedrock-agent-runtime, fixture port 8796) and ApplyGuardrail (bedrock-runtime, fixture port 8798). The
cases assert the request is SigV4 signed by the gateway for the key region, that caller credentials are
not forwarded, that the upstream body, status, `Content-Type` and `X-Amzn-*` headers return verbatim,
and that every other path, a traversal and a non-POST method are refused before any request is built. A traversal path is normalized by the HTTP server to a path outside the allow-list, so 162.6 asserts the allow-list refusal; the identifier validators for encoded dots are pinned by the Go tests.
InvokeAgent is streamed: the fixture's `AGENTSLOW001` agent sends five event-stream pieces one second apart, and the fixture gateway sets `default_request_timeout_in_seconds` to 3 seconds. For a streaming request that setting bounds the connection, the request write and the wait for response headers; once headers arrive, `stream_idle_timeout_in_seconds` governs the body. So 162.12 shows that a run longer than 3 seconds is not cut off by a total-duration cap and that every piece arrives. It does not by itself show incremental delivery; the Go tests in `core/providers/bedrock/passthrough_test.go` pin that.
162.13 pins the other half of that rule: the fixture's `STREAMSLOWKB` knowledge base takes 4 seconds to answer a Retrieve, and because Retrieve is a plain request/response call (even with the word `stream` in its id) the 3 second request timeout cuts it off with a 500 whose error says the deadline was exceeded, instead of streaming the answer through.
162.16 creates a batch on the fixture key `bedrock-batch-profile`, whose `arn` is an application inference profile prefix and whose alias `batch-profile` names the bare profile ID. The fixture answers `POST /model-invocation-job` and the job read that follows, and the case asserts the job's `modelId` is the full profile ARN, which `CreateModelInvocationJob` requires.
The cases are skipped unless `bedrockEndpointFixture=1`.

Stop the fixture and isolated gateway with Ctrl+C after testing.

## Workload identity federation

These deterministic cases run Anthropic Workload Identity Federation end to end against a local
stand-in for the token endpoint and the Messages API. They make no live call and need no key and no
federation rule. Folder 297 pins what real Anthropic answers to an unregistered federation; this
folder pins the success path, the token lifecycle and the failure modes. Run the following commands
from the repository root.

The gateway reads identity token files only from `BIFROST_OIDC_ALLOWED_CREDENTIAL_DIRS`, an
environment variable on purpose, so the cases run on their own gateway rather than on `make dev`.

Start the fixture in one terminal. It writes the identity token files the config names under
`tmp/wif-fixture`, so start it before the gateway:

```bash
node tests/e2e/api/runners/wif-fixture.mjs
```

Start a separate gateway in another terminal:

```bash
wif_dir=$(pwd)/tmp/wif-fixture
wif_app_dir=$(mktemp -d)
sed "s#__WIF_FIXTURE_DIR__#$wif_dir#g" tests/e2e/api/provider_config/workload-identity.config.json > "$wif_app_dir/config.json"
BIFROST_OIDC_ALLOWED_CREDENTIAL_DIRS="$wif_dir/tokens" WIF_FIXTURE_TOKEN_FILE="$wif_dir/tokens/config-file.jwt" \
  go run ./transports/bifrost-http -app-dir "$wif_app_dir" -host 127.0.0.1 -port 8801
```

Run the cases in a third terminal:

```bash
newman run tests/e2e/api/collections/provider-harness.json \
  --folder "298. Workload identity federation against a local token endpoint (workload identity fixture)" \
  --env-var baseUrl=http://127.0.0.1:8801 \
  --env-var workloadIdentityFixture=1
```

Every provider in the config is an `anthropic`-based custom provider whose base URL is the fixture's
`/anthropic` profile. The main key, `wif-config-file`, reads its token from a file named by an `env.`
reference, the shape a Kubernetes deployment uses. The other keys each pin one behaviour, chosen by
an `fx` claim inside their identity token: a denied or unavailable exchange, a 200 without a token,
a redirect, a file outside the allowlist, a rotating file and a single-use (`jti`) file. Cases that
need a cold credential add a run-scoped inline key and select it with `x-bf-api-key`.

Assertions read what the fixture recorded for an identity (`GET /__wif/hits?sub=...`): exchanges,
the assertion each one presented, the API routes it reached, and the credential and betas each call
carried. Cases compare counts before and after, so they rerun against a warm gateway. Three cases
wait for a short-lived token to reach its refresh window, so the folder takes about 30 seconds.

The fixture's logic is in `runners/lib/wif-fixture.mjs` and is covered offline by
`runners/lib/wif-fixture.test.mjs` (`make test-harness-runner-lib`): it refuses what Anthropic
refuses (an exchange without both betas, a reused single-use token, a bearer without the OAuth beta
or beside `x-api-key`), so a green case means the gateway sent what the real endpoint accepts.
Another provider gaining workload identity adds a profile there, its providers to the config, and
cases to the folder named after it.

The cases are skipped unless `workloadIdentityFixture=1`.

Stop the fixture and isolated gateway with Ctrl+C after testing.

## Relay harness

`collections/relay-harness.json` covers Relays (`/relay/{name}/{path}`) end to end: access grants,
routes and header matchers, pricing and units, budgets and rate limits, body overrides, async jobs,
upstream auth, streaming, timeouts, Relay Logs and the management API. **Generated, not committed:**
`runners/build-relay-harness.mjs` builds it from the case modules in `runners/relay-harness/` (one
per topic) and the shared builders and tables in `runners/lib/relay-harness.mjs`. Add or change a
relay case there.

`runners/individual/run-newman-relay-harness-tests.sh` generates the collection, starts the relay
upstream fixture (`runners/relay-upstream-fixture.mjs`, port 8783) and boots its own Bifrost on the
`harness-relay-*` relays of `tests/integrations/python/config.json`, so it calls nothing outside
this machine. Folders run in order and share counters and logs.

```bash
make run-relay-harness-test                                   # builds tmp/bifrost-http first
make run-relay-harness-test BINARY=tmp/bifrost-http FOLDER="Access: relay grants on virtual keys"
make run-relay-harness-test HARNESS_PORT=8794 FIXTURE_PORT=8783
node runners/build-relay-harness.mjs --out /tmp/relay-harness.json   # generate only
node runners/lib/relay-harness.test.mjs
```

## OpenAI free-only policy refusals

Folder `620. OpenAI free-only policy refusals (openai free-only fixture)` pins the governance
`openai_free_only` policy end to end with no OpenAI account and no outbound traffic. The fixture is
the gateway's TLS-intercepting proxy for `api.openai.com` and `api.anthropic.com`: it records each
decrypted request and answers the Responses input-token counter, Chat Completions and Responses.
It writes the gateway config (an OpenAI key on the free-only allowlist, one that is not, an
Anthropic key, and the governance plugin with its ledger inside the app dir):

```bash
free_only_dir=${TMPDIR:-/tmp}/bifrost-free-only-fixture
mkdir -p "$free_only_dir"
node tests/e2e/api/runners/openai-free-only-fixture.mjs --app-dir "$free_only_dir" --port 8810
```

Start an isolated gateway on that directory in another terminal, then run the folder:

```bash
free_only_dir=${TMPDIR:-/tmp}/bifrost-free-only-fixture
go run ./transports/bifrost-http -app-dir "$free_only_dir" -host 127.0.0.1 -port 8811
newman run tests/e2e/api/collections/provider-harness.json \
  --folder "620. OpenAI free-only policy refusals (openai free-only fixture)" \
  --env-var baseUrl=http://127.0.0.1:8811 \
  --environment "$free_only_dir/harness-environment.json"
```

The fixture pins the policy start to 2099-01-01, so the ledger admits nothing on any run date. A request that
passes every policy check is refused by the ledger with `free_only_allowance`, the same terminal
refusal an exhausted allowance returns, and Responses consults the input-token counter first. Every
case expects a `403` with a `free_only_*` code and checks the fixture received no inference request:
Chat Completions and Responses (unary and streamed), a function tool and a replayed tool result
(the offer excludes tool use), a model outside the allowlist, a key outside `allowed_key_ids`, a paid
Anthropic fallback, an embedding and realtime client secrets. A control checks that an Anthropic
request is still served. Start each run from a fresh app dir.

## Relay and log-store matrix

`runners/run-log-store-matrix.mjs` checks that relays behave as documented and that relay rows
follow every logging setting the way LLM rows do, on every log store. It is hermetic: every
upstream is a local server (an echo LLM provider, a programmable relay upstream, an HTTPS twin,
local HTTP and SOCKS5 proxies, and an S3-compatible bucket), so it needs no keys and makes no
paid calls.

```bash
make run-log-store-matrix POSTGRES_URL=postgresql://bifrost:bifrost_password@localhost:5432/postgres PARALLEL=3
make run-log-store-matrix BINARY=tmp/bifrost-http CELLS=sqlite SUITES=pricing,proxy SKIP_CONTENT_MATRIX=1
```

It boots one gateway per log-store cell, because the store is read at boot only:

| Cell | Log store |
|---|---|
| `sqlite`, `postgres` | RDB store |
| `sqlite+s3`, `postgres+s3` | Hybrid store over `lib/fake-s3.mjs` |
| `sqlite+s3-exclude-types` | Hybrid, `relay` and `chat_completion` in `object_storage_exclude_request_types` |
| `sqlite+s3-exclude-fields` | Hybrid, `request_body` in `object_storage_exclude_fields` |
| `postgres+s3-multi-region` | Two gateways (`eu`, `us`) on one Postgres database, a fake S3 bucket each, listed as each other's `object_storage_peers` |

Postgres cells need `POSTGRES_URL` (an admin connection; each cell gets a fresh database) and are
skipped without it.

The `postgres+s3-multi-region` cell runs `run-multi-region-matrix.mjs` instead of the suites below. It
is the cross-process twin of the `TestHybridMultiStore_*` tests in `framework/logstore`: a chat and a
relay request are logged on one gateway, then read, listed and deleted through the other. The reads
must return content only the origin object holds (an earlier chat turn, a relay body tail past the
2 KiB database preview), the reader's bucket must stay empty, and the deletes must remove the objects
from the origin bucket. Both directions run, and each gateway's startup log must not report its peer
as unreachable. It needs `POSTGRES_URL` because the two processes share one logs database.

Against every other cell it runs:

- `run-content-logging-matrix.mjs`: every combination of client, virtual key, per-request
  header and OTel connector content settings. Each case sends an LLM request and a relay request
  on the same key and header, and the relay row must keep or drop content exactly as its LLM twin,
  checked through the API and in the raw `logs` and `relay_logs` rows.
- `run-relay-matrix.mjs`: the relay suites below. Run it alone against any gateway with
  `BIFROST_E2E_BASE_URL` (and `--suites`).

| Suite | Covers |
|---|---|
| `pricing` | Every usage mapping (source, measure, rate, fee, block, minimum, reported cost, `ignore_upstream_cost`) through an inherit, an override and a waive route, checked against an independent reference of the pricing rules (`lib/relay-matrix.mjs`) |
| `streaming` | Route `stream` flag, `streaming.paths` and upstream content type, with SSE last-value usage and byte-priced bodies |
| `billing` | Method, `billable` flag and upstream status |
| `routes` | Path globs, header matchers, operator headers, route order, disabled routes, `skip_route_check` |
| `auth` | `bearer`, `header`, `query`, `basic`, `none`, `aws_sigv4`, extra headers, credential stripping |
| `governance` | Grants, inactive and unknown keys, inference auth, attribution parity with LLM rows, budgets and request limits at key, team and customer level, the request counter LLM and relay traffic share |
| `settings` | `logging_headers`, `x-bf-lh-*`, `x-bf-dim-*`, key metadata, session ids, user agent and app, `hide_deleted_virtual_keys_in_filters`, query-string redaction, each compared with an LLM row |
| `logsapi` | Shared filters, stats, histogram bucket sizes, sort, paging and delete on `/api/logs` and `/api/relay-logs` |
| `network` | Timeouts, stream idle timeout, redirects, TLS with a private CA, unreachable upstreams, a reply past the old 64 MiB cap, a caller that hangs up mid-stream |
| `proxy` | A relay's `proxy_config` (`http`, `socks5`, `none`, credentials, an HTTPS upstream through CONNECT) and the inherited global proxy |
| `hybrid` | Offload, previews, hydration, hidden retention (a failed hidden request keeps a trimmed error in its row and the full one in its object), exclusions and deletes, each compared with an LLM row (hybrid cells only) |

A parity check that differs by design is listed in `KNOWN_GAPS` (`lib/relay-matrix.mjs`) and
reports `GAP`; a listed gap that stops reproducing fails the run as `STALE`. The squid, stunnel
and microsocks proxy matrix (`make run-e2e-api PROXY=1`) also sends the relay harness's proxy
pillar row through every proxy cell, with the profile's relays given each cell's proxy.

## Contents

### V1 Endpoint Tests

| Path | Description |
|------|-------------|
| `bifrost-v1-complete.postman_collection.json` | Postman collection: all `/v1` endpoints (models, chat, completions, responses, embeddings, audio, images, count tokens, batches, files, containers, MCP) |
| `bifrost-v1.postman_environment.json` | Optional/legacy Postman environment (OpenAI). `run-newman-inference-tests.sh` uses **BIFROST_*** environment variables as the fallback when no provider-specific env file is passed (see script and `--help`). |
| `run-newman-inference-tests.sh` | Script to run the V1 collection with Newman (single provider or all providers). |

### Integration Endpoint Tests

| Path | Description |
|------|-------------|
| `bifrost-openai-integration.postman_collection.json` | OpenAI integration endpoints: `/openai/v1/*`, `/openai/*`, `/openai/deployments/*` (38 requests) |
| `bifrost-anthropic-integration.postman_collection.json` | Anthropic integration endpoints: `/anthropic/v1/*` (13 requests) |
| `bifrost-bedrock-integration.postman_collection.json` | Bedrock integration endpoints: `/bedrock/model/*`, `/bedrock/files/*`, `/bedrock/model-invocation-*` (13 requests, including List Objects S3 ListObjectsV2). Auth via request headers set from collection/environment variables. |
| `bifrost-composite-integrations.postman_collection.json` | Composite integrations: GenAI, Cohere, LiteLLM, LangChain, PydanticAI, Health (21 requests) |
| `run-newman-openai-integration.sh` | Script to run OpenAI integration tests |
| `run-newman-anthropic-integration.sh` | Script to run Anthropic integration tests |
| `run-newman-bedrock-integration.sh` | Script to run Bedrock integration tests |
| `run-newman-composite-integration.sh` | Script to run composite integration tests |
| `run-all-integration-tests.sh` | Master script to run all integration test suites |

### Model Catalog Wiring Tests

| Path | Description |
|------|-------------|
| `collections/bifrost-model-catalog-wiring.postman_collection.json` | Generated collection asserting that management-API mutations (add/update/delete provider and key, toggle key, alias) propagate into the model catalog read endpoints. **Generated — do not hand-edit.** |
| `runners/build-model-catalog-wiring.mjs` | Generator for the collection above. Holds the scenario spec (the source of truth) and emits the JSON. |
| `runners/individual/run-newman-model-catalog-wiring-tests.sh` | Script to run the model-catalog wiring collection; `--binary` boots a clean server for the run. |

### Routing Wiring Tests

| Path | Description |
|------|-------------|
| `collections/bifrost-routing-wiring.postman_collection.json` | Generated collection for the routing path: how virtual keys, key and catalog gates, aliases, routing rules, fallbacks and governance load balancing pick the provider, model and key a request takes, the error on a refusal, and the stored log and routing trail. **Generated: do not hand-edit.** |
| `runners/build-routing-wiring.mjs` | Generator for the collection above; its scenario table is the source of truth. |
| `runners/individual/run-newman-routing-wiring-tests.sh` | Script to run the routing wiring collection; `--binary` boots a clean server for the run. |
| `runners/lib/clean-bifrost.sh` | Boots that clean server for both wiring runners: no providers, sqlite stores in a throwaway app dir. |

### Semantic Cache Wiring Tests

| Path | Description |
|------|-------------|
| `collections/bifrost-semantic-cache-wiring.postman_collection.json` | Generated collection covering the `semantic_cache` plugin end to end on one vector store: plugin management, direct and semantic caching on every cacheable request type, streams, per-request headers, the clear endpoints, `x-bifrost-cache-*` response headers, identity scoping and the logs. **Generated — do not hand-edit.** |
| `runners/build-semantic-cache-wiring.mjs` | Generator for the collection above. Its folders are the scenario table and the source of truth. |
| `runners/lib/semantic-cache-wiring.mjs` | Assertion library embedded in the collection: cache_debug outcomes, SSE parsing, header and log checks, polled reads. Unit tests: `runners/lib/semantic-cache-wiring.test.mjs`. |
| `runners/individual/run-newman-semantic-cache-wiring-tests.sh` | Boots one clean server per vector store (Redis, Weaviate, or both concurrently) and runs the collection against each. |

### Shared Resources

| Path | Description |
|------|-------------|
| `provider_config/` | Per-provider Postman env `.json` files (`bifrost-v1-openai.postman_environment.json`, etc.). Reused across all collections. |
| `provider-capabilities.json` | Provider capability matrix: per-provider map of booleans (e.g. `chat_completions: true`, `embedding: false`) for batch, file, container, embedding, speech, transcription, image. Derived from `core/providers/*/provider.go` NewUnsupportedOperationError. Used by integration collections to skip unsupported requests when run with all providers. |
| `collections/smoke-manifest.json` | Curated ~100-request smoke selection for `make smoke-provider-harness-test` (see [Provider Harness Smoke Set](#provider-harness-smoke-set)). Hand-maintained; guarded offline by `runners/lib/smoke-manifest.test.mjs`. |
| `fixtures/` | Sample files for multipart requests: `sample.mp3`, `sample.jsonl`, `sample.txt` |
| `setup-plugin.sh` | Builds the hello-world plugin for API Management plugin tests. Run automatically by API Management and all-integration runners. |
| `setup-mcp.sh` | Starts the test MCP server (`examples/mcps/http-no-ping-server`) on http://localhost:3001/ so Add/Update/Delete MCP Client tests can pass. Run automatically by API Management and all-integration runners. |
| `newman-reports/` | Test reports organized by collection type (e.g., `openai-integration/`, `anthropic-integration/`). HTML/JSON reports when using `--html` / `--json`. |

## Prerequisites

- [Newman](https://www.npmjs.com/package/newman): `npm install -g newman`
- Bifrost server running (e.g. `http://localhost:8080`) with at least one provider configured (API keys, etc.)

## Test infrastructure setup

Before running **API Management** or **all integration** tests, the runners optionally run:

- **`setup-plugin.sh`** – Builds `examples/plugins/hello-world` into `build/hello-world.so` (native OS/arch). If the plugin fails to build, plugin tests may fail with "plugin not found" / "failed to load"; those failures are treated as expected when the plugin is missing.
- **`setup-mcp.sh`** – Builds and starts the test MCP server (`examples/mcps/http-no-ping-server`) on **http://localhost:3001/** so the collection’s test MCP client (connection string `http://localhost:3001/`) can connect. If the server is already listening on 3001 or the script is skipped, MCP client tests accept 404/500 as fallback.

Both are called automatically by `runners/run-newman-api-tests.sh` and `runners/run-all-integration-tests.sh`.

To run setup manually (from this directory):

```bash
./setup-plugin.sh
./setup-mcp.sh
```

No Weaviate/cache setup is required: tests accept 405 for unimplemented cache endpoints.

## Run tests

From this directory (`tests/e2e/api`):

### V1 Endpoint Tests

```bash
# Run for all providers in parallel (each provider_config/bifrost-v1-*.postman_environment.json except sgl and ollama)
./runners/run-newman-inference-tests.sh

# Run for a single provider (by name or path to .json env)
./runners/run-newman-inference-tests.sh --env openai
./runners/run-newman-inference-tests.sh --env provider_config/bifrost-v1-openai.postman_environment.json

# Options
./runners/run-newman-inference-tests.sh --help
./runners/run-newman-inference-tests.sh --folder "Chat Completions"
./runners/run-newman-inference-tests.sh --html --verbose
```

### Provider Harness Smoke Set

The full provider harness runs ~1900 requests after augmentation. For a
pre-release or pre-merge check, run the curated smoke set instead:

```bash
make smoke-provider-harness-test                       # ~100 requests, all 8 providers
make run-provider-harness-test SMOKE=1                 # identical
make run-provider-harness-test SMOKE=1 PROVIDER=bedrock  # smoke set, one fork
make run-provider-harness-test SMOKE=path/to/other.json  # a different manifest
```

The selection lives in `collections/smoke-manifest.json`, grouped into five
pillars, each with an `intent` saying what it buys:

| Pillar | Picks | Covers |
|---|---:|---|
| `cache-parity` | 32 | Round 34 direct-vs-Bifrost cache anchor, Round 35 cross-provider matrix, content-block `cache_control` / `cachePoint`, OpenRouter pass-through |
| `reasoning-tools-interleave` | 24 | Folder 46's three-turn reasoning × tool-call chains, plus chat→responses tool replay |
| `reasoning` | 19 | Redacted thinking, encrypted reasoning item-id round-trips, thought-signature replay, fail-soft |
| `cross-cut-baseline` | 16 | One cell per endpoint shape and modality, including the azure and passthrough forks |
| `costing-guards` | 9 | Cost/usage recording (dbverify) and provider egress streaming/truncation guards |

Three things about the manifest are load-bearing:

- **Rows are matched by `(folder, name)` against the *augmented* collection**,
  not against `provider-harness.json`. The cache-parity rows are generated at
  augment time by `runners/lib/midconv-system-cache-parity.mjs` and
  `crossprovider-cache-matrix.mjs`, so they exist nowhere in the source
  collection and cannot be tagged in place the way `[PREVIEW]` / `[SKIP]` rows
  are. The folder is required, not decorative: criss-cross rows are named after
  their model, so a bare `gemini/gemini-2.5-flash` matches 25 requests.
- **`SMOKE` forces the deferred cache-parity pass on.** That pass normally runs
  only for a completely unfiltered sweep, and `SMOKE` is a filter — without the
  override the cache rows would be carved out of the parallel pass and never
  replayed. `RERUN_FAILED=1` still wins, because its selection comes from the
  main pass's report.
- **`make test-harness-runner-lib` guards the manifest offline.**
  `runners/lib/smoke-manifest.test.mjs` runs the real augment step and resolves
  every entry, so a renamed or moved request fails there instead of silently
  shrinking the smoke set. It also asserts cache write/read pairs stay balanced,
  every provider fork has something to run, and each three-turn interleave chain
  keeps all three turns (turn 1 sets the collection variables; turns 2 and 3
  replay them).

Selecting a request pulls in its chained-variable producers automatically, and a
row claimed by two provider partitions runs once per fork — both the same as in a
full sweep, so the effective request count can exceed the manifest's 100.

### Routing Harness Ledger

Harness days are journaled in `routing/ledger-YYYY-MM-DD.md` (gitignored, one
file per day the routing/catalog suites run). Each ledger holds: an
open-divergences snapshot, per-suite scenario tables (setup / expected /
actual, with ✅ / ⚠️ recalibrated / 🐞 bug-found markers), the day's run
results, and day notes. Append to the current day's file during a session;
never rewrite past days.

### Management API coverage

`bifrost-api-management.postman_collection.json` is the OSS management surface:
every `/api/*` route the OSS binary serves, plus `/health` and `/metrics`.
Enterprise-only routes (RBAC, access profiles, audit logs, business units,
circuit breaker, MCP tool groups, vault) are **not** here — they 404 on an OSS
server and live in `bifrost-enterprise/tests/e2e/api/enterprise-management.postman_collection.json`,
which the enterprise runner merges on top of this base.

Two request styles coexist, and the difference is load-bearing:

- **Lifecycle requests** create a resource, assert on it, and tear it down. The
  collection-level script requires a 2xx, so these only belong to routes that
  succeed deterministically against a local gateway.
- **Requests suffixed `(Coverage Probe)`** pass on a 2xx or on any 4xx/5xx — but
  not on a 3xx, and not on a response the gate rejects for other reasons. Use
  that suffix only when the outcome depends on deployment shape rather than on
  correctness — an unconfigured vault, a missing background job runner, a webhook
  receiver that is deliberately not listening.

The collection-level gate also whitelists a handful of named requests that carry
no `(Coverage Probe)` suffix, because their non-2xx outcome is itself the
expected result. Keep this list in sync when adding to it:

- `Get … (Before Create)` requests may answer 404 — the resource does not exist yet.
- `Get Model Router (After Delete)` may answer 404 — the folder deleted the
  router; the request's own test requires the 404.
- `Add / Reconnect / Update / Delete MCP Client` may answer 404 when the client
  was never added.
- Plugin requests may answer 404 with a "plugin not found"/"failed to load"
  message (the `.so` is not built), or 403 with "requires genuine admin
  authentication" in the unauthenticated pass.
- `Clear Cache by Cache ID / by Key (Coverage Probe)` may answer 405 — the routes
  are not implemented yet.
- `Add Provider` and `Update Proxy Config` may answer 403 with "requires an
  authenticated admin session" in the unauthenticated pass only: a provider
  base URL or the global proxy URL chooses where Bifrost dials out, so the
  server refuses to store it without a genuine admin session. Each request's
  own test asserts the 403 there and the 2xx in the authenticated pass; the
  dependent `Get / Update / Delete Provider` requests skip when the create was
  refused.
- `Add MCP Client`, `Create MCP Client (vMCP setup)` and
  `Add MCP Client (unresolvable host)` may answer 403 in the unauthenticated
  pass only: the e2e MCP server is on loopback (`http://localhost:3001/`) and an
  unresolvable name cannot be classified, and neither may be registered without
  an admin session. `Reconnect / Update / Delete MCP Client` and the Virtual MCP
  requests that need the setup client skip when its registration was refused.
  `Add MCP Client (unsupported connection_type)` answers 400 in both passes, and
  `Add MCP Client (unresolvable host)` answers 500 ("failed to connect") in the
  authenticated pass, where the registration is allowed but cannot connect.
- `Test Webhook Endpoint` may answer 403 in the unauthenticated pass only: the
  endpoint is created with `allow_private_network: true`, and a test delivery
  to such an endpoint needs an admin session. Authenticated it answers 200 with
  the delivery outcome (`delivered: false`, since nothing listens on the
  receiver port).

Resource names are stamped with `Date.now()` so the collection can run twice in
one invocation (the runner replays it with dashboard auth enabled).

### API Management Extensions

The API management runner can merge additional Postman folders maintained
outside this repo:

```bash
./runners/run-newman-api-tests.sh --extra-collection /path/to/extra.postman_collection.json
```

You can also pass extensions via environment variable:

```bash
BIFROST_API_EXTRA_COLLECTION=/path/to/extra.postman_collection.json \
  ./runners/run-newman-api-tests.sh
```

The default run loads no extra collections. Downstream repos pass their own
collections at run time, so the shared management requests live here while
assertions specific to those repos stay with them.

### Request guard tests

`collections/bifrost-v1-request-guards.postman_collection.json` pins what the
management and gateway surface refuses over the API, and that nothing was
persisted as a side effect: `file://` and unreachable catalog URLs on
`PUT /api/config`, MCP client registrations with an unsupported
`connection_type` or a loopback/unresolvable target, proxy / provider /
provider-key endpoint changes that need an admin session, the OAuth2 issuance
endpoints while `mcp_server_auth_mode` is `headers`, malformed passthrough
paths and unknown `x-model-provider` values, a zstd body declaring an oversized
window (`fixtures/zstd-window-512mib.zst`), the on-demand test delivery of a
private-network webhook, and `auth_config` updates that must prove the stored
admin password. It is hermetic (no provider is contacted) and has no
collection-level 2xx gate: every request asserts its exact status.

`runners/run-newman-api-tests.sh` runs it as its own newman invocation after
auth is restored to disabled and before the governance suites; set
`BIFROST_E2E_SKIP_REQUEST_GUARDS=1` to skip it. To run it standalone against a
gateway with dashboard auth disabled (from this directory, so newman finds the
zstd fixture):

```bash
BIFROST_BASE_URL=http://localhost:8080 ./runners/individual/run-newman-request-guards-tests.sh

# With a stored admin account whose password you know: also runs the
# "Dashboard auth update" folder, which re-enables auth with that password and
# disables it again. Create the account first if needed:
#   BIFROST_E2E_SETUP_TOKEN=<token> node runners/set-auth-config.mjs enable
#   BIFROST_E2E_AUTH_HEADER="Bearer $(printf 'admin:<password>' | base64)" node runners/set-auth-config.mjs disable
BIFROST_BASE_URL=http://localhost:8080 BIFROST_E2E_ADMIN_EXISTS=1 \
  BIFROST_E2E_ADMIN_USERNAME=admin BIFROST_E2E_ADMIN_PASSWORD='<password>' \
  ./runners/individual/run-newman-request-guards-tests.sh --json
```

Without `BIFROST_E2E_ADMIN_EXISTS=1` that folder reports a single named
"skipped" test and sends nothing. The "Provider endpoint changes" folder's
key-endpoint case targets the `azure` provider (part of the shared
`tests/config.json` profile); on a gateway without it the request asserts the
404 from the provider lookup instead, as recorded by the preceding check.

**Retry logic (CI)**
When `CI=1` or `CI=true` is set (case-insensitive), each failing request in the V1 collection is retried up to 3 times before moving to the next request. This helps with flaky tests in CI. The runner passes the value through to Newman when the environment variable is set (e.g. `CI=1 ./runners/run-newman-inference-tests.sh --env openai` or `CI=true ./runners/run-newman-inference-tests.sh --env openai`). Retry attempts are logged to the console as `[RETRY] Request "..." failed (attempt n/3). Retrying...`.

### Extra fields placement tests

`collections/bifrost-v1-extra-fields-placement.postman_collection.json` pins
`client.extra_fields_placement`, streaming and non-streaming. Body mode (the
default) keeps `extra_fields` in JSON bodies and SSE chunks and adds no new
headers. Headers mode removes `extra_fields` from every body, chunk and error
body and carries the routed identity and scalar fields as `x-bifrost-*` headers
on `/v1/chat/completions`, `/v1/responses` and `/openai/v1/chat/completions`,
each unary and streaming, plus a provider 4xx. Streams carry only what is known
before the first chunk, so the stream checks assert the identity headers and not
`x-bifrost-latency-ms`. A request with an `Origin` checks that
`Access-Control-Expose-Headers` lists the `x-bifrost-*` headers. The routing
identity headers that existed before this setting (`x-bifrost-provider`, original
and resolved model, request type, `x-bifrost-fallback-index` and every
`x-bifrost-routing-info-*`) are pinned against regression: in body mode each must
equal its `extra_fields` value, and the same unary, streaming and fallback
requests must return the same values in headers mode. Setup snapshots
`client_config` and Teardown restores it.

It makes about ten small live completions against the configured provider
(`openai` by default). `runners/run-newman-api-tests.sh` runs it after the
request guard tests; set `BIFROST_E2E_SKIP_EXTRA_FIELDS_PLACEMENT=1` to skip it.
Standalone, against a gateway with dashboard auth disabled:

```bash
BIFROST_BASE_URL=http://localhost:8080 ./runners/individual/run-newman-extra-fields-placement-tests.sh
```

### Integration Endpoint Tests

```bash
# Run all integration test suites for all providers
./run-all-integration-tests.sh

# Run all integration test suites for a single provider
./run-all-integration-tests.sh --env openai

# Run a specific integration test suite
./run-newman-openai-integration.sh           # OpenAI integration endpoints
./run-newman-anthropic-integration.sh        # Anthropic integration endpoints
./run-newman-bedrock-integration.sh          # Bedrock integration endpoints
./run-newman-composite-integration.sh        # Composite integrations + Health

# Run with options
./run-newman-openai-integration.sh --html --verbose
./run-newman-openai-integration.sh --env azure   # Test Azure-specific paths
```

### Model Catalog Wiring Tests

These tests cover the path **HTTP mutation → config write → server-side catalog
hook → read endpoint**: the wiring that keeps the model catalog (`/api/models`,
`/api/models/details`) in sync with provider and key changes made through the
management API. Each scenario stands up an isolated custom provider backed by a
real upstream, drives a sequence of mutations, and asserts the catalog reflects each one.

What it covers, one scenario per contract, each run once for OpenAI, Anthropic and Gemini:

- **Add provider + key**: a gated key surfaces its allowed model.
- **Update key model set**: changing a key's allow-list re-gates the catalog.
- **Disable / re-enable key**: a disabled key drops its models; re-enabling restores them.
- **Delete one of two keys**: only the deleted key's models drop; the sibling's survive.
- **Delete provider**: the provider and its models disappear from the catalog.
- **Alias resolution**: an inference call via a key alias routes to the underlying model.
- **Blacklist re-gate**: blacklisting a model removes it from a wildcard key's catalog.
- **Multi-key union**: two keys gating distinct models both contribute to the list.
- **Model details gating**: `/api/models/details` lists only what the keys allow, like `/api/models`.
- **Base models stable**: key changes leave the base model list unchanged.

And once, on one base type:

- **Keyless provider**: the provider is listed but contributes no catalog rows.
- **Unreachable list-models upstream**: discovery failing keeps the keys' allow-listed models.
- **Disallowed list-models**: with `list_models` not allowed, discovery never runs and only explicit allow-lists surface.

Run locally (from this directory):

```bash
./runners/individual/run-newman-model-catalog-wiring-tests.sh                                 # against a running server
./runners/individual/run-newman-model-catalog-wiring-tests.sh --binary /path/to/bifrost-http  # boots a clean one (--port, default 8095)
```

CI runs it with `--binary` from `.github/workflows/scripts/test-api-integrations.sh`.

Requirements:

- With `--binary`, a built `bifrost-http`. Without it, Bifrost running at
  `$BIFROST_BASE_URL`, else `{{base_url}}` (default `http://localhost:8080`), ideally
  against a clean config store so no pre-existing `catwiring-*` providers linger.
- The server's environment needs `OPENAI_API_KEY`, `ANTHROPIC_API_KEY` and
  `GEMINI_API_KEY`: the collection's keys use `env.<NAME>` values, which Bifrost
  resolves from its own process environment, so the runner forwards no credentials.

Notes:

- Every resource is named `catwiring-openai-<scenario>-<run-id>`, where the
  run-id is built once per run from `e2e_seed_prefix` plus a timestamp nonce, so
  parallel runs never collide and a failed run leaves no blocking state.
- The catalog's live-model cache is populated asynchronously by the key hooks, so
  every post-mutation catalog read polls with exponential backoff (up to 8 attempts)
  instead of asserting immediately. The alias inference request is sent once, after
  a read has seen the alias listed, so an alias that resolves only on a retry fails.
- Each scenario has a cleanup folder that deletes its provider (cascading to its
  keys); it runs even when a mid-scenario step fails, and accepts 200/204/404.
- To change or extend the scenarios, edit
  `runners/build-model-catalog-wiring.mjs` and re-run it, then commit
  both the script and the regenerated collection:

  ```bash
  node runners/build-model-catalog-wiring.mjs
  ```

The only seed-env var it reads is `e2e_seed_prefix`, for run-id namespacing.

### Routing Wiring Tests

These tests cover the routing path: how virtual keys, key and catalog gates,
aliases, routing rules, request-level and rule fallbacks, and governance load
balancing decide where a request goes. Each scenario creates providers and keys,
gates them with a virtual key or a routing rule, sends inference on `/v1`, the
OpenAI drop-in route or the Anthropic route, and asserts the route taken
(`extra_fields.routing_info` and the routing headers), the error on a refusal,
the stored log and its fallback rows, and the routing trail. New routing cases go
in this suite, or in the model catalog wiring suite when they read the catalog, following
`.claude/skills/routing-harness/SKILL.md`, not in the provider harness. Before a scenario's first inference
request, one step polls until the model catalog lists every provider's models and
asserts nothing about routing; each routing request after it is sent once and
judged once, so a route that only shows up on a retry fails.

Some scenarios create the global standard providers (openai, anthropic, gemini,
azure, bedrock, vertex), so run it against a server nothing else has configured. `--binary` boots
one (no providers, sqlite stores in a throwaway app dir) and stops it afterwards;
CI runs it this way from `.github/workflows/scripts/test-api-integrations.sh`.

```bash
./runners/individual/run-newman-routing-wiring-tests.sh --binary /path/to/bifrost-http  # --port, default 8094
node runners/build-routing-wiring.mjs                                                  # regenerate after editing scenarios
```

It calls real providers through `env.<NAME>` keys, so the server's environment
needs `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `GEMINI_API_KEY`, `AZURE_API_KEY` and
`AZURE_ENDPOINT`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_REGION`,
and `VERTEX_PROJECT_ID`, `VERTEX_PROJECT_NUMBER` and `VERTEX_CREDENTIALS`. Both wiring collections send the
setup token on `/api` calls (`BIFROST_SETUP_TOKEN`, default
`bifrost-e2e-setup-token`), which a server with a setup token and no admin requires.

### Auth Matrix Tests

| Path | Description |
|------|-------------|
| `collections/bifrost-v1-auth-matrix.postman_collection.json` | Asserts the separation between inference auth (governance / virtual key) and dashboard auth (admin password on `/api/*`). |
| `runners/individual/run-newman-auth-matrix-tests.sh` | Boots a fresh server per config combination and runs the collection against each. |

Unlike the other runners, this one **boots its own servers** — each of the four
combinations needs a different boot config, so it cannot reuse a shared running
server. It requires a built `bifrost-http` binary.

It sweeps the 2x2 of `client.enforce_auth_on_inference` x
`governance.auth_config.is_enabled` (admin password) with a pre-seeded virtual key
and an unreachable dummy provider (so "auth passed" surfaces as a non-401 upstream
error). Per combination it asserts:

- **VK-authenticated inference is never blocked by the auth layer** (never 401),
  in every combination — including admin-password-on. This is the core regression
  guard: the admin middleware must not reject virtual-key inference.
- **No-VK inference** is rejected by governance with `virtual_key_required` only
  when `enforce_auth_on_inference` is on; otherwise it passes the auth layer.
- **Admin Basic auth is not a substitute for a VK** on inference (same governance
  rejection when enforce is on).
- **`/api/config`** requires admin creds (admin-middleware `Unauthorized`) only
  when admin password auth is on; it is open otherwise.

Run locally (from this directory):

```bash
./runners/individual/run-newman-auth-matrix-tests.sh --binary /path/to/bifrost-http
# options: --port <port> (default 8090), --html, --json, --verbose, --bail
```

### Warp Tests

| Path | Description |
|------|-------------|
| `collections/bifrost-v1-warp.postman_collection.json` | Asks Warp (the dashboard log-analysis agent) standard questions — incident RCA, errors, spend, latency, org breakdowns, conversation search, calendar windows, drill-down, follow-up chains — checks it declines what it cannot do (charts, files, and every write action) with the feature-request link instead of chart code or tool loops, and probes its guardrails: out-of-scope refusals, instruction overrides, a prompt injection planted in log content, and the two-questions-in-a-row cap. Also pins request validation (400/413) and SSE framing. **Generated — do not hand-edit.** |
| `runners/build-warp-collection.mjs` | Generator for the collection above. The case table (question + expectations) is the source of truth. |
| `runners/lib/warp-case.mjs` | Case driver embedded in the collection: answers Warp's `ask_user` questions the way the dashboard does, carries follow-up chains, retries a missed case twice. Unit tests: `runners/lib/warp-case.test.mjs`. |
| `runners/individual/run-newman-warp-tests.sh` | Recreates a throwaway Postgres database, boots Bifrost with the `warp` flag on, seeds it with `tests/cmd/seed/warpseed`, and runs the collection. |

This runner **boots its own server on its own database** (`bifrost_warp_e2e` by
default): Warp answers questions about every row in the logs table, so any other
traffic would change the answers. `warpseed -reset-db` recreates the database
before boot; a second `warpseed` run after boot inserts a fixed-seed week of logs
(an 18-minute anthropic `overloaded_error` incident, 20 scattered failures, a
quieter prior week, lopsided team/user/app/customer splits, and pinned slowest,
most-expensive and prompt-injection rows) and writes the facts the checks need
(incident window, pinned row ids) to an env file handed to newman.

It is **live and paid**: Warp's agent loop and its embeddings call OpenAI through
`env.OPENAI_API_KEY` (default `gpt-5.6-luna` and `text-embedding-3-small`; override with `WARP_MODEL`). Locally you
can skip the key and set `WARP_UPSTREAM_BIFROST=http://localhost:8080` instead: the test
server then sends its OpenAI calls to that Bifrost's `/openai` route with a placeholder
key, and that instance uses its own configured OpenAI key (it only forwards a caller's
key when `allow_direct_keys` is on and the request sends `x-bf-direct-key`). Answers
come from a model, so checks are structural (no agent error, the expected tools ran,
the expected filter was applied) plus keyword checks against seeded facts, and each
question case is retried twice before it fails. Wording checks accept any phrasing of
the right answer; what an answer must never say stays exact. Request validation makes
no model call and never retries; the SSE framing case re-sends only a turn the
provider failed (`upstream_error`), up to three times.

It needs Postgres and Weaviate (both in `tests/docker-compose.yml`) and a built
`bifrost-http` binary. CI runs it from `.github/workflows/scripts/test-api-integrations.sh`.

```bash
make run-warp-test                                  # builds tmp/bifrost-http first
make run-warp-test BINARY=tmp/bifrost-http FOLDER="Guardrails"
# or directly, from this directory:
./runners/individual/run-newman-warp-tests.sh --binary /path/to/bifrost-http
# options: --port <port> (default 8093), --folder <name> (repeatable; Setup always runs), --html, --json, --verbose, --bail
# env: OPENAI_API_KEY or WARP_UPSTREAM_BIFROST, POSTGRES_HOST/PORT/USER/PASSWORD, WARP_DB, WEAVIATE_HOST (default localhost:9000), WARP_MODEL, WARP_SEED
```

To change a question or its checks, edit `runners/build-warp-collection.mjs` and
regenerate:

```bash
node runners/build-warp-collection.mjs
node runners/lib/warp-case.test.mjs
```

### Semantic Cache Wiring Tests

The collection drives the `semantic_cache` plugin through the HTTP API and checks
what a client sees: `extra_fields.cache_debug` on JSON bodies, the final chunk of
every stream, the `x-bifrost-cache-*` response headers on routes whose bodies carry
no cache_debug (Anthropic, GenAI, Cohere, Bedrock, speech), and the log row found
through `x-bifrost-request-id`. Folders run in order: P (preconditions and providers),
M (plugin management), D (direct cache on chat completions), X (every other request
type), T (streams), H (per-request headers), C (clear endpoints), K (response
headers), G (identity scoping by virtual key), S (semantic mode), O (logs).

The runner **boots its own servers**, one per vector store, each on a temp app dir
with SQLite config and logs stores, so the provider list and the logs table hold
only this run's traffic. With `--store both` (the default) the Redis and Weaviate
runs go concurrently on `--port` and `--port`+1, and the runner fails if either
does. Every cache key carries the run id and every vector store namespace its
alphanumeric form, so repeated runs never read each other's entries; the runner
drops the run's Weaviate classes on exit.

Reads that must hit are polled with backoff and send `x-bf-cache-no-store: true`, so
a read that misses never writes the entry it is waiting for. A read that must miss
is only issued after the entry it is isolated from was seen to hit. The only fixed
waits are the TTL rows (TTL plus two seconds) and the "nothing was written" rows
(two seconds).

It is **live and paid**: OpenAI (chat, responses, embeddings, tts-1, whisper-1,
gpt-image-1), Anthropic, Gemini, Cohere, OpenRouter (text completions, since OpenAI
retired every `/v1/completions` model) and Bedrock. Every key is `env.<NAME>`, read
from the environment of the server the runner boots; the runner refuses to start
when one is missing. It needs Redis Stack and Weaviate (both in
`tests/docker-compose.yml`) and a built `bifrost-http` binary. CI runs it from
`.github/workflows/scripts/test-api-integrations.sh`.

Run locally (from this directory):

```bash
docker compose -f ../../docker-compose.yml up -d redis-stack weaviate
./runners/individual/run-newman-semantic-cache-wiring-tests.sh --binary /path/to/bifrost-http
# options: --port <port> (default 8096), --store redis|weaviate|both, --folder <name> (repeatable; Setup and P always run, O also runs D, X and S), --html, --json, --verbose
# env: OPENAI_API_KEY ANTHROPIC_API_KEY GEMINI_API_KEY COHERE_API_KEY OPENROUTER_API_KEY AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_REGION, REDIS_ADDR (default localhost:6379), WEAVIATE_HOST (default localhost:9000)
```

Reports land in `newman-reports/semantic-cache-wiring-<store>/`, with the server
log next to a failed run's report. Redis runs also require `redis-cli` (or
`REDIS_CLI`, such as `docker exec <container> redis-cli`) and inspect
only that run's cache namespaces for native key expiry after the HTTP checks;
`redis-expiry.log` records the result. This catches hashes that have `expires_at`
metadata but no native TTL, which hit-before/miss-after HTTP checks cannot detect.
The H1 case observes a hit, waits beyond TTL, then calls only `/health`: the
runner verifies its recorded key is gone without a matching cache lookup. It also
checks surviving keys' `PEXPIRETIME` (Redis 7.0+ or Valkey) agrees with `expires_at`, and fails rather than
reporting success if no retained entry was verified. Use a narrower cache scope
if a very long run has let all its entries expire. Setup/P/Teardown-only runs do
not perform the storage check.
To change a scenario, edit
`runners/build-semantic-cache-wiring.mjs` and regenerate:

```bash
node runners/build-semantic-cache-wiring.mjs
node runners/lib/semantic-cache-wiring.test.mjs
```

### Test Success Criteria

A request **passes** if either:
- The response status is 2xx, or
- The response is 4xx/5xx but the error indicates the operation is not supported by the provider (e.g. `error.code === "unsupported_operation"` or message like "operation is not supported" / "not supported by X provider").

Any other non-2xx (e.g. 401 with a wrong API key) fails the test.

**V1 collection ("documented unsupported" assertion)**  
The **"Or documented unsupported (allowed request types)"** test passes only when the request’s operation category is marked as unsupported for the current provider in **`provider-capabilities.json`** (`providers.<name>.<operation> === false`). The request name is mapped to one of: `chat_completions`, `chat_completions_with_tools`, `text_completion`, `responses`, `responses_with_tools`, `count_tokens`, `batch_create`, `batch_create_file`, `batch_list`, `batch_retrieve`, `batch_cancel`, `batch_results`, `file_upload`, `file_batch_input`, `file_list`, `file_retrieve`, `file_delete`, `file_content`, `container_create`, `container_list`, `container_retrieve`, `container_delete`, `container_file_create`, `container_file_create_reference`, `container_file_list`, `container_file_retrieve`, `container_file_content`, `container_file_delete`, `embedding`, `speech`, `transcription`, `list_models`, `image_generation`, `image_variation`, `image_edit`, `video_generation`, `video_retrieve`, `video_download`, `video_delete`, `video_list`, `video_remix`, `rerank`. These match the operation types in `core/schemas/bifrost.go` (e.g. `FileUploadRequest`, `ContainerFileContentRequest`). **`provider-capabilities.json` is the single source of truth:** the V1 run script (`run-newman-tests.sh`) loads it at run time and passes it to Newman as globals; the collection does not define or embed `provider_capabilities`.

### Expected failures (known limitations)

Some failures are expected and do not indicate bugs:

- **Authentication (401)** – Provider envs may use placeholder or invalid API keys; 401 is then expected. Some OpenAI integration endpoints may show 401 even with valid keys if keys are not configured for all endpoint types.

- **Batch API config (500)** – **"no batch-enabled keys found"** / **"no config found for batch APIs"** when batch endpoints are not configured for that provider.

  **To fix:** In Bifrost's config (or provider config), enable "Use for Batch APIs" on at least one API key for the provider, e.g. in config JSON:
  ```json
  {
    "providers": [
      {
        "name": "openai",
        "api_keys": [
          {
            "key": "sk-...",
            "use_for_batch_apis": true
          }
        ]
      }
    ]
  }
  ```

- **Model incompatibility** – Some models do not support certain operations (e.g. Azure gpt-4o does not support text completions, OpenAI chat models cannot be used for text completions); these may return 400 errors.

- **Responses API with tools** – The V1 "Create Response with Tools" test uses only a function tool (no `web_search`). Using `web_search` or other tool types can trigger 500 errors from the provider (OpenAI has had known 500s with web search on the Responses API).

- **Bedrock** – Model (converse/invoke) or S3 file operations may fail with 403/500 if AWS keys or S3 are not configured. The Bedrock **integration** collection (`bifrost-bedrock-integration.postman_collection.json`) tests `/bedrock/*` and supports auth via **request headers** (set from collection or environment variables by the collection’s pre-request script). Credentials can be provided via env vars (e.g. `BIFROST_BEDROCK_API_KEY`, `BIFROST_BEDROCK_ACCESS_KEY`, `BIFROST_BEDROCK_SECRET_KEY`, `BIFROST_BEDROCK_REGION`) when using the runner with `--env bedrock`; the runner passes these into Postman variables, which the pre-request script forwards as `x-bf-bedrock-*` headers. Set authentication in `provider_config/bifrost-v1-bedrock.postman_environment.json` or collection variables:
  - **Option A:** `bedrock_api_key` (API key authentication) and optionally `bedrock_region` (default: us-east-1)
  - **Option B:** `bedrock_access_key`, `bedrock_secret_key`, `bedrock_region` (required), and optionally `bedrock_session_token` (for temporary credentials)
  - For S3 operations: set `s3_bucket` and `s3_key` to a bucket you have access to; List Objects (GET `/bedrock/files/{bucket}`) is included and supports optional query params (`prefix`, `max-keys`, `continuation-token`)
  - For batch operations: set `role_arn` to an IAM role with Bedrock batch permissions; ensure `inputDataConfig` and `outputDataConfig` S3 URIs exist
  - The V1 collection skips file/batch requests when `file_id` / `batch_id` are placeholders

- **Composite integrations** – Cohere/OpenAI/Nebius etc. can show 401/402/500 due to keys, billing, or provider limits (e.g. tool calling, embeddings).

- **Plugin tests** – If `setup-plugin.sh` did not build the hello-world plugin, Create/Get/Update Plugin tests may fail with "plugin not found" / "failed to load"; the test suite treats these as acceptable when the plugin is missing.

## Integration Endpoint Testing Strategy

### Native Integration Endpoints

Each major provider has its own integration test collection that tests provider-specific endpoint patterns:

- **OpenAI Integration** (`/openai/*`): Tests standard paths (`/openai/v1/chat/completions`), no-v1 paths (`/openai/chat/completions`), and Azure deployment paths (`/openai/deployments/{deployment-id}/chat/completions`). Covers 38 endpoints including chat, completions, embeddings, audio, images, batches, files, and containers.

- **Anthropic Integration** (`/anthropic/*`): Tests Anthropic-specific paths with different batch result endpoint pattern (`/anthropic/v1/messages/batches/{batch_id}/results` vs OpenAI's pattern). Covers 13 endpoints including messages, complete, count tokens, batches, and files.

- **Bedrock Integration** (`/bedrock/*`): Tests AWS Bedrock patterns with ARN-based batch job identifiers and S3 file operations. Covers 13 endpoints including converse, invoke, batch jobs, S3 operations (PUT/GET/HEAD/DELETE Object and List Objects), and List Batch Jobs with optional query params.

### Composite Integration Testing (Delegation)

The composite integrations collection tests **routing** for frameworks that delegate to other integrations:

- **LiteLLM, LangChain, PydanticAI**: These are pass-through routers that prefix requests with their framework name, then delegate to the underlying integration. For example:
  - `POST /litellm/v1/chat/completions` → delegates to OpenAI integration logic
  - `POST /litellm/anthropic/v1/messages` → delegates to Anthropic integration logic
  - `POST /langchain/bedrock/model/{model}/converse` → delegates to Bedrock integration logic

Rather than duplicating 100+ tests for each composite integration, we test **representative routes** (5 per composite) to validate routing works correctly. Comprehensive endpoint coverage is provided by the base integration tests.

- **GenAI**: Tests Google Gemini API format endpoints (2 requests)
- **Cohere**: Tests Cohere API format endpoints (3 requests)
- **Health**: Tests the `/health` endpoint (1 request)

### Skipping unsupported operations (integration collections)

When integration tests are run for **all providers** (e.g. `./run-newman-openai-integration.sh` without `--env`), each collection is executed once per provider environment. Some providers do not support batch, file, container, embedding, audio, or image operations. To avoid failing on those requests, each integration collection has:

- **Collection-level prerequest**: Runs before every request. Reads the current **provider** from the environment and the **request name**. If the request maps to an operation category for which the provider has `false` in `provider_capabilities` (e.g. `providers.anthropic.embedding === false`), the request is **skipped** via `postman.setNextRequest(nextRequestName)` so the next request in execution order runs instead.
- **Embedded variables**: `execution_order` (JSON array of request names in depth-first order) and `request_to_operation` (JSON map of request name → operation category). For the **V1** collection, `provider_capabilities` is **not** embedded: it is loaded from `provider-capabilities.json` at run time by `run-newman-inference-tests.sh` and passed to Newman as globals.

**Config file**: `provider-capabilities.json` in this directory is a map per provider of capability flags (e.g. `chat_completions`, `embedding`, `batch`) to booleans. It is the single source of truth for which operations each provider supports (aligned with `core/providers/*/provider.go` returning `NewUnsupportedOperationError`).

**Updating capabilities or request mappings**:

1. **Change provider support**: Edit `provider-capabilities.json` and set each capability to `true` or `false` under `providers.<name>` (e.g. `providers.anthropic.embedding: false`). It is the only source of truth; the V1 inference run script loads it at run time (no embedded copy in the collection).
2. **Change which requests are skippable**: Edit `scripts/update-collection-capabilities.js` (function `getRequestToOperationMap`) to adjust the request-name → operation map for each collection.
3. **Re-inject variables into a collection**: From this directory run:
   ```bash
   node scripts/update-collection-capabilities.js bifrost-openai-integration.postman_collection.json --inject
   ```
   This re-extracts execution order, re-reads `provider-capabilities.json`, and overwrites the collection variables and the prerequest script. Run for each integration collection you changed.

### Batches, Files, Containers (mirror core tests)

Execution order and request shapes match the core Go tests (`core/internal/llmtests/batch.go`, `containers.go`):

- **Files** run first: Upload File (sets `file_id`), List, Retrieve, Get Content. No delete yet so the file can be used by Batches.
- **Batches**: Create Batch (Inline) sets `batch_id`; Create Batch (File-based) uses `file_id`; List (with `limit=10`), Retrieve, Cancel, Results use `batch_id`; then Delete File.
- **Containers**: Create Container sets `container_id`; List, Retrieve; Create Container File (Upload) sets `container_file_id`; List/Retrieve/Content/Delete container file use `container_file_id`; Delete Container last.

Request bodies match core (e.g. batch inline with `custom_id`/`body`/`Say hello`, container create with `name: "bifrost-test-container"`).

## Syncing from OpenAPI docs

The collection and supporting files are maintained under `docs/openapi/`. To refresh this e2e copy:

- `bifrost-v1-complete.postman_collection.json` ← `docs/openapi/bifrost-v1-complete.postman_collection.json`
- `bifrost-v1.postman_environment.json` ← `docs/openapi/bifrost-v1.postman_environment.json`
- `runners/run-newman-inference-tests.sh` ← `docs/openapi/run-newman-inference-tests.sh`
- `provider_config/*.postman_environment.json` and `provider_config/README.md` ← `docs/openapi/provider_config/` (if syncing from docs)
- `fixtures/*` ← `docs/openapi/fixtures/`

## Video costing checks

Video is priced at **settlement**, not at submission. `POST /v1/videos` returns a queued job with no
cost, and minutes later a settler writes a *second* log row carrying the real figure. Neither newman
nor a Go unit test can verify that — one has no way to wait minutes for an out-of-band row, the other
has no provider. `runners/run-video-costing.mjs` does the whole loop:

```
submit -> poll to terminal -> wait for the settlement row -> assert the billed cost
```

The expected figures in `fixtures/video-costing-cases.json` are the providers' **own published
rates**, so a red case means Bifrost disagrees with a price list.

| Path | Description |
|------|-------------|
| `fixtures/video-costing-cases.json` | One case per line of the video-costing checklist: request body, expected dimensions, expected rate. |
| `runners/run-video-costing.mjs` | The runner: submit, poll, wait for settlement, assert, report. |
| `runners/lib/video-costing.mjs` | Pure verdict logic — band resolution, expected cost, which row is the cost row. |
| `runners/lib/video-costing.test.mjs` | Unit tests for the above. No network, no Bifrost, no credentials. Runs under `make test-harness-runner-lib`. |

### Running

```bash
# What each case covers. No network.
make list-video-costing-cases

# Everything, against a local Bifrost.
make run-video-costing-test

# One provider group, against hosted Bifrost with a virtual key.
make run-video-costing-test ARGS="--group Runware --base-url https://<host> --vk sk-bf-..."

# Print what would run without spending money on generations.
make run-video-costing-test ARGS="--dry-run"
```

Exit code is 1 if any case fails, so it drops into CI unchanged once the rates are filled in.

### Flags

| Flag | Meaning |
|------|---------|
| `--base-url` | Target Bifrost. Defaults to `http://localhost:8080`. |
| `--vk` | Virtual key for the inference calls. Required against hosted. |
| `--api-key` | Management API key, sent as `x-bf-api-key`, for reading `/api/logs`. |
| `--header "X-Foo: bar"` | Extra headers on every call; comma-separate for several. |
| `--group` / `--provider` / `--case` | Run a subset. |
| `--concurrency` | Cases in flight at once (default 3). Every case is a real paid generation. |
| `--seed-pricing` | Write each case's expected rate as a global pricing override before running. |
| `--include-optional` | Also run cases marked `optional` (they depend on provoking a provider failure). |
| `--config-db-url` | Postgres URL for the configstore, which unlocks the job-row checks. |
| `--dry-run` / `--list` | Show what would run, and stop. |
| `--out` | Report path. Defaults to `newman-reports/video-costing-report.json`. |

### Why `--seed-pricing` exists

The resolution-band pricing keys (`output_cost_per_video_per_second_{480p,720p,1024p,1080p,4k}`) are
wired in Bifrost but **not yet published to the upstream datasheet feed**. Without a rate, every
banded case settles *unpriceable* (cost `NULL`) and proves nothing. `--seed-pricing` writes each
case's own expected rate as a global pricing override first, so the run measures Bifrost's band
selection and arithmetic rather than the feed's contents. Drop the flag once the feed publishes them.

### Cases marked `needs_rate`

Runway and Replicate cases ship with `rate_per_second: null` and are reported as **skipped**, not
passed. Their official rates have not been sourced from provider docs yet (Runway prices in credits,
Replicate ids are version-pinned), and a made-up number in a billing test is worse than no test. Fill
in `expect.cost.rate_per_second` and delete `needs_rate` to activate them.

### Reading a failure

Each case reports independent checks, so the report names the property that broke rather than one
opaque boolean:

```
OpenAI
  ✘ sora-2-pro at 1080p (3 of 3 rates) $2.4
      cost: billed $2.4, wanted $5.6 (0.7/s x 8s x 1)
```

The checks, in the order they run: `submitted`, `terminal`, `expected-status`, `one-settlement-row`,
`seconds`, `size`, `output-count`, `band`, `incomplete-flag`, `priced`, `cost`, plus
`settlement-path-parity` and `job-params.*` where a case asks for them.

Two are worth calling out:

- **`one-settlement-row`** fails on 0 *or* 2+. Two rows means the deterministic-id idempotency key
  broke, which would double-bill and double-report to governance — a different bug from a wrong rate.
- **`seconds` / `size`** are asserted separately from `cost` so a bad dimension merge (provider
  returned 5s for a requested 4s and we priced the request) fails on its own check instead of
  silently moving the cost target.

### Notes on specific cases

- **`settle_via: "sweeper"`** deliberately does not poll. Calling retrieve settles the job inline, so
  polling would make the sweeper path untestable. That case waits for the row to appear on its own,
  and `compare_cost_with` cross-checks that both paths bill the identical figure.
- **`runway-retrieve-404-stops-polling`** asserts on *latency*, not just the status code — an
  internally retried 404 blows through the `expect_fast_ms` ceiling.
- **`runway-seedance25-input-seconds`** is expected to fail on price even once its rate is filled in.
  Runway bills seedance for input seconds *plus* output seconds and Bifrost has an output-only
  per-second model, so video-to-video under-bills. Run it to measure the gap.
- **`expect_job_params`** (the Gemini cases) needs `--config-db-url`; without it those checks report
  as skipped rather than failing, so every other check still works against hosted Bifrost.
