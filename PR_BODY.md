### Summary

Defensive change for Bedrock / Bedrock Mantle keyed runs: when a key carries a region and the datasheet stores a regional row (`<region>/<model>`), the request is now priced from that row before the bare row. Rows the sync already stores under the region-prefixed model name are now reachable instead of being bypassed. Non-GovCloud runs are covered too — any AWS region whose datasheet stores a regional row is picked up; the change is not GovCloud-specific. The existing lookup is unchanged whenever no regional row matches, including for non-GovCloud requests. The same resolution applies to every Bedrock/Bedrock Mantle keyed request, not just GovCloud ones.

Closes #9619 — see the issue for background and production evidence: https://github.com/maximhq/bifrost/issues/9619

### Why it's needed

Bedrock and Bedrock Mantle keys carry a `region` that is used to sign the AWS request but was not part of the pricing lookup. GovCloud datasheet rows (e.g. `us-gov-west-1`) were therefore stored but never used, so every logged cost and virtual-key budget was understated. A regional lookup makes the stored rows reachable and is the same direction as the change adopted for LiteLLM's Bedrock Mantle path.

### What this change does

- `resolvePricing` tries the regional row for every candidate (`serverSideFallbackModel`, `aliasModelName`, `aliasModelID`, `routingInfo.Model`) **before** the bare loop, so a regional row from a later candidate beats a bare row from an earlier one.
- `getBasePricing` preserves the region prefix when inferring the vendor namespace (`us-gov-west-1/anthropic.claude-sonnet-5` is reached as `us-gov-west-1/anthropic.<model>`).
- `invokeURL`/`makeStreamingRequest` stamp the resolved region onto the request context (`schemas.BifrostContextKeyBedrockRegion`) so the pricing path resolves the same region the request went to. An explicitly configured default region is stamped too (the request was made with an explicit region); only an unconfigured default region leaves the context unstamped so a non-default run cannot leak into a later default-region one.
- `Tracer.ProcessStreamingChunk` forwards the region stamp into the streaming accumulator's context, so a stream's final-chunk cost is priced with the same region scopes as the request's own cost breakdown instead of silently falling back to the bare row.
- Bedrock Mantle (`resolveRegion`) now honors the resolved-alias region like Bedrock, and stamps the region the same way.
- The regional pass probes an already-region-prefixed candidate only when its prefix equals the request's region; a candidate pinned to some other region is left to the bare fallback so it cannot hijack a regional run's price.
- New tests: regional row precedence (later candidate wins over earlier bare row), vendor-prefix inference with region preserved (anthropic, openai, google, xai, plus the bare-row fallback), region stamp forwarded through `ProcessStreamingChunk` into the streamed cost (regional vs. bare rows at distinct rates), other-region candidate skipped in the regional pass, `invokeURL`/`makeStreamingRequest` region stamp, stale-stamp clearing for the default region, already-prefixed `ModelName` probe in the regional pass, and provider-harness regression tests for the non-GovCloud region stamp (Bedrock `invokeURL` and Bedrock Mantle `resolveRegion`).

### Test plan

- `go test ./core/providers/bedrock/... ./core/providers/bedrockmantle/... ./framework/modelcatalog/datasheet/ -count=1` — bedrock and bedrockmantle pass; datasheet passes except a pre-existing, environment-dependent failure in `TestFeedHTTPClientDoesNotLeaveAnAPISavedNameToTheProxy` (the local resolver on this machine answers `.invalid` names, so the unresolved-name refusal does not trigger). That test does not touch this change's code paths and is unrelated to it.
- `go test ./framework/modelcatalog/datasheet/ -run 'TestResolvePricing' -count=1` — all regional-row tests pass.
- `go test ./framework/tracing/ -count=1` — full tracing suite passes, including the new `TestProcessStreamingChunk_PricesWithRequestRegion`.

### Provider-harness note

The regional pricing rows this change prices from (`<region>/<model>`) do not exist in the production datasheet feed (`https://getbifrost.ai/datasheet` — no region-prefixed models), so a live `make run-provider-harness-test` case cannot observe the regional-row behavior without serving a custom pricing sheet. The Go regressions cover the same chain instead: `invokeURL`/`makeStreamingRequest`/`resolveRegion` pin the request path stamping the region, `TestProcessStreamingChunk_PricesWithRequestRegion` pins the request context → accumulator → pricing → streamed-cost connection, and the datasheet tests pin the row selection. A hermetic fixture-based harness folder (à la folder 447) would be the way to pin it over HTTP; happy to add one if the maintainers want that here.

## Benchmark (base commit a2d3797 vs. this PR, `-benchmem -count=3`, Apple M6)

Base (bare lookup, no regional pass): ~632 ns/op, ~2960 B/op, 7 allocs/op.
This PR, regional hit: ~621 ns/op, 3024 B/op, 8 allocs/op.
This PR, regional miss (falls back to bare): ~1650 ns/op, ~4723 B/op, 16 allocs/op.

The hit path is effectively unchanged; the miss path adds a regional probe (~+1.0 us, +8 allocs) only when the regional row is absent.
