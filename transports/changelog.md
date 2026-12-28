## ✨ Features

- **ChatGPT Sign-In Requests Outside Limits** - New OpenAI provider setting `openai_config.exclude_chatgpt_passthrough_from_limits` leaves Codex requests sent on the caller's own ChatGPT sign-in token (`/chatgpt_passthrough`, over HTTP or the Codex WebSocket) out of budgets and rate limits. Their cost is still logged, the log row carries `usage_not_charged`, and the Logs and Dashboard pages can filter on it. Off by default
- **Agents on Amazon Bedrock AgentCore** - Agent Gateway can register and call agents that require AWS IAM (SigV4) signing. Bifrost signs the card fetch and every call with the identity it runs as or a role it assumes. The query string of a registered card URL is now sent on calls too. See Breaking Changes
- **Native Decisions on Vertex AI** - Gemini Decision models on Vertex are served by Vertex's own decisions endpoint and are no longer emulated. Decision-model pickers in the dashboard now offer providers from the gateway's decisions model listing
- **Azure Claude File Storage** - The `x-bf-file-store` header (`openai` or `anthropic`) sends Azure file operations to the Foundry Claude file store. Requests without the header keep using the Azure OpenAI store
- **Incremental Custom Tool Input** - Input for custom tools such as `apply_patch` now streams as it is generated, on both the Responses and Chat streams. See Breaking Changes
- **Safeguard Review Thresholds** - The classifier and reviewer cut-offs for gateway review of Claude Code tool calls are configurable, and each call's scores are recorded on the log row. The built-in review policy is rewritten around scored bands, and a classifier pair whose reviewer is not a chat model is refused on save
  <Note>
  Review verdicts can shift on borderline calls because the default policy changed. Nodes older than v2.10.0 ignore the thresholds and review at 50, so finish the upgrade before tuning them.
  </Note>
- **Gemini Thinking Flag in Model Listings** - Gemini model listings carry the per-model `thinking` flag
- **OTel Metrics Batch Size** - New `metrics_max_export_batch_size` option on OTel profiles splits a metrics push that is larger than the limit into several requests. Unset means no limit
- **Third-Party License Inventory** - Gateway images and release binaries ship a generated `THIRD_PARTY_LICENSES.txt`
- **Go 1.27.5** - The gateway and all modules build with Go 1.27.5, with upgraded pgx, x/net, go-jose, pion, grpc-gateway and OpenTelemetry exporters. See Breaking Changes

## ⚠️ Breaking Changes

- **Postgres `sslmode=verify-ca` Checks the Host Name** - pgx 5.14 changes `verify-ca` when no root certificate is configured.
  <Warning>
  Deployments that set `ssl_mode: verify-ca` and connect to a host whose certificate names a different host will fail to connect. Set `PGSSLROOTCERT` to the CA file to keep CA-only checking, or connect by the name on the certificate.
  </Warning>
- **Native Go Plugins Need Go 1.27.5** - The gateway is built with Go 1.27.5.
  <Warning>
  Any externally built `.so` plugin must be rebuilt with exactly Go 1.27.5 to load against the new binaries.
  </Warning>
- **Typesafe Model Listing** - `/v1/models` and `/typesafe/v1/models` return what the Typesafe endpoint lists, with no built-in catalog.
  <Warning>
  Clients that read versioned IDs such as `jev-1.13.0` from the listing now see only the aliases the endpoint lists (`jev-latest`, `jev-preview`). A failed upstream listing call returns an error. Versioned IDs still work in requests: send them directly or look them up in the model datasheet.
  </Warning>
- **Claude Reasoning Items on `/v1/responses`** - Every Claude host returns the same reasoning item shape.
  <Warning>
  Each thinking block is its own reasoning item. The thinking text is in `summary` and the signature is in `encrypted_content`. Clients that read `reasoning_text` content or expected one merged item must read `summary`. Replaying the item as returned keeps the signature valid.
  </Warning>
- **Custom Tool Input Arrives in Several Events** - See Incremental Custom Tool Input.
  <Warning>
  Clients that expected one `custom_tool_call_input.delta` event (Responses) or one custom tool-call delta (Chat) now receive several. Concatenate them. The joined input is unchanged.
  </Warning>
- **Agent Card URL Query Is Sent on Calls** - See Agents on Amazon Bedrock AgentCore.
  <Warning>
  An agent registered with a card URL that has a query string starts receiving that query on every call after the upgrade. Remove it from the registered URL if the agent must not receive it.
  </Warning>
- **Go SDK: Cost Functions Take `RoutingInfo`** - `CalculateCostForUsage` and `CalculateCostBreakdownForUsage` changed on `datasheet.Store` and `ModelCatalog`.
  <Warning>
  Replace `(usage, provider, model, requestType, scopes)` with `(usage, schemas.RoutingInfo{Provider: provider, Model: model}, requestType, scopes)`. Behaviour is the same when no alias or fallback is set.
  </Warning>
- **Go SDK: New Interface Methods** - Three exported interfaces gained a method.
  <Warning>
  `governance.BaseGovernancePlugin` and `routing.Governance` gain `ResolveFallbackAccess`; a plugin that embeds `*governance.GovernancePlugin` inherits it. `configstore.ConfigStore` gains `RecordOAuthFlowDestination`. Out-of-tree implementations and mocks must add them.
  </Warning>
