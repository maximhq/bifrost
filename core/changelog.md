- feat: per-provider on_client_disconnect policy (unary and stream: cancel, complete, complete_if_billed) lets the upstream call finish and record real usage after the client disconnects
- feat: OpenAI providers on us.api.openai.com or eu.api.openai.com report their processing region, and cost applies regional_processing_uplift_multiplier_us / _eu; the region rides RoutingInfo per attempt and never appears in a response
- feat: deferred service tier (BifrostServiceTierDeferred) priced at deferred input, output and cache-read rates for Vertex Interactions; Gemini Interactions forwards and returns the deferred tier on the Responses API
- feat: OpenAI background responses settle through job accounting, billed once per run including broken streams, with code interpreter and shell container sessions and the image generation tool priced at settlement (CountContainerSessions, RecordServerToolUsage)
  <Warning>
  With job accounting on, the create response of a `background: true` run no longer carries usage; the run is billed once from its final read.
  </Warning>
- feat: provider request IDs (request-id, x-request-id, apim-request-id and similar) are captured per attempt for logs
- feat: BifrostContextKeySafeguardsSent marks attempts whose upstream body carried safeguards, cleared between fallback attempts
- feat: Azure CountTokens for Claude (anthropic count_tokens) and OpenAI (responses/input_tokens) deployments
  <Warning>
  `openai.HandleOpenAICountTokensRequest` now takes an auth header map instead of a `schemas.Key`. Pass `openai.BearerAuthHeader(key)`.
  </Warning>
- feat: Vertex keys accept use_native_structured_output to send Claude response_format and text.format as native output_config.format instead of a synthetic tool
- feat: Responses API accepts the flat input_audio shape, the video_read tool with input_video_reference, and persistent reasoning with the clock tool, gated by datasheet flags (supports_video_read, supports_persistent_reasoning) and dropped with an extra_fields entry elsewhere; non-streaming OpenAI Responses now copy dropped tools and params into extra_fields
- feat: Vertex routes Meta Muse models through the meta publisher Responses API and strips a meta/ prefix from the outgoing model
- feat: openai_config.disable_store is honored by Bedrock, Bedrock Mantle and Vertex on OpenAI-compatible chat and Responses paths
- feat: Bedrock Converse sends reasoning effort to Amazon Ergo models
- feat: Gemini Decisions accepts processing options (pages, spreadsheets, audio and video clipping, video sampling, content layers, audio channels, sample rate, citations) and returns 400 with the block reason for a blocked prompt
- feat: chat choices carry stop_sequence and stop_details, unary and streamed; Anthropic chat stream egress returns stop_reason stop_sequence with the matched string
  <Note>
  The Bifrost-only `stop` key (`StopString`) on non-streaming chat choices is deprecated. It mirrors `stop_sequence` and will be removed in the next release.
  </Note>
- feat: MCP OAuth sign-ins accept a return_url and per-user OAuth discovery can fall back to the last signed-in user's credential
  <Warning>
  `schemas.OAuth2Provider.InitiateUserOAuthFlow` gains a last `returnURL string` parameter and the interface adds `GetLastUserAccessToken`; `schemas.MCPCredentialStore` adds `TryAdminConnectionHeaders`. Out-of-tree implementations and mocks must be updated. `schemas.ParseMCPServerTypeOnSlug` is removed; use `schemas.MCPServerTypeOnSlug(v).Validate()` or JSON unmarshal.
  </Warning>
- fix: per-message effort is forwarded natively on Anthropic, Vertex, Azure/Foundry and Bedrock InvokeModel for Fable 5.1/5.2, Mythos 5.1/5.2, Opus 5/5.5, Sonnet 5.5 and Haiku 5.5, and dropped elsewhere instead of failing the request
- fix: Bedrock count tokens on InvokeModel counts under the base model ID and strips output_config.effort and eager_input_streaming, returning real AWS counts
- fix: Databricks routes Claude to the Anthropic Messages API, Gemini to its native API and GPT to the Responses API
- fix: Bedrock Converse gets "Function tool" for an empty tool description instead of ""
- fix: Vertex model listing retries a 403 once with X-Goog-User-Project set to the key's project ID
- fix: Gemini thought signatures travel in reasoning items instead of the call ID, streamed tool calls no longer collide on a fallback ID, and function results stay paired with their calls
  <Warning>
  Gemini call IDs no longer carry `_ts_<signature>`. The signature arrives in a reasoning item before the call (`bfts_<call_id>:` in `encrypted_content`) or a `redacted_thinking` block on Anthropic-format output, and must be replayed with the history. Old `_ts_` IDs still replay.
  </Warning>
