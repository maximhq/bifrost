- fix: bedrock - Invoke responses keep the cache-write TTL usage breakdown (5m / 1h) (thanks [@gauravch-code](https://github.com/gauravch-code)!)
- fix: a zero provider usage.cost returns as total_cost 0 instead of an empty cost object (thanks [@kunalgoesbyken](https://github.com/kunalgoesbyken)!)
- fix: anthropic - every custom tool `input_schema` is sent with a `"type":"object"` root; a typeless root (`{}`, a bare `properties`, `description` or `$ref` object) gets `"type":"object"` with its other keys kept instead of a 400 (thanks [@KamilDziemba](https://github.com/KamilDziemba)!)
- fix: abandoned request traces keep upstream latency and stream timing (thanks [@G-XD](https://github.com/G-XD)!)
- fix: core - isolate per-request identity and cancellation for nil-context Go SDK calls (thanks [@aloneangel45](https://github.com/aloneangel45)!)
  <Warning>
  Behaviour change for Go SDK users passing a `nil` `*schemas.BifrostContext`: nil-context requests no longer inherit values from `bifrost.ctx` or the `Init` parent context (`BifrostContextKeyVirtualKey`, `BifrostContextKeyAPIKeyName`, `BifrostContextKeyAPIKeyID`, `BifrostContextKeyAvailableProviders`, or custom plugin keys). Pass an explicit `*schemas.BifrostContext` when sharing key selection, governance, or custom values across calls.
  </Warning>
- fix: anthropic - optional upstream error codes survive shared HTTP error parsing (thanks [@lmvdz](https://github.com/lmvdz)!)
