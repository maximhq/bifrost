- feat: code mode tells the model which code mode servers it can reach, with a one-line hint in the system message or instructions and a server catalogue in the listToolFiles description built from each MCP client's description; a code mode server called as a direct tool now gets guidance instead of ending the request
- fix: Vertex passthrough on the meta and openai publisher Responses paths (Muse, GPT-6) now parses usage with the OpenAI parsers, so logs record tokens, cache reads/writes and cost
- fix: added a neutral reasoning.block_binding field so /v1/responses, /v1/chat/completions, the Go SDK and Bedrock Converse callers can set Anthropic's prefix_mismatch_behavior; the drop_block retry is skipped when the thinking type takes no binding (disabled, between_tools)
- fix: raw response capture on the Anthropic stream keeps the message_delta frame
- fix: /bedrock InvokeModel routes forward Claude Code auto-mode safeguards and return stop_details and safeguard_results; guardrail blocks report end_turn instead of refusal, and unary stop reasons translate max_output_tokens and content_filter like the stream does
- fix: Bedrock logs a one-time warning when a request is blocked because the endpoint resolves to a private IP and network_config.allow_private_network is off (thanks [@Zeming-Yuan](https://github.com/Zeming-Yuan)!)
- fix: the Bedrock Converse stream metadata event now includes metrics.latencyMs
- fix: bedrock - Invoke responses keep the cache-write TTL usage breakdown (5m / 1h) (thanks [@gauravch-code](https://github.com/gauravch-code)!)
- fix: a zero provider usage.cost returns as total_cost 0 instead of an empty cost object (thanks [@kunalgoesbyken](https://github.com/kunalgoesbyken)!)
- fix: anthropic - every custom tool `input_schema` is sent with a `"type":"object"` root; a typeless root (`{}`, a bare `properties`, `description` or `$ref` object) gets `"type":"object"` with its other keys kept instead of a 400 (thanks [@KamilDziemba](https://github.com/KamilDziemba)!)
- fix: abandoned request traces keep upstream latency and stream timing (thanks [@G-XD](https://github.com/G-XD)!)
- fix: core - isolate per-request identity and cancellation for nil-context Go SDK calls (thanks [@aloneangel45](https://github.com/aloneangel45)!)
  <Warning>
  Behaviour change for Go SDK users passing a `nil` `*schemas.BifrostContext`: nil-context requests no longer inherit values from `bifrost.ctx` or the `Init` parent context (`BifrostContextKeyVirtualKey`, `BifrostContextKeyAPIKeyName`, `BifrostContextKeyAPIKeyID`, `BifrostContextKeyAvailableProviders`, or custom plugin keys). Pass an explicit `*schemas.BifrostContext` when sharing key selection, governance, or custom values across calls.
  </Warning>
- fix: anthropic - optional upstream error codes survive shared HTTP error parsing (thanks [@lmvdz](https://github.com/lmvdz)!)
- fix: anthropic - Anthropic requests that carry `computer_toolset_20260801` or `browser_toolset_20260801` no longer get the `fine-grained-tool-streaming` beta that Bifrost derives from `eager_input_streaming`, on the Messages route and on Bedrock Converse. Anthropic rejects that beta beside a toolset with a 400 and accepts the flag without it.
- fix: anthropic - Haiku 5.5 keeps the computer toolset, and a dated computer tool or a Responses `computer_use_preview` tool reaches it as the toolset on the Claude API and Vertex and as `computer_20251124` on Bedrock. (thanks [@davidelct](https://github.com/davidelct)!)
- fix: a retry or fallback stream that panics now ends with an error chunk and an error post-hook, even after an earlier attempt failed on its first chunk (#10202) (thanks [@ahmedabdou14](https://github.com/ahmedabdou14)!)
