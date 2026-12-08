## ✨ Features

- **Gateway Safeguard Review** - The Anthropic Messages `safeguards` field (`dangerous_tool_use`) now works on every provider. On a provider or model without native support, Bifrost removes the field from the upstream call. It then reviews each returned tool call with a two-stage classifier: a severity score, followed by a reasoning pass for scores of 50 or more. It returns `safeguard_results` in the native shape for unary, streaming and async requests. Set the classifier models globally in Client Settings, per provider, or per request with the `x-bf-safeguard-stage1-classifier`, `x-bf-safeguard-stage2-classifier` and `x-bf-safeguard-classifier` headers. Classifier calls show up in logs nested under the request they reviewed. The new `safeguard_classifier_only` log filter isolates them. The semantic cache and routing rules skip them.
- **Per-Route Relay Access** - Relay routes now have stable IDs that survive edits, reorders and config.json reloads. Virtual keys can be granted specific routes of a relay through the new `relay_configs` field, for example `/search` but not `/extract`. `["*"]` grants every route.
  <Note>
  `relay_grants` is still accepted over HTTP and in `config.json`, and it means every route. Go SDK callers of `Access.IsRelayAllowed`, `Access.DeniedPermitsForRelay`, `Permit.RelayPermits`, `ConfigStore.ReplaceVirtualKeyRelayGrants` and `grant.WithRelayPermits` must move to the new route-aware signatures. Custom `ConfigStore` implementations must add `GetRelayRouteIDs` and `RegisterRelayGrantTable`.
  </Note>
- **Multi-Region Object Storage Peers** - Several nodes can share one logs database while each writes payloads to its own bucket. Give each object store an `id`. List the other nodes' buckets under `object_storage_peers`. Each log row records `object_store_id`, and a node reads or deletes the payload from the store that holds it.
- **Object Storage Routes** - New `object_storage_routes` in the `logs_store` config. A route copies the logs that match its criteria, such as guardrail outcomes or status codes, to its own bucket. Copies are asynchronous and never slow down log writes. Request types excluded from offload are copied too. Each route reports how many copies it wrote and dropped.
- **Configurable Object Storage Tags** - The object tags on stored log objects are now configurable per log table (`logs`, `mcp_logs`, `agent_logs`, `relay_logs`) in Logging settings. Each tag reads a field from the log row or carries a static value, which can be a literal or an `env.VAR` reference.
- **Errors-Only Raw Request/Response Capture** - New per-provider `raw_request_response_mode`. The default, `all`, keeps today's behavior. `errors_only` applies `send_back_raw_request`, `send_back_raw_response` and `store_raw_request_response` only to provider attempts that failed. This keeps raw payloads for debugging without the storage cost on every successful request.
- **Fireworks Rune Decisions** - Decision requests for Fireworks' Rune model go to the native `POST /v1/systemone` endpoint.
- **Bedrock Inference Profiles in List Models** - Bedrock list models now also calls `ListInferenceProfiles`. Cross-region profile IDs (`us.`, `eu.`, `apac.`, `global.`) appear in `/v1/models` next to the bare model IDs.
- **Anthropic Model Descriptions** - `/anthropic/v1/models` returns a `description` for each model and a cleaner `display_name`, both taken from the model catalog, so Claude Code's `/model` picker shows them. Rows that share an ID after the provider prefix is removed are merged.
- **Vertex Gemini Streamed Tool Arguments** - On Vertex, Gemini 3 and newer models now stream function call arguments piece by piece instead of in one chunk at the end. Set `eager_input_streaming: false` on every function tool to opt out.
- **OTel Custom Labels** - OpenTelemetry profiles accept `custom_labels`, so pushed metrics can carry user-defined dimensions such as an application ID or environment. Requires `metrics_enabled`.

## 🐞 Fixed

