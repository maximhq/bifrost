## ✨ Features

- **Client Disconnect Policy** - Providers accept `on_client_disconnect` with separate `unary` and `stream` modes. `cancel` (default) closes the upstream call as before, `complete` lets it finish and logs its real usage, and `complete_if_billed` lets it finish only for models whose datasheet says the provider bills the full response on cancel.
- **Regional Processing Uplift** - OpenAI providers pointed at `us.api.openai.com` or `eu.api.openai.com` are priced with the datasheet's `regional_processing_uplift_multiplier_us` / `_eu`. The region stays on log rows, streams and batches so recalculated and settled costs keep the uplift, and both multipliers can be overridden in custom pricing.
- **Deferred Service Tier** - Vertex Interactions requests that report `service_tier: "deferred"` are priced at new deferred input, output and cache-read rates. Gemini Interactions now forwards and returns the `deferred` tier on the Responses API.
- **OpenAI Background Responses Accounting** - `background: true` runs are billed once through job accounting instead of on every retrieve or cancel. A broken background stream bills the whole run, and server tools charged outside tokens (code interpreter and shell containers, the image generation tool) are priced at settlement.
- **Upstream Request IDs in Logs** - Log rows record the provider's request IDs for each attempt (`request-id`, `x-request-id`, `apim-request-id` and similar), so a refused attempt can be traced even after a retry succeeds.
- **Safeguards in Logs** - Log rows record whether safeguards were sent to the provider (`safeguards_sent`) and whether its response carried non-empty `safeguard_results` (`safeguard_results_received`).
- **Azure Count Tokens** - `POST /v1/responses/input_tokens` and the `/openai` and `/anthropic` count-tokens routes now work for Azure. Claude deployments use the Anthropic count-tokens endpoint and OpenAI deployments use `responses/input_tokens`.
- **Vertex Native Structured Output** - Vertex keys accept an opt-in `use_native_structured_output`. With it on, Claude `response_format` and `text.format` are sent as native `output_config.format` instead of a synthetic tool, so models that reject forced tool use (Sonnet 5.5, Opus 5.5) still follow the schema.
- **GPT-6.3 Astra on the Responses API** - Bifrost accepts the flat `input_audio` shape (`audio_url`, `file_id`, raw PCM with `format`), the `video_read` tool with `input_video_reference`, and persistent reasoning with the `clock` tool. Each is sent only to models whose datasheet supports it; elsewhere it is dropped and listed in `extra_fields`. Non-streaming OpenAI Responses now report dropped tools and params in `extra_fields` too.
- **Meta Muse on Vertex** - Muse models route through the `meta` publisher's Responses API. A `meta/` prefix on the model ID is stripped from the outgoing body, so IDs returned by model listing work as is.
- **Disable Store on Bedrock, Bedrock Mantle and Vertex** - `openai_config.disable_store` now forces `store=false` on the OpenAI-compatible chat and Responses paths of these providers, unary and streaming.
- **Amazon Ergo Reasoning Effort** - Bedrock Converse sends reasoning effort to Amazon Ergo models (`low` to `max`). `minimal` maps to `low` and `none` sends nothing.
- **Gemini Decisions Media Processing** - `/v1/decisions` and the Go SDK accept `processing` options for page and spreadsheet selection, audio and video clipping, video sampling and content layers, plus audio channels, sample rate and citations. A prompt Gemini blocks returns 400 with its block reason.
- **Stop Sequence on Chat Completions** - Chat choices report `stop_sequence` (the custom stop sequence that matched) and `stop_details` (refusal detail), unary and streamed, as `/v1/responses` already does. Anthropic chat stream egress now returns `stop_reason: stop_sequence` with the matched string instead of `end_turn`.
  <Note>
  The undocumented `stop` key on non-streaming chat choices is deprecated. It mirrors `stop_sequence` for now and will be removed in the next release.
  </Note>
- **MCP OAuth return_url** - MCP OAuth sign-ins accept a `return_url`: an absolute URL whose origin is on the new admin-managed allowlist, or a dashboard path under `/workspace/`. The callback returns the browser there with `status` and, on failure, `error`.
  <Note>
  `"origin": "home"` on per-user sign-in is deprecated and will be removed in a future major version. Send `"return_url": "/workspace/home?tab=access"` instead; `return_url` wins when both are sent.
  </Note>
