[fix]: preserve repeated passthrough request headers [@Zzzisey](https://github.com/Zzzisey)
[fix]: WebSocket Responses, Realtime, Live and speech sessions resolve the session id from their setup headers (`x-bf-session-id`, then a harness session header) and honour `x-bf-session-affinity` and `x-bf-session-ttl` as HTTP requests do, so they get session-based key stickiness, the same opt-out and TTL override, and the session id in logs. Existing WebSocket clients that already send `x-bf-session-id` or a harness session header (Codex sends `session-id`) are now pinned to one key per session unless they send `x-bf-session-affinity: off` [@Xytronix](https://github.com/Xytronix)

## 🔒 Security

- **Passthrough default for virtual keys (breaking)** - A built-in provider with no passthrough policy now forwards only its inference routes to a caller with a virtual key: model calls (chat, completions, Responses, Messages, embeddings, audio, images, video generation, Gemini and Vertex model calls, including calls to a deployed Vertex endpoint such as a tuned model), the model list, and the routes that continue a run: Responses reads, cancels and deletes, Interactions reads, cancels and deletes, video reads, edits, extensions and remixes, and Veo operation polls. Video deletion is refused. Gemini routes are classified under the API version of the provider's configured base URL (v1beta by default), the version the request is sent to. Interactions carry no virtual-key ownership, so their continuation routes are open to any virtual key that knows the id. Management routes (files, uploads, fine-tuning, batches, vector stores, assistants, cached contents, voices, organization and account routes), any route Bifrost cannot classify, and a request that carries a method override header (`X-HTTP-Method-Override`, `X-HTTP-Method`, `X-Method-Override`) are refused with `403 passthrough_route_not_allowed`. Callers without a virtual key are unchanged. Custom providers keep the routes their own policy allows, subject to the new path, method override and host refusals for virtual keys. The two Codex routes sent on the caller's ChatGPT sign-in token, over HTTP or the Codex WebSocket, use no operator key and pass every policy unless they carry a method override; an Anthropic OAuth token now gets the default like any other virtual-key request, which keeps Claude Code's messages and token counting. Bedrock and SageMaker already forward only runtime operations and are unaffected. Azure (deployment model calls, `/openai/v1` Responses and Anthropic Messages), ElevenLabs (speech, transcription, sound and the model list) and Runware (inference tasks, its OpenAI- and Anthropic-compatible routes and decision models) get the same default; Azure moderations and image variations, ElevenLabs voices and Runware management tasks are refused. Explicit policies change in one way: a virtual key can no longer send an unrooted path, a method override or a request that names its own upstream host under them. Those refusals say what to remove; an unlisted route still says to add it to the allowed routes.
  <Warning>
  If virtual keys use management routes through passthrough, add an explicit `passthrough` policy to the existing provider entry before upgrading. Keep the entry's `keys` and other settings as they are: with `source_of_truth` set to config.json, an entry without its keys removes the stored keys. An explicit policy governs every caller, so list the inference routes too, or allow everything with `/**`:

  ```json
  "passthrough": {
    "allowed_routes": [
      { "methods": ["POST"], "path": "/v1/chat/completions" },
      { "methods": ["POST"], "path": "/v1/responses" },
      { "path": "/v1/files/**" },
      { "path": "/v1/batches/**" }
    ]
  }
  ```

  An allowed route still passes governance's object ownership checks when `client.enforce_vk_object_ownership` is on (the default) and a config store is present: then listing files or reading another key's batch stays refused to a virtual key whatever the policy lists.
  </Warning>
- **Go 1.27.4** - Security release with fixes to `net/http` (a possible HTTP server crash, CVE-2026-97054), cgo, the go command, the compiler and the linker. Bifrost now builds with Go 1.27.4, and the Docker images (`Dockerfile`, `Dockerfile.local`, `Dockerfile.redhat`) move to `golang:1.27.4-alpine3.24`. Custom Go plugins must be rebuilt with Go 1.27.4 to load.
- **Session-cookie writes and WebSocket upgrades are accepted only from the dashboard origin** - A state-changing request or WebSocket upgrade whose only credential is the dashboard session cookie (or the setup session cookie) must now come from the gateway's own origin, so a page on another port or a sibling subdomain is not treated as the dashboard. Requests with an `Origin: null`, a foreign `Origin`, or a `Sec-Fetch-Site` naming another site get a 403. Requests authenticated by an `Authorization` header, a virtual key or the setup token header, and API clients that send no browser headers, are unaffected. A dashboard served from a different origin keeps working when that origin is listed exactly in `client_config.allowed_origins`; the bare `*` and wildcard patterns such as `https://*.example.com` do not count for this check, even though CORS still honors them. Behind a reverse proxy that rewrites the `Host` header, the dashboard's origin no longer matches the gateway's, so its writes pass only on the browser's `Sec-Fetch-Site: same-origin` header (older browsers without Fetch Metadata are refused): forward the original `Host`, or list the public dashboard origin in `allowed_origins`. The same rule now applies when the MCP sign-in page starts a per-user OAuth flow, which no longer trusts other localhost ports or wildcard patterns. In development the dashboard reaches the gateway through the Vite dev server's proxy (`/api/`, `/oauth2/device/verify`, `/ws`) on its own origin, and the proxy keeps the page's `Host` so WebSocket upgrades, which carry no `Sec-Fetch-Site`, still match.
- **Dependency security updates** - `golang.org/x/net` 0.62.0 (CVE-2026-78661 excessive resource use parsing HTML, CVE-2026-97045 incorrect HTML rendering), `github.com/klauspost/compress` 1.20.3 (CVE-2026-116591 crash processing compressed data) and `github.com/andybalholm/brotli` 1.2.8 (CVE-2026-111497 excessive memory use decompressing data).

## ✨ Features

- **CoreWeave Forge provider** - Added `coreweave_forge` provider config, key schema (`coreweave_forge_key_config.project`), and per-key API/config.json persistence
- **Alchemy Provider** - New `alchemy` provider for chat, Responses, text completions, audio transcriptions, Decisions and list models

- **Bedrock S3 locations for virtual keys** - Bedrock reads and writes S3 with the key's own AWS credentials, so a request made with a virtual key may now name only the S3 locations a key allows: file operations, batch input, output and inline records, batch results and job counts, and `s3://` media in Converse, Nova embeddings, rerank and passthrough bodies. Maps keyed by names the caller picks (request metadata, prompt variables, agent session attributes) are not read as locations. Bifrost picks only among the keys that allow the request's locations. A key that lists buckets in `batch_s3_config.buckets` accepts only those buckets (inside their prefix). A key that lists none refuses them with a 403 unless it sets the new `batch_s3_config.allow_any_bucket`, and Bifrost logs one warning per provider at startup, naming such keys. Requests without a virtual key are unchanged
  <Warning>
  Breaking for Bedrock keys that list no buckets and serve virtual-key file, batch or `s3://` media requests. To keep the old behavior on a key, set:

  ```json
  "batch_s3_config": { "allow_any_bucket": true }
  ```

  Virtual-key batch jobs that set `role_arn` in `extra_params`: set that role as the key's `batch_role_arn`. Another caller role is refused with a 403.
  </Warning>
- **Bifrost User-Agent** - HTTP requests to provider APIs carry a `bifrost/<version>` User-Agent instead of the HTTP library default, so a provider can identify Bifrost traffic. A User-Agent a request already has is kept. Relay requests whose caller sends no User-Agent (or Go's default `Go-http-client/1.1`) carry it too, and on Bedrock Go's default is replaced as well. Sign-in token requests and WebSocket connections are not covered. Turn it off with `client.disable_bifrost_user_agent` or the new switch in the dashboard client settings; a change takes a restart (thanks [@vikashmaddi-sarvam](https://github.com/vikashmaddi-sarvam)!)
- **Model Routers** - Named model routers classify each request into SIMPLE, MEDIUM or COMPLEX with a semantic, decision-model or LLM classifier, and send each tier to its own weighted provider/model/key targets with fallbacks. A router takes the requests its routing matches (global, team, customer, virtual key or user scope, an optional CEL condition and a priority) after the routing rules run. Routers are managed from the new Routers section in the dashboard, under `/api/routing/model-routers`, or in config.json, and request logs record which router routed each request. The existing Complexity Router config keeps filling `complexity_tier` for routing rules unchanged, and the router page warns about routing rules that still read `complexity_tier`
- **Complexity Router Phrase Suggestions** - A model router can sample its traffic, cluster it on a schedule within a spend budget and suggest phrases for each tier. The suggestions view shows their impact on past traffic, adds accepted phrases to the router, backfills its window from existing logs, and can classify a test statement against the router's tiers. Runs can also be started on demand through the API. The dashboard view is behind a feature flag
- **Bifrost MCP Server** - `POST /v1/mcp` serves Bifrost's own HTTP API as MCP tools, so MCP clients such as Claude Code can manage a gateway and call its inference routes. Every tool call runs through the same auth and permission checks as a direct `/api` request. Configured with `client.bifrost_url`, `client.bifrost_mcp_allow_writes` (reads only by default) and `framework.pricing.openapi_url`, or `BIFROST_MCP_SPEC` for air-gapped installs
- **Warp Management Actions** - Warp answers questions about the gateway's configuration and can create resources through the Bifrost MCP. Every write ends the turn with a confirmation card that shows the tool, its arguments and whether it is destructive, and runs only after the user confirms. Writes are off unless enabled in Warp settings. New endpoints shared with Warp: `GET /api/session/me`, user limit lookups, `GET /api/logs/search` (semantic search) and `GET /api/logs/{id}/trace`
- **Claude Code Gateway Sign-In** - Claude Code can sign in to Bifrost with `/login` (Cloud gateway) at `<issuer_url>/gateway/claude-code`: device-code sign-in through the OAuth consent page (virtual key, user or anonymous), silent token refresh, Messages inference resolved to the approved virtual key, managed settings, and optional forwarding of Claude Code's OTLP telemetry to your collectors, stamped with the signed-in virtual key, team, customer or user. The consent page requires the code shown in the terminal and can deny a sign-in, users with no access are refused, and enabling a gateway or changing its managed settings needs an admin session. Configured under `oauth2_server_config.gateways.claude_code` or on the new Settings → Gateways page, independent of the MCP auth mode
  <Warning>
  The gateway reserves the `/gateway` route prefix. A `server.base_path` whose first segment is `gateway` is refused at startup, so move such a deployment to another prefix before upgrading.
  </Warning>
- **Realtime Speech and Live Sessions** - `/v1/realtime` serves Gemini Live on the Gemini API and Vertex AI, ElevenLabs Scribe and Soniox real-time transcription (`intent=transcription`). GenAI SDK clients in Vertex mode can open Live sessions on `/genai`. A new WebSocket at `/v1/audio/speech/stream` streams text in and audio back while the text is still arriving, billed once per session and logged with the full spoken text
- **ElevenLabs Drop-In Routes** - ElevenLabs SDKs and raw clients can point at `{gateway}/elevenlabs` and send a Bifrost virtual key in `xi-api-key`: text-to-speech (with and without timestamps), the model list filtered to the key's models, and the native Scribe and text-to-dialogue WebSockets, with governance, logging and cost tracking. `/elevenlabs_passthrough` forwards any other ElevenLabs route
- **Vertex Text-to-Speech** - Vertex serves `/v1/audio/speech` through Cloud Text-to-Speech (Chirp 3 HD and other Google voices) and through Gemini TTS models, including streaming for Gemini TTS
- **Soniox Provider** - New `soniox` provider for speech-to-text (async jobs behind `/v1/audio/transcriptions`), text-to-speech with streaming, and real-time transcription
- **Baseten Provider** - New `baseten` provider for Model APIs and dedicated deployments: chat, Responses, embeddings and transcription, `/v1/decisions` through System One, image generation on dedicated deployments (including the dashboard's `/predict` URL), and rerank on dedicated BEI deployments
- **Kimchi Provider** - New `kimchi` provider for chat, Responses, embeddings and list models (thanks [@arnasnn](https://github.com/arnasnn)!)
- **MachGen Provider** - New `machgen` provider for MachGen's image and video models: text-to-image, image edit, and async video generation with retrieve and download, settled and priced by the video job sweeper. `/v1/models` lists the models each key can use, with their task types. Set up from the UI or `providers.machgen` in config.json (thanks [@nishkarsh-machgen](https://github.com/nishkarsh-machgen)!)
- **Sarvam Token Factory v2** - Sarvam chat and model listing move to Token Factory v2, and Sarvam Prism serves `/v1/decisions` (thanks [@vikashmaddi-sarvam](https://github.com/vikashmaddi-sarvam)!)
  <Warning>
  `sarvam-30b` is no longer served. Use `sarvam-105b`.
  </Warning>
- **Gemini Decisions** - Gemini decision models (`gemini-decision-*`) serve `/v1/decisions` natively, and a new `input_file` part carries PDFs, audio and video. Empty or mistyped input is rejected before the call (thanks [@Xytronix](https://github.com/Xytronix)!)
- **Regex Key Aliases** - A key alias can be a `regex:` pattern over the requested model, with a `model_id` template that reuses its capture groups (for example `regex:(claude-.*)` → `global.anthropic.$1`), so one row aliases a whole model family. The model catalog resolves pattern aliases, and the key deployments table shows pattern rows
- **Datasheet Overrides** - Model pricing and capabilities can be edited from a datasheet editor under Models, through new override endpoints or `datasheet_overrides` in config.json. Overrides are stored separately and survive every upstream datasheet sync
- **Usage Estimates for Cancelled Streams** - A chat, text or Responses stream that is cancelled or times out has its missing usage estimated with a tokenizer from the output already received, and priced like reported usage. Estimated fields are marked in `usage.estimation`, and provider-reported fields are never replaced
- **Bedrock Native Structured Output** - Bedrock Converse sends `json_schema` response formats through native `outputConfig` for models that support it, and falls back to the synthetic tool for other models, for schemas Claude cannot accept, and once more if Bedrock rejects the native schema. The `supports_native_structured_output` datasheet field overrides the default per model
- **Custom Tools on Every Provider** - Custom (freeform) tools such as Codex's `apply_patch` are sent as function tools to every model without native custom tool support, and the model's calls come back to the client as custom tool calls on both Chat Completions and Responses, streaming included. Models marked `supports_custom_tools` keep the native form
- **Codex WebSocket Through ChatGPT Sign-In** - `/chatgpt_passthrough/backend-api/codex/responses` accepts the WebSocket Codex opens with `supports_websockets = true` and relays it to ChatGPT with the caller's ChatGPT token. Each turn is checked against the virtual key and logged and billed like a turn sent over HTTP. A request without a ChatGPT token gets a 426, which moves Codex to HTTP right away. The Codex model picker lists only the models the caller's virtual key allows
- **MCP Gateway Settings** - `slug_code_mode` turns Code Mode on or off for one client's `/mcp/<slug>` endpoint only. `mcp_client_metadata_url` lets Bifrost present a self-hosted Client ID Metadata Document when upstream authorization servers cannot reach it. `mcp_server_max_protocol_version` caps the MCP protocol version Bifrost's own `/mcp` serves, applied without a restart
- **Configurable OpenAPI MCP Spec Size** - The OpenAPI MCP spec size limit rises from 5 MiB to 32 MiB by default and is set with `mcp_openapi_max_spec_mb` (up to 256)
- **MCP Logs Dashboard** - MCP logs show a metric strip with sparklines and previous-period trends, a latency histogram and cancelled counts, readable error cards with formatted upstream JSON, and user, team and customer filters
- **Stop Reason Column** - The logs table has an optional stop reason column (thanks [@Constantine3](https://github.com/Constantine3)!)
- **Trace Dimensions on Child Spans** - An OTEL profile with `apply_trace_dimensions_to_child_spans` set merges the request's `x-bf-dim-*` dimensions onto every exported span (LLM call, plugin, retry, fallback, MCP tool), not only the root HTTP span. Span attributes win on conflict, and `path`, `method` and keys in reserved attribute namespaces (`gen_ai.`, `http.`, `bifrost.`, ...) are skipped (thanks [@devin-williams](https://github.com/devin-williams)!)
- **Provider Queue Wait Metric** - New `bifrost_provider_queue_wait_seconds` histogram records how long an attempt waits for a provider worker
- **opencode Sessions** - Requests from opencode carry a stable `x-opencode-session` header per virtual key, resolved from the client's headers (thanks [@sstreichan](https://github.com/sstreichan)!)
- **Agent Tracing and Log Previews** - Agent traces are easier to follow, and log rows for agent-loop requests preview the latest tool call or tool result instead of a blank message
- **Anthropic Thinking Block Binding** - `thinking.block_binding` is forwarded to the Claude API with its beta header
- **Fable 5.2 Fast Mode on Vertex** - `"speed": "fast"` is sent to Vertex for `claude-fable-5-2`
- **Databricks Scoped OAuth Secrets** - Databricks service principals whose OAuth secret is limited to specific scopes work without configuration: Bifrost retries the token request with the scopes its routes need, and a scope 403 is reported as the provider's own message
- **Virtual MCPs on Virtual Keys** - The virtual key details sheet lists the Virtual MCPs assigned to the key
- **FIPS-Approved Key Derivation** - In FIPS 140-3 mode, the encryption data key is derived with PBKDF2-HMAC-SHA-256 and passwords are hashed with PBKDF2-HMAC-SHA-256. Standard builds keep writing the earlier formats, and both formats stay readable, so a rolling deploy is safe
- **Model Routers for Any Record** - Model routers can be scoped to business units and to records of any custom entity type, beside teams and customers. Record levels are tried from the one closest to people upwards, and types on the same level alphabetically, so a business unit's routers come before a team's. Routing with only teams and customers does not change

- **Entity Types** - Teams and customers are now records of entity types, managed through one API at `/api/governance/entities/{type}`. A virtual key, budget or rate limit names one owner of any type. [Docs](https://docs.getbifrost.ai/features/governance/entity-types)
  <Warning>
  Before upgrading:

  1. Stop every server on the old version. Rolling upgrades and mixed versions are not supported.
  2. Back up the database. To go back to v2, restore that backup; v2 cannot run on the upgraded database.

  The team and customer routes, `team_id` and `customer_id` on virtual keys, and `teams` and `customers` in config.json still work and are deprecated. To move config.json to the new shape, run `bifrost-http -convert-config ./config.json -out ./config.new.json`. See the [migration guide](https://docs.getbifrost.ai/migration-guides/entity-types).
  </Warning>
- **Key Writes Answer 4xx for Bad Owners** - A virtual key write that names a missing or conflicting owner answers 400 or 409 where it used to answer 500
- **Entity Types in config.json** - `governance.entities` has one section per type, such as `"team": [...]`. With `source_of_truth: "config.json"`, a section deletes the stored records it does not declare, and a missing section leaves that type alone. A customer's `budget_id` is deprecated: set `owner_type` and `owner_id` on the budget
  <Warning>
  A model config or provider can no longer link a budget or rate limit that any record owns; before, only team-owned ones were refused. A record does not take a limit owned by something outside the file: a warning names the owner, and it is retried at each start. A budget listed on a record without an `id` is skipped with a warning. See [who holds a budget or rate limit](https://docs.getbifrost.ai/migration-guides/entity-types#who-holds-a-budget-or-rate-limit).
  </Warning>
- **Records Read from Memory** - `from_memory=true` on the entity list and read routes returns what the server holds in memory

## 🐞 Fixed

- **vLLM model discovery** - Model listings now respect each key’s configured served name on both native and OpenAI-compatible routes.
- **vLLM model listings by key** - Both management endpoints now report only models each selected key can serve, including shared aliases.

- **Anonymous Model Listing** - With auth enforced on inference, a model listing that presents no credential (`GET /v1/models`, `/openai/v1/models`, `/anthropic/v1/models`, `/genai/v1beta/models`) is refused once with the `virtual_key_required` 401 instead of being sent to every configured provider first, which logged one warning per provider for each anonymous request. The refusal no longer names a provider in `extra_fields.provider`
- **A2A push callback secrets stay the caller's values** - The notification token and callback credentials a client registers for an Agent Gateway push callback are stored exactly as given and sent back as the caller's values (HTTP drops leading whitespace from a token header), even when they start with `env.` or `vault.`; the gateway no longer reads them as references to its own environment or vault, and never writes them to a vault. With an encryption key they are encrypted. On a deployment with vault writes and no encryption key, a registration that carries a token or credentials is refused (JSON-RPC invalid params, REST `400`, naming the encryption key); registrations without them still work. Configure the same encryption key on every node before sending push traffic: a node that cannot decrypt a registration's secrets dead-letters its deliveries with `encryption key unavailable or wrong`.
  <Warning>
  Push registrations stored by an earlier release whose token or credentials start with `env.` or `vault.` are suspended on upgrade: their deliveries dead-letter on the first attempt with an error asking the client to register the push configuration again. Stop every node on an earlier release, including delivery-only nodes, before upgraded nodes take traffic. Dead-lettered deliveries are not retried; clients read the task's current state and re-register with the same task ID and config ID. Bifrost does not delete the shared vault entries earlier releases wrote under `<vault prefix>/config_agent_push_configs/<agent>/`; remove them once no node runs an earlier release. A downgrade target before this release resolves stored secrets again: keep push notifications off on it by setting `"a2a_external_client_url": ""` explicitly (removing the key keeps a URL saved in the database), checking that every node shows no External Client URL and its push ingress returns `503`, and deleting pending push deliveries first.
  </Warning>
- **Longer Default MCP Tool Timeout** - The default MCP tool execution timeout is now 180 seconds instead of 30 in the server defaults, `config.schema.json` and the dashboard. Tools backed by mail, SSH or build servers routinely ran past 30 seconds and failed. The same default bounds a whole code mode script, so a script can now run for up to 180 seconds; an auth-failure or dead-session retry shares the call's budget, so a hung server holds one call for at most 180 seconds. A stored timeout is kept across the upgrade unless startup applies `config.json`: with the default `split` source of truth that happens only when the file's `mcp.tool_manager_config` or `client` section changed, and with `source_of_truth: "config.json"` on every start for the sections the file has; a timeout the file omits then becomes 180 seconds and dashboard edits are replaced. The Helm chart keeps rendering `"30s"`, which a `sourceOfTruth: config.json` install reapplies on every start. For a change that lasts, set the timeout in `config.json` or the chart values. The stored hash of a `config.json` with only `mcp.tool_manager_config` now covers just what the file sets, so a later change to a default no longer reads as a file edit
- **Anthropic Passthrough Header Forwarding** - Claude Code API-key requests on `/v1/messages` now merge whitelisted Anthropic passthrough headers (`anthropic-beta`, `anthropic-version`, `anthropic-dangerous-direct-browser-access`) into existing `BifrostContextKeyExtraHeaders` instead of overwriting them, preserving headers forwarded via `header_filter_config.allowlist` (such as `User-Agent`) or `x-bf-eh-*`
- **A2A Push Relay Startup** - The HTTP server initializes tracing before the relay's first cleanup, fixing a startup data race for programs that embed Bifrost
- **Custom Provider Prefixes on Create** - A provider created through the API resolves by its `name/model` prefix as soon as its configuration is stored, so requests sent during the post-create reload and model discovery are no longer load balanced to another provider. A create that is rolled back also stops any workers such a request started
- **Mid-Conversation System Reminders** - Claude Code's trailing system reminder now keeps one form (native or `<system-reminder>`) across turns, decided from the messages actually sent. On Bedrock InvokeModel the changing form had invalidated the prompt cache every turn, cutting cached input and raising cost. The `<system-reminder>` envelope also drops its trailing newline, and the cache breakpoint stays on the marked block. Native placement is now controlled by the `supports_native_mid_conversation_system` datasheet field
- **Vertex Prompt Cache Misses** - Vertex Claude request bodies always end with `tools`, `system`, `messages`, so turn-to-turn cache reads no longer miss when a client sends `messages` first
- **Cached Tokens Counted Twice** - Anthropic streaming usage, on chat and Responses streams and on the passthrough route, counts each cached prompt token once, including upstreams such as kimi-code that report the cache split on `message_delta` (thanks [@is911](https://github.com/is911) and [@wangkanai](https://github.com/wangkanai)!)
- **Prompt Cache on Aliases** - Prompt cache auto-injection checks an alias's canonical model, so Bedrock application inference profile aliases for Claude get cache markers (thanks [@bardrop](https://github.com/bardrop)!)
- **prompt_cache_options** - `prompt_cache_options` reaches only the models that accept it, instead of failing requests to other providers
- **Anthropic Deferred Web Search** - A deferred web search is replayed without a made-up `web_search_tool_result`, and its late result stays in the next assistant message on replay, Responses and streams, so neither the continuation nor later turns 400
- **Anthropic MCP History on Chat Providers** - Messages requests whose history holds `mcp_tool_use` / `mcp_tool_result` or server-tool blocks no longer send a roleless message to OpenAI-compatible providers, and Responses items with no chat equivalent are dropped on the Responses-to-Chat fallback (thanks [@1AbdullahButt](https://github.com/1AbdullahButt)!)
- **Bedrock Structured Output Streams** - `/anthropic/v1/messages` with `output_config.format` on Bedrock Claude streams one well-formed text block, and a plain-text answer from a model that skips the synthetic tool is no longer lost
- **Bedrock base_url** - Bedrock honours `network_config.base_url` for Converse, InvokeModel, the OpenAI-compatible runtime, Nova Sonic realtime and ApplyGuardrail, and its HTTP client applies the same dial-time address policy as other providers
- **Bedrock Beta Headers** - A caller's `anthropic_beta` on Bedrock Converse is merged with the betas Bifrost derives instead of replacing them, so fine-grained tool streaming and server-tool betas keep working (thanks [@fus3r](https://github.com/fus3r)!)
- **Bedrock tool_reference Blocks** - Bedrock InvokeModel keeps `tool_reference` blocks inside a client `tool_result`, so deferred tools are expanded (thanks [@kunalgoesbyken](https://github.com/kunalgoesbyken)!)
- **Bedrock Computer Tools** - Claude Responses requests with a `computer` or `computer_use_preview` tool are served through InvokeModel instead of losing the tool, and replayed `tool_use` blocks keep `toolset_name` (thanks [@davidelct](https://github.com/davidelct)!)
- **Vertex Anthropic Betas** - Vertex receives Anthropic betas in the `anthropic-beta` header, including on CountTokens, instead of a body field it rejects
- **Bedrock Mantle OpenAI Models** - Unsupported effort-dependent sampling parameters are stripped for OpenAI models on Bedrock Mantle, as they are on OpenAI
- **Logprobs Across Formats** - Logprobs survive conversion between Chat Completions and Responses, streaming and non-streaming
- **Gemini Function Call IDs** - Gemini function calls without an ID get unique IDs, so parallel calls to the same tool pair with the right responses
- **Nested Custom Tool Names** - Chat custom tools keep the `name` and `description` nested under `custom`
- **Gemini Image Output Format** - `output_format` and `output_compression` map to Gemini image output options on Vertex, and the Gemini API no longer receives options it rejects (thanks [@carlreid](https://github.com/carlreid)!)
- **Mistral Reasoning Effort** - `reasoning_effort` follows each Mistral model's ladder instead of being rewritten to `high`
- **ElevenLabs Timestamps** - Speech `with_timestamps` returns character times instead of null (thanks [@abmorrill4](https://github.com/abmorrill4)!)
  <Warning>
  Breaking for Go SDK users: `SpeechAlignment.CharStartTimesMs` / `CharEndTimesMs` are renamed to `CharacterStartTimesSeconds` / `CharacterEndTimesSeconds`, and the JSON fields `char_*_times_ms` become `character_*_times_seconds`, in seconds.
  </Warning>
- **ElevenLabs WAV and Scribe Access** - Non-streaming `wav` speech returns a real WAV file, and Scribe transcription works with wildcard virtual keys
- **Empty Transcriptions** - Transcribing silence with `text`, `srt` or `vtt` output returns empty text instead of a 500
- **Unsupported Streaming Speech Models** - Streaming speech on OpenAI `tts-1` and `tts-1-hd` returns a 400 instead of a 500
- **GenAI Audio by URL** - A `/genai` request with an audio `fileData` URL is answered as a multimodal prompt instead of being rejected as a transcription
- **Vertex Model Listing** - Model listing on `us` and `eu` keys uses the same regional endpoint host as inference, and token errors show the underlying cause
- **allowed_models and Key Aliases** - A virtual key that allows a model also allows a key alias that resolves to it (thanks [@aharshit123456](https://github.com/aharshit123456)!)
- **Unprefixed Models on Keyless Providers** - Catalog-based provider resolution honours `SkipKeySelection`, so bare Claude Code model names work on the Anthropic passthrough (thanks [@cgtarmenta](https://github.com/cgtarmenta)!)
- **Model Parameters After URL Sync** - Stored model parameters stay in effect after the background model-parameters URL sync (thanks [@Constantine3](https://github.com/Constantine3)!)
- **Deterministic Config Hashes** - Provider config hashes no longer change with map order, so API-added keys are not dropped on restart (thanks [@rojinebrahimi](https://github.com/rojinebrahimi)!)
- **Seedance Video Tokens** - Seedance video settlements record their output tokens, so logs show them and virtual key token limits count them
- **Active Requests Gauge Leak** - A stream cancelled before the upstream's first byte no longer leaves `bifrost_active_requests` raised or its log row stuck in processing
- **Upstream Latency** - `bifrost_upstream_latency_seconds` no longer includes provider queue wait, retry backoff or other plugins' hooks (thanks [@sam-klaviyo](https://github.com/sam-klaviyo)!)
  <Note>
  Dashboards built on `bifrost_upstream_latency_seconds` will show lower values after upgrading. Queue wait is now in `bifrost_provider_queue_wait_seconds`.
  </Note>
- **Large File Uploads** - Multipart uploads are streamed to temp files and on to the provider instead of being held in memory, on the Files API (OpenAI, Azure), passthrough routes and transport plugins. Body size limits and their 413 still apply
- **Virtual Key Budgets** - Updating the budget of a config.json virtual key no longer fails with `invalid reset duration format` (thanks [@High-PO](https://github.com/High-PO)!). Moving a quarterly budget to another window, or updating a team's or customer's rate-limit maximum alone, no longer fails with a 500, and a budget window added with Reset Usage starts at zero
- **Virtual Key Active Defaults** - Editing a config.json key with `is_active` omitted preserves its stored state. The dashboard shows keys with a missing or null `is_active` as active (thanks [@Constantine3](https://github.com/Constantine3)!)
- **Team and Customer Saves** - Saving a customer or team no longer rewrites its teams, virtual keys or customer, and a team's virtual keys are charged to its new customer right after the change
- **Duplicate Provider Configs** - A virtual key naming the same provider twice is refused with a 400
- **MCP OAuth Consent** - The consent page no longer gets stuck when an expired SSO session is refreshed mid-flow, and abandoned client registrations are kept long enough for clients to retry
- **OAuth Grant Expiry** - The OAuth Grants page uses the configured access token TTL
- **OpenAPI MCP Tool Arguments** - OpenAPI-derived MCP tools give every argument a name clients accept, so they are no longer dropped
- **A2A Agents** - Valid A2A v1 agent cards register, native HTTP+JSON errors are preserved, and Agent Logs show Task artifacts and history
- **Log Retention on Postgres** - Retention deletes shrink their batch when they hit the statement timeout instead of failing on the same rows every pass, and retention tables get tighter autovacuum settings so they stop growing between vacuums
- **ClickHouse Hybrid Storage** - Object uploads update `has_object` in batches, which stops memory growth and dropped uploads
- **Log Filters** - Relay Logs filter values are read from the last 30 days, and MCP log team and customer filters match calls recorded under several of them
- **Encoded Request Paths** - Transport plugins see the raw encoded path, so an encoded traversal cannot disguise the route
- **Plugin Downloads** - URL-based plugins download only from hosts listed in `BIFROST_PLUGIN_URL_ALLOWLIST`, checked on every redirect
  <Warning>
  The allowlist is empty by default, so no plugin URL is fetched until its host is listed. Set `BIFROST_PLUGIN_URL_ALLOWLIST` (comma-separated hosts, `*.example.com` or `*`) before upgrading if you load plugins from a URL.
  </Warning>
- **Dashboard** - Log headers and the date picker fit on mobile, the upgrading screen appears only when the server confirms a chunk is gone, and the datasheet editor hides entries without a provider
- **Chat Completions** - Parsed native and OpenAI-compatible chat requests now return HTTP 400 `invalid_request_error` for a missing, null or empty message `role`. Clients that previously received 200 from a permissive backend such as Ollama must supply a role for every message

## 🔧 Maintenance

- **Dependency Upgrades** - brotli 1.2.8, A2A SDK 2.8.0 and Dependabot updates

## 🗄️ Database Migrations

- **add_agent_push_config_secret_storage_column** - Adds a nullable `secret_storage` column to `config_agent_push_configs`. It is a catalog change only: no row is read, rewritten or backfilled, and the lock wait is bounded. Older binaries ignore the column. Non-reversible: dropping it would lose how each push registration's callback secrets are stored.
- **add_coreweave_forge_key_config_column** - Adds a nullable `coreweave_forge_project` column to `config_keys` for the optional per-key CoreWeave Forge billing project. No existing row is rewritten. Reversible: rolls back by dropping the column.
- `normalize_virtual_key_is_active` sets legacy NULL active states to `true` during startup. The migration is irreversible because repaired keys and previously active keys have the same stored value.
<Warning>
This release adds columns to the `logs` table (`logs_add_model_routing_columns`) and the `agent_logs` table (`agent_logs_add_caller_correlation_id_column`). Bifrost handles concurrent access on the application side, but on large log tables the change still takes locks and adds load. Deploy during a low-traffic window.
</Warning>

- **add_usage_estimation_tokenizers_json_column** - Adds the nullable tokenizer settings column to `config_client` for usage estimation. Reversible: rolls back by dropping the column.
- **add_datasheet_overrides_table** - Creates `governance_datasheet_overrides`. Non-reversible: dropping it would delete user datasheet edits. The table is additive and older binaries ignore it.
- **add_databricks_scopes_column** - Adds `databricks_scopes` to `config_keys`. Reversible: rolls back by dropping the column.
- **add_model_routing_suggestion_schedules_table** - Creates the phrase suggestion schedules table. Reversible: rolls back by dropping the table.
- **add_model_routers_table** - Creates `model_routers`. Non-reversible: dropping it would delete every model router.
- **add_model_router_targets_and_routing** - Creates `model_router_targets` and adds routing columns to `model_routers`. Non-reversible: dropping it would delete every router's targets.
- **add_model_router_suggestions_tier_columns** - Adds suggestion tier columns to `model_routers`. Reversible: rolls back by dropping the columns.
- **add_mcp_client_server_type_on_slug_column** - Adds the nullable `slug_code_mode` setting to `config_mcp_clients`. Reversible: rolls back by dropping the column.
- **add_mcp_client_metadata_url_columns** - Adds `config_client.mcp_client_metadata_url` and `oauth_configs.client_metadata_document`. Non-reversible: dropping them would discard the hosted document URL and which OAuth configs use Bifrost's document.
- **add_client_config_mcp_openapi_max_spec_mb_column** - Adds `mcp_openapi_max_spec_mb` to `config_client`. Reversible: rolls back by dropping the column.
- **add_client_config_bifrost_url_and_bifrost_mcp_columns** - Adds the Bifrost URL and Bifrost MCP settings to `config_client`. Reversible: rolls back by dropping the columns.
- **add_framework_config_openapi_url_column** - Adds the OpenAPI URL to the framework config. Reversible: rolls back by dropping the column.
- **add_warp_management_writes_column** - Adds `management_writes` to the Warp config. Reversible: without the column Warp offers reads only.
- **add_client_config_entity_access_profile_mode_column** - Adds `entity_access_profile_mode` (default `union`) to `config_client`. Reversible: rolls back by dropping the column.
- **add_budget_business_unit_id_column** - Adds a nullable `business_unit_id` owner column to `governance_budgets`. Reversible: rolls back by dropping the column.
- **add_budget_business_unit_id_index** - Builds the `business_unit_id` index concurrently on PostgreSQL. Reversible: rolls back by dropping the index.
- **add_oauth2_authorize_requests_device_code_columns** - Adds the nullable `device_code_hash` and `user_code_hash` columns to `oauth2_authorize_requests`, with a bounded lock wait on PostgreSQL. Reversible: only short-lived sign-in state is dropped.
- **add_oauth2_authorize_requests_device_code_indexes** - Builds their unique indexes concurrently on PostgreSQL, so writes are never blocked. Reversible: rolls back by dropping the indexes.
- **add_client_config_mcp_server_max_protocol_version_column** - Adds `mcp_server_max_protocol_version` to `config_client`. Reversible: without the column `/mcp` serves every version, as before.
- **add_disable_bifrost_user_agent_column** - Adds `disable_bifrost_user_agent` (default `false`) to `config_client`. Reversible: rolls back by dropping the column.
- **agent_logs_add_caller_correlation_id_column** - Adds `caller_correlation_id` to `agent_logs`. Non-reversible once any row records a value: the rollback refuses while one does.
- **logs_add_model_routing_suggestion_tables** - Creates the log-store tables for phrase suggestions. Reversible: rolls back by dropping the tables.
- **logs_add_model_routing_columns** - Adds model router columns to `logs`. Non-reversible once any log records a router: the router a request was routed by cannot be recaptured, so the rollback refuses while one does.
- **logs_tune_retention_autovacuum** - Sets `autovacuum_vacuum_scale_factor=0.01` and `autovacuum_vacuum_threshold=10000` on the Postgres retention tables. Reversible: rolls back by resetting the options.
- **MCP client config hash includes tool pricing** (boot-time data update, no schema change) - On the first boot, each config.json MCP client that declares `tool_pricing` and whose config.json entry is unchanged keeps its stored row, including dashboard edits, gets any tool price the row lacks filled from config.json (a stored price wins), and has its stored config hash moved to the new form once. Clients without `tool_pricing` are not touched. Rolling back, or a node on an earlier release booting after an upgraded node has, re-applies those clients from config.json once, because the earlier hash no longer matches, which overwrites dashboard edits to their other fields. From this release, changing a price a config.json MCP client already declares in `tool_pricing` counts as a change to that client, so the next boot applies the client from config.json, as for any other field. Adding `tool_pricing` to a config.json client that declared none only adds the prices the stored client lacks: a price already set from the dashboard or API is kept, as in earlier releases.

- **Entity records** (one-time data upgrade) - Teams and customers are copied into entity records, their associations into links, and virtual keys, budgets and rate limits get an owner type and ID. It runs on one server at a time, before config.json is applied. A limit that already has an owner keeps it. A rate limit several teams or customers shared is copied, usage included, so each has its own. The old tables stay but are no longer used. Not reversible: restore a backup to go back.

Apart from the entity records upgrade, new migrations add tables, nullable columns or indexes. A rolling deploy to this release is not supported. The MCP client hash update above writes rows at boot: on the first boot, each such client with a tool price to fill gets one row update, through the normal MCP client update, that carries its stored fields, the filled prices and the new hash; a client with nothing to fill only has its stored hash moved.

## 🐙 Closed GitHub Issues

- [#123](https://github.com/maximhq/bifrost/issues/123) - Files API Support
- [#3770](https://github.com/maximhq/bifrost/issues/3770) - Propagate x-bf-dim-* headers to all spans in a trace, not just the root HTTP span
- [#4965](https://github.com/maximhq/bifrost/issues/4965) - [Bug]: Bedrock never activates fine-grained-tool-streaming - tool.eager_input_streaming is silently dropped
- [#5272](https://github.com/maximhq/bifrost/issues/5272) - [Bug] Bedrock provider ignores Helm network_config.base_url (and AWS_ENDPOINT_URL_*), falls back to default public runtime URL
- [#5354](https://github.com/maximhq/bifrost/issues/5354) - [Bug]: Anthropic streaming usage double-counts cache-read tokens (~2× prompt_tokens inflation)
- [#5510](https://github.com/maximhq/bifrost/issues/5510) - [Bug]: Anthropic passthrough double-counts cache-read tokens for Kimi-compatible streams
- [#5792](https://github.com/maximhq/bifrost/issues/5792) - [Bug]: Anthropic passthrough rejects bare (unprefixed) Claude Code model names with "could not auto resolve a provider"
- [#6406](https://github.com/maximhq/bifrost/issues/6406) - Vertex: prompt cache mostly misses because `messages` is serialized before `system`/`tools`
- [#6815](https://github.com/maximhq/bifrost/issues/6815) - [Feature]: forward x-opencode-session on opencode requests
- [#7963](https://github.com/maximhq/bifrost/issues/7963) - [Feature]: Claude Code gateway sign-in (/login → Cloud gateway) for Bifrost
- [#8073](https://github.com/maximhq/bifrost/issues/8073) - Custom model-parameters rows stop applying after the background model-parameters URL sync
- [#8094](https://github.com/maximhq/bifrost/issues/8094) - [Bug]: Provider config hash is non-deterministic when maps have 2+ entries; API-added keys dropped on restart
- [#8467](https://github.com/maximhq/bifrost/issues/8467) - [Bug]: ElevenLabs Scribe is blocked by wildcard virtual-key permissions despite appearing in Models
- [#8976](https://github.com/maximhq/bifrost/issues/8976) - [Bug]: /bedrock/model/{id}/invoke drops tool_reference blocks inside tool_result, so deferred tools are never expanded
- [#9276](https://github.com/maximhq/bifrost/issues/9276) - [Feature]: Add Kimchi as a first-class provider
- [#9298](https://github.com/maximhq/bifrost/issues/9298) - [Bug]: /v1/chat/completions accepts messages missing the required "role" attribute
- [#9579](https://github.com/maximhq/bifrost/issues/9579) - [Bug]: bifrost_upstream_latency_seconds includes provider queue wait
- [#9591](https://github.com/maximhq/bifrost/issues/9591) - [Bug]: /anthropic/v1/messages injects web_search_tool_result after a deferred server_tool_use, so the mixed-tool continuation 400s (tool_use without tool_result)
- [#9721](https://github.com/maximhq/bifrost/issues/9721) - [Bug]: Anthropic→OpenAI conversion drops role on messages containing mcp_tool_use/mcp_tool_result blocks, causing 400 from all OpenAI-compatible providers
- [#9731](https://github.com/maximhq/bifrost/issues/9731) - Mistral: every reasoning_effort is rewritten to "high" (Mistral now accepts low…max per model)
- [#9788](https://github.com/maximhq/bifrost/issues/9788) - [Bug]: ElevenLabs speech with_timestamps returns null char_start_times_ms / char_end_times_ms
- [#9846](https://github.com/maximhq/bifrost/issues/9846) - [Feature]: Add option to show stop reason as a column.
- [#10026](https://github.com/maximhq/bifrost/issues/10026) - [Bug]: prompt_cache auto_inject checks r.Model, not the canonical model
- [#10132](https://github.com/maximhq/bifrost/issues/10132) - [Bug]: Updating the budget of a config.json virtual key fails with "invalid reset duration format: "