- **Codex Subagents on Gemini and Claude** - Codex multi-agent subagents no longer spawn with no task when the parent runs on Gemini or Claude. `encrypted_function_args` is sent only to OpenAI. Other Responses-compatible providers no longer receive it in replayed history.
- **Gemini Tool-Call Stop Reason** - A Gemini or Vertex turn that ends on a function call now reports `tool_calls` instead of `stop`. `/anthropic` answers `tool_use` instead of `end_turn` for these turns.
- **Gemini CLI on /genai** - Native Gemini clients now get the bare function call ID. The thought signature goes only in `thoughtSignature`. This stops Gemini CLI from crashing with `ENAMETOOLONG`.
- **Gemini Video Clip Offsets** - `/genai` requests with a YouTube `fileData` part and `videoMetadata` clip offsets no longer fail. Duration strings such as `"60s"` decode correctly. Vertex no longer tries to download YouTube URLs. The clip range and frame rate survive conversion through a new provider-neutral `video_metadata` field.
- **Databricks Gemini Thought Signatures** - Thought signatures that Gemini 3 endpoints on Databricks return on function calls are now kept and sent back. The next turn no longer fails with a 400 "missing a thought_signature" error.
- **vLLM Replayed Reasoning** - Replayed assistant reasoning is sent to vLLM and vLLM-based custom providers under the accepted `reasoning` key instead of `reasoning_content`, which vLLM rejects.
- **Provider-Failed Streams Billed** - A stream that the provider itself fails is no longer billed for the usage it reported earlier in the stream. Partial usage is billed only when Bifrost ended the stream.
- **Azure Voice Live Avatar Billing** - Realtime avatar time is now metered and priced per second, with a separate rate for custom avatars (`output_cost_per_avatar_second`, `output_cost_per_custom_avatar_second`). Avatar time used to bill at $0.
- **Long Relay Job IDs** - Relay job IDs longer than 160 bytes are no longer refused. Such jobs used to be charged as ordinary calls and never followed. The Postgres columns that store job IDs are now `text`.
- **Stuck Relay Jobs** - A job whose settle context ended mid-way now releases its claim right away instead of staying in `processing` until the claim TTL expired.
- **Multi-Team and Multi-Customer Routing Rules** - Team-scoped and customer-scoped routing rules and model routers now match every team and every customer a request belongs to, not only the primary one.
- **Azure Blob Metadata Names** - Object tag keys with hyphens, dots or a leading digit are converted to valid Azure metadata names, so log uploads to Azure Blob Storage no longer fail.

## 🗄️ Database Migrations

<Warning>
This release changes the log tables. `logs_add_object_store_id_column` adds `object_store_id` to `logs`, `mcp_tool_logs`, `agent_logs` and `relay_logs`. `logs_add_safeguards_column` adds `safeguards` to `logs`. `relay_logs_widen_job_id` widens `relay_logs.job_id`. Bifrost handles concurrent access on the application side, but on large log tables these changes still take locks and add load. Deploy during a low-traffic window.
</Warning>

- **add_object_storage_tags_json_column** - Adds `object_storage_tags_json` to `config_client`. Reversible: rollback drops the column.
- **add_relay_routes_table** - Creates `config_relay_routes` and copies each relay's routes into it with stable IDs. Reversible: rollback folds the routes back into each relay's config and drops the table.
- **add_relay_grant_routes_column** - Adds `routes` to `governance_virtual_key_relay_grants`. Reversible: rollback drops the column.
- **widen_batch_jobs_id_and_batch_id** - Postgres only. Changes `batch_jobs.id` and `batch_jobs.batch_id` to `text`. Non-reversible: narrowing the columns would cut stored job IDs.
- **add_avatar_pricing_columns** - Adds the avatar pricing columns to `governance_model_pricing`. Non-reversible: dropping the columns would delete every avatar rate an operator has set, and avatar time would bill at $0. The columns are additive, so older binaries ignore them.
- **add_raw_request_response_mode_column** - Adds `raw_request_response_mode` to the providers table. Reversible: rollback drops the column.
- **add_safeguards_classifier_columns** - Adds `safeguards_classifier` to `config_client` and the providers table. Reversible: rollback drops both columns.
- **logs_add_object_store_id_column** - Adds `object_store_id` to the log tables. Reversible: rollback drops the column. It refuses while any row still has a value recorded.
- **relay_logs_widen_job_id** - Changes `relay_logs.job_id` to `text`. Non-reversible: narrowing the column would cut recorded job IDs.
- **logs_add_safeguards_column** - Adds `safeguards` to `logs`. Reversible: rollback drops the column. It refuses while any row still has a value recorded.