- **Last Signed-In User for MCP Discovery** - Per-user OAuth MCP servers can keep their tool list refreshing with the most recent user's credential when the admin sign-in expires. Set `last_user_credential` per server (`inherit`, `enabled`, `disabled`) or `client.mcp_last_user_credential` globally. The dashboard shows whose credential is in use.
- **Never Reset Duration** - Budgets and token and request rate limits accept `"never"` as a reset duration, a lifetime cap that no reset clears, on every owner.
- **Canonical Model Names on Histograms** - `/api/logs/histogram/models` and `/api/logs/histogram/cost` return `canonical_model_names`, a map from each model key to the `model_name` set on the alias it resolved through. Clients can label provider-specific IDs, such as Bedrock model IDs, without their own mapping.

## ⚠️ Breaking Changes

- **Nil-Context Go SDK Calls** - Go SDK requests sent with a `nil` context no longer share state with the client.
  <Warning>
  Go SDK users passing a `nil` `*schemas.BifrostContext`: these requests no longer inherit values from `bifrost.ctx` or the `Init` parent context (`BifrostContextKeyVirtualKey`, `BifrostContextKeyAPIKeyName`, `BifrostContextKeyAPIKeyID`, `BifrostContextKeyAvailableProviders`, or custom plugin keys). Pass an explicit `*schemas.BifrostContext` when you share key selection, governance, or custom values across calls.
  </Warning>
- **Go Interfaces Gained Methods** - Custom implementations and mocks of three exported interfaces must be updated.
  <Warning>
  `schemas.OAuth2Provider`: `InitiateUserOAuthFlow` takes a new last parameter, `returnURL string`, and the interface adds `GetLastUserAccessToken`. `schemas.MCPCredentialStore` adds `TryAdminConnectionHeaders`. `configstore.ConfigStore` adds `GetLastSignedInOauthUserTokens`, `SetOauthStandInToken` and `GetOauthStandInTokensByMCPClientIDs`, and `GetGovernanceConfig`, `GetVirtualKeyProviderConfigs` and `GetVirtualKeyMCPConfigs` take an optional `tx ...*gorm.DB`. Callers compile unchanged. Implementers do not.
  </Warning>
- **Go Helper Signatures** - Two exported helpers changed.
  <Warning>
  `openai.HandleOpenAICountTokensRequest` takes an auth header map instead of a `schemas.Key`; pass `openai.BearerAuthHeader(key)`. `schemas.ParseMCPServerTypeOnSlug` is removed; use `schemas.MCPServerTypeOnSlug(v).Validate()` or unmarshal the JSON value.
  </Warning>
- **Histogram Timezone Validation** - Histogram routes now validate `?timezone=` and bucket weeks from Monday.
  <Warning>
  `/api/logs/histogram/*`, the dashboard, MCP, relay log and agent history histograms return 400 for a zone that does not load and for `Local`. Before, any value was ignored. Weekly buckets now start on Monday, UTC included; before, they started on Thursday. Clients that compare weekly totals across the upgrade will see different bucket boundaries.
  </Warning>
- **Malformed Gemini Output Is an Error** - Gemini and Vertex Gemini answers that finish with `MALFORMED_RESPONSE` or `MALFORMED_FUNCTION_CALL` and no content now fail.
  <Warning>
  These answers return a 502 with error type `malformed_response` or `malformed_function_call`. Before, they returned a successful empty completion (`end_turn` with empty `content` on `/anthropic`). The 502 is retried and can fall back. Clients that treated an empty answer as success now get an error once retries run out.
  </Warning>
- **Gemini Call IDs No Longer Carry Thought Signatures** - Tool call IDs from Gemini are short and unmodified.
  <Warning>
  The `<id>_ts_<signature>` form is gone. On `/v1/responses` the signature travels in a reasoning item placed before the call (`encrypted_content` starting with `bfts_<call_id>:`). On `/anthropic` it travels in a `redacted_thinking` block. Clients that parsed `_ts_` out of call IDs must read the reasoning item instead, and must replay it with the history. Conversations recorded with the old IDs still replay.
  </Warning>