- **Go SDK: AWS SigV4 Types Moved** - SigV4 signing is shared by MCP and agents.
  <Warning>
  `schemas.MCPAWSSigV4Config` is now `schemas.AWSSigV4Config`, and the signing helpers moved from `core/mcp/utils` to `core/providers/utils/awsauth`. Update the type name and import path. The API, `config.json` and stored data are unchanged.
  </Warning>
- **Go SDK: Provider Helper Signatures** - Several exported converter helpers take an extra argument.
  <Warning>
  `BedrockConverseResponse.ToBifrostResponsesResponse` and `ConvertBedrockMessagesToBifrostMessages` take a model argument (pass the Bedrock model id, or `""` for the old behaviour). `RewriteChatCustomTools`, `RewriteResponsesCustomTools` and `ResponsesAdditionalToolsNeedHoist` take an `allowsNative func() bool`. `anthropic.StripUnsupportedFieldsFromRawBody` takes `nativeStructuredOutput bool`. The `logstore.LogSafeguards.Await` callback takes a `schemas.SafeguardReport`.
  </Warning>

## 🐞 Fixed

- **Wildcard Virtual Keys with Caller Credentials** - A request that brings its own credential (`x-bf-direct-key`, a Claude Code OAuth token, a ChatGPT or Codex token) under a virtual key allowing `["*"]` is no longer refused with 403 when no configured key serves the model
- **Bedrock Redacted Thinking** - Claude's redacted thinking survives replay through Converse, Chat and the `/bedrock/model/{id}/invoke` routes, and across hosts, where it was lost or rejected with "Invalid signature in thinking block"
- **Bedrock GPT Tools** - Custom tools go out as function tools when the attempt is routed through Converse, `allowed_tools` is filtered to the tools that survive conversion, structured output stays pinned when reasoning is on, and custom tool input is restored on truncated output
- **Gemini SDK Field Names on `/genai`** - Requests written in snake case by the google-genai Python SDK and Google ADK keep their tool schemas, schema constraints and `topK`
- **Strict Tools on Vertex Claude** - A Vertex key with `use_native_structured_output` keeps `tools[].strict` for Claude models that support it
- **Pricing of Failed or Cancelled Requests** - Partial usage on a request served through a deployment alias is priced with the resolved model and no longer at 0. See Breaking Changes
- **Semantic Cache Direct Hits with Tool History** - Anthropic requests with assistant `tool_use` or content-block history now hit the direct cache; the random item id is left out of the hash
- **Vector Store Indexes** - Qdrant, Weaviate and Redis/Valkey index only filterable fields in annotated schemas, which cuts memory used by cached response payloads. Redis/Valkey reads payload fields with `HMGET` (works on Amazon MemoryDB) and recreates a lost index on the next search
- **Redis Cache Expiry** - Redis/Valkey semantic cache entries expire natively at their deadline. Existing entries need the one-time expiry repair described in the Redis docs
- **Codex Routes on `/chatgpt_passthrough`** - Image generation and edit, realtime calls, trace summarize and compaction routes are forwarded
- **Realtime WebSocket with Auth Middleware Users** - With `enforce_auth_on_inference` on, a WebSocket upgrade from a caller an auth middleware authenticated as a user is no longer refused with 401
- **Per-User MCP OAuth Sign-In** - Starting a per-user OAuth flow again while an attempt is pending keeps that attempt, so a sign-in already at the consent page still completes
- **MCP `list_changed` Scope** - A per-user discovery change notifies only that caller's sessions
- **MCP Server Auth After config.json Changes** - `mcp_server_auth_mode` and `oauth2_server_config` keep their stored values when the `client` section omits them
- **Virtual Key Rotation from config.json** - The previous value is stored as the resolved key, not its env or vault reference, so a removed variable no longer stops the boot
- **Config Shared Across Processes** - The framework config (pricing, model parameters and sync intervals) and datasheet overrides are reloaded from the config store, so a change saved by another process applies without a restart
- **Safeguard Review Inputs** - Empty `autoMode` lists keep the built-in rules, and Claude Code system reminders are left out of the transcript sent to the classifier
- **Metadata Filters on Booleans** - Log metadata filter values `true` and `false` match both JSON booleans and strings on SQLite, Postgres and ClickHouse
- **Prometheus Labels with Invalid UTF-8** - The `path` label and `x-bf-dim-*` dimension values are sanitized, so HTTP metrics are no longer rejected

## 🗄️ Database Migrations

- **add_safeguard_threshold_columns** - Adds nullable `safeguards_classifier_threshold` and `safeguards_reviewer_threshold` columns to `config_client`. Reversible: rolls back cleanly by dropping the two columns. Safe for a rolling deploy, older binaries ignore the columns.
- **Lock tables** - This migration does not touch a lock table. It changes `config_client`, so no low-traffic window is needed.

## 🐙 Closed GitHub Issues

- [#8426](https://github.com/maximhq/bifrost/issues/8426) - Qdrant vector store indexes non-filterable `response` payload, causing large RAM usage / OOM
- [#9518](https://github.com/maximhq/bifrost/issues/9518) - semantic_cache: Anthropic requests with tool_use history never hit the direct cache (random fc_ id in the hashed input)
- [#10177](https://github.com/maximhq/bifrost/issues/10177) - Bedrock Converse drops `reasoning.encrypted` (redacted thinking) when replaying a Claude assistant turn