- fix: a trailing signature-only reasoning item after text is dropped at the end of Anthropic-format streams
- fix: the Bedrock Converse stream encoder no longer emits a duplicate contentBlockStop for a signature-only reasoning item
- fix: chat and text streams with n>1 accumulate each choice separately
- fix: gemini - malformed output fails with a retryable 502 (thanks [@StevenACoffman](https://github.com/StevenACoffman)!)
  <Warning>
  Gemini answers that finish with `MALFORMED_RESPONSE` or `MALFORMED_FUNCTION_CALL` and no content return a 502 (`malformed_response` / `malformed_function_call`) instead of a successful empty completion.
  </Warning>
- fix: bedrock - Invoke responses keep the cache-write TTL usage breakdown (5m / 1h) (thanks [@gauravch-code](https://github.com/gauravch-code)!)
- fix: a zero provider usage.cost returns as total_cost 0 instead of an empty cost object (thanks [@kunalgoesbyken](https://github.com/kunalgoesbyken)!)
- fix: anthropic - every custom tool `input_schema` is sent with a `"type":"object"` root; a typeless root (`{}`, a bare `properties`, `description` or `$ref` object) gets `"type":"object"` with its other keys kept instead of a 400 (thanks [@KamilDziemba](https://github.com/KamilDziemba)!)
- fix: abandoned request traces keep upstream latency and stream timing (thanks [@G-XD](https://github.com/G-XD)!)
- fix: bedrock - Converse sends reasoning effort to Kimi and GLM models (thanks [@sszj987-crypto](https://github.com/sszj987-crypto)!)
- fix: rootErrorMessage extracts flat FastAPI-style detail error messages (thanks [@aloneangel45](https://github.com/aloneangel45)!)
- fix: passthrough requests forward every value of a repeated request header (thanks [@Zzzisey](https://github.com/Zzzisey)!)
- fix: core - isolate per-request identity and cancellation for nil-context Go SDK calls (thanks [@aloneangel45](https://github.com/aloneangel45)!)
  <Warning>
  Behaviour change for Go SDK users passing a `nil` `*schemas.BifrostContext`: nil-context requests no longer inherit values from `bifrost.ctx` or the `Init` parent context (`BifrostContextKeyVirtualKey`, `BifrostContextKeyAPIKeyName`, `BifrostContextKeyAPIKeyID`, `BifrostContextKeyAvailableProviders`, or custom plugin keys). Pass an explicit `*schemas.BifrostContext` when sharing key selection, governance, or custom values across calls.
  </Warning>
- fix: mcp agent - OAuth client_credentials token endpoints that answer with any 2xx status are accepted (thanks [@aplatogg](https://github.com/aplatogg)!)
- fix: openrouter - model discovery works with the user catalog and unfiltered options (thanks [@sszj987-crypto](https://github.com/sszj987-crypto)!)
- fix: anthropic - optional upstream error codes survive shared HTTP error parsing (thanks [@lmvdz](https://github.com/lmvdz)!)
- fix: anthropic - requests that carry `computer_toolset_20260801` or `browser_toolset_20260801` no longer get the `fine-grained-tool-streaming` beta derived from `eager_input_streaming`, on the Messages route and on Bedrock Converse; Haiku 5.5 keeps the computer toolset, and a dated computer tool or a Responses `computer_use_preview` tool reaches it as the toolset on the Claude API and Vertex and as `computer_20251124` on Bedrock (thanks [@davidelct](https://github.com/davidelct)!)
- fix: a retry or fallback stream that panics now ends with an error chunk and an error post-hook, even after an earlier attempt failed on its first chunk (thanks [@ahmedabdou14](https://github.com/ahmedabdou14)!)
- fix: anthropic - thinking blocks stay in place when a turn has several web searches (thanks [@sangram-neubird](https://github.com/sangram-neubird)!)
- fix: Gemini chat requests replay the thought signature of a function call from `extra_content.google.thought_signature` instead of writing skip_thought_signature_validator over it, accepting base64 strings with either alphabet and padding form; the fail-soft retry strips the signature when Gemini refuses it (thanks [@pcbeingused33](https://github.com/pcbeingused33)!)
- fix: tool schemas keep an explicit `required: []` instead of dropping it on re-encode or deep copy, so strict zero-argument function tools are no longer rejected by OpenAI-compatible strict validators (OpenAI, Bedrock Mantle); Gemini's schema conversion still omits an empty list (thanks [@krazyito65](https://github.com/krazyito65)!)
- fix: the provider stream idle timeout runs only while a read is pending (thanks [@Constantine3](https://github.com/Constantine3)!)
- fix: code mode - `readToolFile` and `getToolDocs` accept the callable form `server.tool`, a leading `/` or `./`, a `Servers/` prefix in any case, a `.py` extension and a trailing `()`; dotted MCP client names are never split, an unknown server returns the server names instead of every tool file, and `getToolDocs` returns not-found for a tool path into another server (thanks [@Xytronix](https://github.com/Xytronix)!)
- fix: cohere - chat completion streams report cached prompt tokens in usage.prompt_tokens_details.cached_read_tokens (thanks [@pcbeingused33](https://github.com/pcbeingused33)!)
- fix: Gemini chat completions forward seed to generationConfig.seed instead of dropping it, and Gemini Responses rejects an extra_params seed outside int32 instead of wrapping it (thanks [@pcbeingused33](https://github.com/pcbeingused33)!)