- **No Usage on OpenAI Background Creates** - With job accounting on, a `background: true` create response carries no usage.
  <Warning>
  The run is billed once when it settles, from the usage on its final read. Clients that read usage from the create response must read it from the final retrieve instead. Without job accounting, nothing changes.
  </Warning>
- **"never" Reset Duration in Mixed-Version Clusters** - Older nodes cannot parse a `"never"` reset duration.
  <Warning>
  During a rolling upgrade, a node still on an older version keeps enforcing a budget or rate limit whose reset duration is `"never"`, but logs parse errors for it. Finish upgrading every node before you set `"never"` on any budget or rate limit.
  </Warning>

## 🐞 Fixed

- **Histograms in the Viewer's Timezone** - Histogram routes accept `?timezone=` (IANA zone; an unknown zone or `Local` returns 400). Day and longer buckets start at local midnight and weeks start on Monday. The dashboard and logs charts send the viewer's zone and show it in tooltips.
- **Per-Message Effort** - A trailing effort-only system message (as sent by Pi) is forwarded natively on Anthropic, Vertex, Azure/Foundry and Bedrock InvokeModel for Fable 5.1/5.2, Mythos 5.1/5.2, Opus 5/5.5, Sonnet 5.5 and Haiku 5.5. Elsewhere it is dropped and the reply runs at the effort in effect, instead of failing the request.
- **Bedrock Count Tokens** - `/bedrock/model/{id}/count-tokens` returns real AWS counts for Claude Code instead of byte estimates. Bifrost now counts under the base model ID and strips `output_config.effort` and `eager_input_streaming`, which AWS CountTokens rejects.
- **Databricks Native APIs** - Databricks serves Claude through the Anthropic Messages API, Gemini through its native API and GPT through the Responses API. PDFs, `cache_control`, Anthropic tools, Gemini JSON Schema keywords and GPT tools with `reasoning_effort` no longer get dropped or rejected.
- **Error Message on Content-Hidden Logs** - With content logging off, a failed request's log row keeps a trimmed error (the message capped at 2 KB, type, code, status, provider and model), so error breakdowns keep working.
- **Logging Overrides on WebSocket Sessions** - Realtime and Live WebSocket sessions honor `x-bf-disable-content-logging` when `allow_per_request_content_storage_override` is on, as plain HTTP requests do.
- **Governance Config Sync** - The startup `config.json` governance sync no longer deadlocks with the usage dump on Postgres. It locks rows in id order, locks only the limits it changes outside source-of-truth mode, and retries on conflict.
- **Atomic Governance Sync** - The governance sync, prune included, runs in one transaction, and memory is loaded from the store after commit. Under `source_of_truth: config.json`, a virtual key given a new id with the same value or name no longer stops startup.
- **Calendar Alignment Switched On** - Turning `calendar_aligned` on in `config.json` re-anchors existing budget and rate limit windows instead of letting the next reset sweep clear them early. Customer, team and model-limit tables now show the calendar suffix on reset labels.
- **Matview Refresh Timeout** - On Postgres, `matview_refresh_timeout` is capped at 4 hours instead of 30 minutes, so large `mv_logs_hourly` refreshes can finish.
- **Bedrock Empty Tool Description** - An empty tool description is sent to Converse as `"Function tool"` instead of `""`, which Bedrock rejects.
- **Vertex Model Listing Without a Project** - A 403 from the Model Garden list is retried once with `X-Goog-User-Project` set to the key's project ID, so gcloud user logins and workload identity can list models.
- **Gemini Thought Signatures and Tool Call IDs** - Thought signatures travel in reasoning items instead of being appended to the call ID, so IDs stay short enough for Codex. Streamed tool calls no longer collide on a fallback ID, and results stay paired with their calls.
- **Trailing Redacted Thinking on Anthropic Streams** - A signature-only reasoning item after the text answer is dropped at the end of an Anthropic-format stream, so clients such as Claude Code read the text as the last block.
- **Converse Stream Signature-Only Reasoning** - The Bedrock Converse stream encoder no longer emits a duplicate `contentBlockStop` for a signature-only reasoning item.
- **Multiple Choices in Streams** - Chat and text streams with `n>1` accumulate each choice separately, so logs, guardrails and finish reasons no longer mix choices.
- **MCP Protocol Version from the Body** - The MCP gateway accepts a `POST` that names its protocol version only in `params._meta`. An explicit `MCP-Protocol-Version` header still wins.
- **Logs Pages on Small Screens** - The MCP and relay logs pages scroll on small screens instead of clipping the table.
- **Malformed Gemini Output** - Malformed Gemini output returns a retryable 502 instead of a 200 with an empty answer (thanks [@StevenACoffman](https://github.com/StevenACoffman)!)
- **Bedrock Cache-Write TTL Usage** - Bedrock Invoke responses keep the 5m and 1h cache-write TTL usage breakdown (thanks [@gauravch-code](https://github.com/gauravch-code)!)
- **Zero Provider Cost** - A provider-reported zero `usage.cost` returns as `total_cost` 0 instead of an empty cost object (thanks [@kunalgoesbyken](https://github.com/kunalgoesbyken)!)
- **Anthropic Tool Schema Root** - Every Anthropic custom tool `input_schema` is sent with a `"type":"object"` root. A typeless root gets the type added with its other keys kept, instead of a 400 (thanks [@KamilDziemba](https://github.com/KamilDziemba)!)
- **Abandoned Request Traces** - Abandoned and cancelled requests keep correct upstream latency and stream timing in traces (thanks [@G-XD](https://github.com/G-XD)!)
- **Bedrock Reasoning Effort for Kimi and GLM** - Bedrock Converse sends reasoning effort to Kimi and GLM models, so OpenAI-format clients such as Codex can control reasoning (thanks [@sszj987-crypto](https://github.com/sszj987-crypto)!)
- **Flat Error Details** - Provider errors with a FastAPI-style `{"detail": "..."}` body report that message instead of a generic status error (thanks [@aloneangel45](https://github.com/aloneangel45)!)
- **Repeated Passthrough Request Headers** - Passthrough requests forward every value of a header the client repeats instead of only one (thanks [@Zzzisey](https://github.com/Zzzisey)!)
- **Nil-Context Go SDK Calls** - Go SDK calls with a nil context get their own request and trace identity and cancellation. See Breaking Changes (thanks [@aloneangel45](https://github.com/aloneangel45)!)
- **OAuth Client Credentials Status** - MCP OAuth `client_credentials` token endpoints that answer with any 2xx status are accepted (thanks [@aplatogg](https://github.com/aplatogg)!)
- **OpenRouter Model Discovery** - OpenRouter model listing works with the user catalog (`/models/user`) and unfiltered options (thanks [@sszj987-crypto](https://github.com/sszj987-crypto)!)
- **Anthropic Error Codes** - Optional upstream error codes survive shared HTTP error parsing on Anthropic-compatible routes (thanks [@lmvdz](https://github.com/lmvdz)!)
- **Anthropic Computer Toolset** - Requests with `computer_toolset_20260801` or `browser_toolset_20260801` no longer get the `fine-grained-tool-streaming` beta, which Anthropic rejects beside a toolset. Haiku 5.5 keeps the computer toolset on the Claude API, Vertex and Bedrock (thanks [@davidelct](https://github.com/davidelct)!)
- **Stream Terminal Marker per Attempt** - A retry or fallback stream that panics ends with an error chunk and an error post-hook, even after an earlier attempt failed on its first chunk (thanks [@ahmedabdou14](https://github.com/ahmedabdou14)!)
- **Thinking Blocks with Several Web Searches** - `/anthropic/v1/messages` keeps thinking blocks in place when a turn has two or more web searches, so replays no longer fail with "thinking blocks cannot be modified" (thanks [@sangram-neubird](https://github.com/sangram-neubird)!)
- **Gemini Thought Signature Replay** - Gemini chat requests replay a function call's signature from `extra_content.google.thought_signature` instead of overwriting it with the skip sentinel (thanks [@pcbeingused33](https://github.com/pcbeingused33)!)
- **Empty Required Array in Tool Schemas** - Tool schemas keep an explicit `required: []`, so strict zero-argument tools are no longer rejected by OpenAI-compatible strict validators (thanks [@krazyito65](https://github.com/krazyito65)!)
- **Stream Idle Timeout** - The provider stream idle timer runs only while a read is pending, not between upstream reads (thanks [@Constantine3](https://github.com/Constantine3)!)
- **Code Mode Tool File Paths** - `readToolFile` and `getToolDocs` accept common path spellings (`server.tool`, a leading `/` or `./`, a `Servers/` prefix, `.py`, a trailing `()`) (thanks [@Xytronix](https://github.com/Xytronix)!)
- **Cohere Cached Tokens in Streams** - Cohere chat completion streams report cached prompt tokens in usage (thanks [@pcbeingused33](https://github.com/pcbeingused33)!)
- **Gemini Seed** - Gemini chat completions forward `seed` to `generationConfig.seed` instead of dropping it, and Gemini Responses rejects a seed outside int32 instead of wrapping it (thanks [@pcbeingused33](https://github.com/pcbeingused33)!)

## 🗄️ Database Migrations

- **add_regional_processing_uplift_columns** - Adds `regional_processing_uplift_multiplier_us` and `_eu` to the model pricing table. Reversible: rollback drops the columns. Safe for rolling deploys.
- **add_mcp_oauth_return_url_columns** - Adds `return_url` to `mcp_oauth_flows` and `mcp_oauth_return_url_allowlist_json` to the client config. Reversible: rollback drops the columns. Safe for rolling deploys.
- **add_vertex_use_native_structured_output_column** - Adds `vertex_use_native_structured_output` to the key table. Reversible: rollback drops the column. Safe for rolling deploys.
- **add_deferred_tier_pricing_columns** - Adds the deferred-tier rate columns (`input_cost_per_token_deferred`, `output_cost_per_token_deferred`, `cache_read_input_token_cost_deferred` and the rest) to the model pricing table. Reversible: rollback drops the columns. Safe for rolling deploys.
- **add_on_client_disconnect_json_column** - Adds `on_client_disconnect_json` to the provider table. Reversible: rollback drops the column. Safe for rolling deploys.
- **add_mcp_last_user_credential_columns** - Adds `last_user_credential` to `config_mcp_clients`, `mcp_last_user_credential` to the client config, and `signed_in_at` / `stood_in_at` to `mcp_oauth_tokens`. Reversible: rollback drops the columns. Safe for rolling deploys.
- **Lock tables** - None of these migrations touches a lock table. They change small config tables only (`governance_model_pricing`, `mcp_oauth_flows`, `config_client`, `config_keys`, `config_providers`, `config_mcp_clients`, `mcp_oauth_tokens`), each with a bounded 5s lock wait, so no low-traffic window is needed.

## 🐙 Closed GitHub Issues

- [#6404](https://github.com/maximhq/bifrost/issues/6404) - Tool schema round-trip drops explicit empty required array
- [#9000](https://github.com/maximhq/bifrost/issues/9000) - A provider's zero `usage.cost` is returned as `{}`
- [#9198](https://github.com/maximhq/bifrost/issues/9198) - Bedrock invoke routes drop the cache_creation TTL breakdown from response usage, so 1h cache writes report as 0
- [#9655](https://github.com/maximhq/bifrost/issues/9655) - Support OpenRouter /models/user for guardrail-aware model discovery
- [#10165](https://github.com/maximhq/bifrost/issues/10165) - Provider stream idle timer runs between upstream reads
- [#10182](https://github.com/maximhq/bifrost/issues/10182) - Error messages in FastAPI-style {"detail": "..."} bodies are dropped ("provider API error (status 400)")
- [#10202](https://github.com/maximhq/bifrost/issues/10202) - Scope provider stream terminal notifications to the active attempt
- [#10293](https://github.com/maximhq/bifrost/issues/10293) - Nil-context Go SDK streams can reuse a realtime turn's request and trace IDs
- [#10414](https://github.com/maximhq/bifrost/issues/10414) - Bedrock Converse never sends reasoning effort to Kimi and GLM, so OpenAI-format clients (e.g. Codex) can't control reasoning
- [#10434](https://github.com/maximhq/bifrost/issues/10434) - Passthrough routes drop all but the last value of a repeated request header (e.g. two anthropic-beta lines)
- [#10451](https://github.com/maximhq/bifrost/issues/10451) - /anthropic/v1/messages request rebuild hoists and reverses thinking blocks when a turn has 2+ web_search calls, so replay 400s ("thinking blocks … cannot be modified")
- [#10620](https://github.com/maximhq/bifrost/issues/10620) - Cancelled requests can export incorrect upstream latency
