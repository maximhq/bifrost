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
