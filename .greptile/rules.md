# Bifrost Review Rules

## Review Priorities

Focus on correctness, regressions, concurrency bugs, streaming behavior, data races, API compatibility, and missing tests. Avoid comments that are only style preferences unless the style issue creates a real maintenance or behavior risk.

When reviewing a PR, first identify which Bifrost area is touched:

- `core/`: provider lifecycle, inference routing, MCP, schemas, provider implementations, pooling.
- `framework/`: persistence, streaming accumulators, vector stores, tracing, encryption.
- `transports/`: HTTP server, handlers, SDK integrations, config schema.
- `plugins/`: governance, logging, telemetry, semantic cache, compatibility plugins.
- `ui/`: React workspace interface and shared components.
- `tests/e2e/`: Playwright end-to-end tests.
- `docs/`: Mintlify documentation.

## Repository Rules

- Cross-module imports work locally through `go.work`, but releaseable module changes still need explicit `require` entries in the relevant module.
- Apply standard Go review practices where they affect correctness or maintainability: clear ownership, small interfaces, explicit error handling and wrapping, context propagation and cancellation, bounded goroutines/channels, race-safe shared state, deterministic tests, and table-driven coverage for behavior changes.
- Apply Go security practices: do not log secrets or sensitive request/response bodies by default, use constant-time comparison for secrets/tokens, prefer standard-library or well-reviewed crypto over custom crypto, validate all untrusted input, enforce timeouts and size limits, and avoid unsafe reflection or `unsafe` unless clearly justified.
- Apply general security review for auth, authorization, and data handling: fail closed on ambiguous permissions, enforce least privilege, redact sensitive values in logs/errors, prevent SSRF/path traversal/header injection, avoid SQL injection via parameterized queries, use safe file permissions, and check new dependencies for supply-chain and vulnerability risk.
- For provider-level tests, prefer `make test-core` over bare `go test` because the Make target runs the shared provider scenario suite.
- Provider converters must remain pure transformation functions with no HTTP calls, logging, or side effects.
- OpenAI provider converter changes affect OpenAI-compatible providers that delegate to OpenAI helpers, including Groq, Cerebras, Ollama, Perplexity, OpenRouter, Parasail, Nebius, xAI, and SGL.
- Streaming provider paths must use the provider streaming client, not the unary client.
- Provider HTTP code uses `fasthttp` acquire/release patterns. Verify requests, responses, scanner buffers, and streaming responses are released on every success and error path.
- Provider interface changes are high-blast-radius: check all providers, request type constants, allowed-request gates, handlers, integrations, config schema, UI constants, docs, and tests.
- Pooled objects must have every field reset before returning to a pool.
- Channel lifecycle changes must preserve the ProviderQueue atomic closing flag plus `sync.Once` close/signal pattern.
- Hot provider/plugin config reloads should build new slices/maps and atomically swap pointers. Do not mutate shared slices in place.
- Plugin pre-hooks run in registration order; post-hooks run in reverse order.
- Plugin errors are logged as warnings, not returned to callers. Pre-hooks can short-circuit; post-hooks can recover from errors or invalidate responses. Fallbacks re-run the full plugin pipeline.
- `AllowedRequests == nil` means all operations are allowed. Non-nil values only allow explicitly true fields.
- Do not set Bifrost reserved context keys from handlers or plugins.
- `transports/config.schema.json` is the source of truth for config fields.
- Every field config.json can set on an entry boot compares by hash goes into that kind's `Generate...Hash` in `framework/configstore/clientconfig.go`, with a case in its hash test, or an edit to it in config.json is never synced. Flag a new config field the hash skips, and in a merge, a hash function that lost a block either side has.
- Config duration fields serialized as JSON must use milliseconds even when represented as `time.Duration` in Go. Mutable config maps such as `ExtraHeaders` must be defensively copied.
- Whenever a migration is added or changed, verify it avoids deadlocks and long blocking locks on large tables. Index creation in migrations must be concurrent where the database supports it.
- If a migration cannot be rolled back, explicitly flag it as non-rollbackable.
- HTTP handlers are dependency-injected structs with `RegisterRoutes`, and route middleware should be composed through `lib.ChainMiddlewares`.
- SDK integration layers must stay drop-in compatible with OpenAI, Anthropic, Bedrock, Google GenAI, LangChain, LiteLLM, and PydanticAI request/response shapes where relevant.
- MCP tool availability is filtered globally, by client, by tool, and per request; all levels must continue to agree before a tool is exposed.
- Alert when frontend code uses browser crypto APIs such as `crypto`, `crypto.subtle`, or `globalThis.crypto` because they can fail in non-HTTPS contexts, except localhost and other secure contexts.
- UI changes must preserve `data-testid` attributes used by E2E tests.
- E2E API payloads must be constructed directly as object literals. Do not serialize through maps, Records, `Object.fromEntries`, or JSON round trips.

## Live Store

Every piece of data a process keeps (configuration, runtime state, caches) lives in `framework/livestore`. AGENTS.md ("Data lives in the live store", "Writes reach memory the same way for every entity") and `.claude/skills/live-store/SKILL.md` hold the full rules. Review only code a PR adds or changes against them:

- Flag new maps, `sync.Map`s or record slices a component keeps as a cache, index or state. They belong in a live-store collection (every row of a config-database kind), cache (only what was asked for) or table (what the process writes itself), or in `tests/rawmaps/allowlist.txt` with a reason.
- In-flight working state (one request, stream or run, keyed by its ID and removed when it ends: stream accumulators, pending log entries, traces being built, running jobs) may stay in a map with an `inflight` allowlist entry. Flag one whose entry is not removed on every ending path, errors and cancellation included, and state labelled in-flight that a later request reuses.
- `Store.Collections` holds config-store collections only; derived tables several packages read go in `Store.Views`, rebuilt by a subscriber once per publish. Records hold only what their loader fills, and provider settings and keys stay separate values. Discovered MCP data travels as `schemas.MCPDiscovery`: flag a field on `schemas.MCPClientConfig` or a live-store record for an MCP client's tools, instructions, resources, resource templates or prompts, and code that copies a discovery onto a config to carry it.
- A collection loader fails every read that reaches a row this version cannot read (a secret that does not decrypt, a value that does not decode) with `configstore.ErrConfigUnreadable` naming the row, so the boot load fails and a refresh keeps the record. Flag a loader that leaves such a row out or skips it. Settings singletons follow their own rule.
- Settings (client with the MCP settings, framework, global proxy, auth, complexity analyzer) are live-store records read through their `lib.Config` accessor (`ClientSettings`, `FrameworkSettings`, `GlobalProxyConfig`, `AuthSettings`, `ComplexitySettings`), or, in a plugin, framework package or handler given the live store, with `live.Singletons.ClientSettings.Get()`; both read without a lock. Flag a new plain settings field on `lib.Config`, a settings value read on the request path any other way (a collection `Get`, a config store read), code that changes a value an accessor returned, and a plugin config or framework package that holds a pointer into settings, or reads settings from the config store, or takes a reader function, instead of reading the live store's singleton. `Get` returns nil when nothing is stored, and everything that reads a singleton checks for nil: a plugin, handler or other component once, when it is built, returning an error (`livestore.ErrNoClientSettings` for the client settings), so its reads need no check; one built before the store loads, or that runs without the setting, on each read. Flag a component that does neither, and do not ask for a check on each read of one that refuses nil when it is built.
- A settings write saves the rows, then its manager reload (`ReloadClientConfigFromConfigStore`, `UpdateSyncConfig`, `ReloadProxyConfig`, `ReloadAuthConfig`, `ReloadComplexityAnalyzerConfig`) re-reads the record through `lib.RefreshLiveStore` and applies the runtime (header matcher, HTTP client factories, auth middleware, routing plugin, tool manager, refreshers) from the record; a failed re-read keeps the previous record and the route answers `handlers.SendReloadFailure`. Flag a setting applied to the runtime from the request or before its row commits, a manager reload that takes the new value as a parameter, a failed re-read answered any other way, and a `lib.Config` built without a live store outside `LoadConfig` (tests use `libtest.Config` or `libtest.WithSettings`). No setting is an exception. Flag a database step of the save (the restart-required flag, the session flush after an auth change) skipped because the reload failed. The model catalog download a framework settings save starts is not a step of the save: its failure is logged and the next sync retries it.
- A listing served from memory (`from_memory=true`) shows the database's rows with live usage, each row once, or answers 500 when there is no config store or a row read fails. Flag a partial memory fallback: a listing built from live-store records, which lack columns the rows carry.
- Request-path reads go through typed handles and never modify a value read from the store.
- A record type that names another kind's record links to it where the kind registers: `ChildOf`/`ChildIDsOf` for owned children a parent's refresh re-reads, `References`/`ReferencesByIndex` for records only a parent's removal must follow (the records naming a provider, an MCP client or a folder). Flag a new field naming another kind's record with no link, a new held table or reference column missing from `heldTables` or `unkeyedReferences` in `TestEveryReferenceIsALink` (`framework/livestore/registry/linkcontract_test.go`), an `unlinkedReferences` entry whose reason the code does not bear out, a write that reads which records name a part of a record it drops (the keys granted a relay route) to reload them, where the part should be a child kind the records link to (`KindRelayRoute`), and engine code in framework/livestore (outside `registry.go` and the registry package) that names a specific kind.
- Delete: the route deletes, records the audit event, then makes one manager call with the deleted ID, which removes the record with one `Remove` ref and no read; the live store follows its links in that refresh, dropping what it owns and re-reading the records naming it with `lib.RefreshRetry()`; bound caches are evicted on every exit (deferred); a failed re-read answers `handlers.SendReloadFailure` and the delete stays; a row already gone answers 404 with no manager call and no event. Flag a read of the deleted row before its `Remove` ref, a delete or handler that lists what a delete affects (holder lists, a pre-read of the records naming it, a separate `reloadGrantingVirtualKeys` call), a 200 after a failed re-read, an audit event recorded after the manager call, and a 404 that changes memory. Deleting a prompt version updates its prompt, so it follows the update rule.
- Create or update: the written rows are re-read through `lib.RefreshLiveStore` (`lib.RefreshRetry()`, on the node that took the write and on a peer); on failure memory keeps the previous record, the error is a `lib.SavedNotAppliedError`, and the handler answers `handlers.SendReloadFailure` with no error text (its code `saved_not_applied` is what the UI keys on; flag UI code that matches the sentence instead of the code, a `loaded: false` response the UI shows as a success or with a success toast beside its warning, and a `loaded` read other than `loaded === false`, since an answer without `loaded` reads as applied). Flag a re-read without retries, a new saved-but-not-loaded marker, and a hand-written saved-but-not-loaded 500. Also flag a committed write rolled back because only its re-read failed, an unretried row read before a reload's refresh or read back by a handler after its write (both go through `lib.ReadDBRowWithRetries`), a step after the commit that makes memory follow the write (a reload, a re-read) whose failure answers anything but `handlers.SendReloadFailure` (a read-back that finds the row gone or unreadable answers the route's own 404 or 409 through `sendReadBackFailure`; the skill and plugin saves keep their own answer for a read-back that still fails), a further write after the commit (a client update's virtual key MCP configs) whose failure answers `handlers.SendReloadFailure` instead of its own 500 naming what failed, and a once-shown value (rotated key, webhook secret) withheld because memory could not follow (it answers 2xx with `loaded: false`, and a bulk rotation answers `loaded` as a map from each rotated key's ID to whether memory followed it).
- An owner's update refreshes the owner alone; its owned children (budgets, rate limits, scoped model configs, discovery bindings) are re-read with it. Flag an update that gathers the children it deleted to remove them by ID.
- A partial update merges onto a database read, never onto the live record; a settings save never rewrites child rows. A merge a store method does itself reads the row inside its own transaction; a handler that merges reads the row first. Flag a merge onto a live record (an omitted field, a restored masked or redacted value, a carried stored field such as a config hash, or a rollback's previous state taken from memory) and a missing row merged onto memory instead of the defaults; comparing with the live record to gate a request or decide what the running client, plugin or matcher must change is fine, and that decision is made against what runs, never the stored row (a row another process wrote may be ahead of it). Also flag a memory change or an announcement to other processes (a sync delegate, a broadcast) made before the database write commits. A new partial update adds a row to `TestEveryPartialUpdateMergesOntoTheDatabase`.
- Limit owners behave alike (AGENTS.md "Limit owners behave alike"): a write that switches calendar alignment on has the open windows of the owner's limits moved before the refresh (`adoptCalendarBeforeRefresh`, a virtual key's tiers included), and the governance store adopts the rest for any holder `registry.SameBudgetHolder` / `SameRateLimitHolder` calls unchanged, a build's own holders included; a switch writes the flag on every tier the owner holds, both directions, as one column in the write's transaction, never through the budget reconcile. `Reload*` return the row as stored, and a write's response that shows a limit overlays it with the governance store's `OverlayLiveUsage` (the store's usage, last resets, reset epochs) after the reload and its usage reset and calendar adoption. Flag a response overlaid before a usage reset the same write makes, a new owner or tier the switch does not reach, a flag written through a path that can reset usage, a response that shows a limit's usage computed another way or not at all, and a new owner or write route with no row (or stated skip) in `limitownercontract_test.go`.
- Only an explicit delete removes a record without reading it; a reload or reconcile that lists rows itself re-reads (plain ref) a held record its list does not name. `RefreshKind` lists and publishes under every record lock, so its removals stand.
- Every re-read and pre-read uses the one `lib.RefreshRetry()`, on every node: a failed read is retried, and a missing row memory holds no record for is read again, then removed. Flag a per-path variant of it; only the client and framework settings keep a missing row (`livestore.KeepMissing`, added to the preset). A collection's load on a miss (`Collection.Load`) is not a re-read of a write: it passes `KeepMissing` alone, with no retries, so do not ask it for the preset.
- Caller-keyed caches (anything held for a user or a virtual key, or for a token issued to one) are cleared on every path that removes the owner or changes its own record (an update, a rotation, a delete), whatever their TTL, with the eviction deferred so it runs on every exit. An entry that only names the credential an issued token or ticket stands for (a realtime client secret, a WebSocket ticket) is not one: the credential is checked on every use, so the entry stays until it expires and a removed credential is still refused by name. An owner a link re-reads (a key whose team or provider was deleted) keeps them: they hold what was read or verified for the caller, and each request checks access against its record. Flag a caller-keyed cache an owner's removal or change to its own record does not evict, an eviction after a step that can fail (a read, a refresh, a plugin lookup) instead of deferred, a store holding something for a caller not labeled `registry.CallerLabel` (`livestore.WithLabels` on a table, `livestore.WithCacheLabels` on a cache), and a new caller-keyed store without a `// caller-keyed: <store>` comment and a row in a `callerkeyedcaches_test.go`.
- A write path that re-reads needs a test where the re-read fails; a delete needs a test that it removes without reading.
- Handlers do the database work and managers make memory follow: flag a handler calling `LiveStore.Refresh` or `RefreshKind`, a manager method writing the config store (directly or through a `lib.Config` method), a new handler interface not named `<Domain>Manager`, and a core runtime field not named `runtime`. Exceptions are listed in `tests/managersplit/allowlist.txt` with a reason.
- Handler constructors: every `New...Handler` in `transports/bifrost-http/handlers` returns `(handler, error)` and refuses a missing required dependency (its manager, `governanceManager`, store, config or client, or a field of one its routes need in every mode, such as `config.LiveStore`, the OAuth provider or the per-user discovery store; settings read through the `lib.Config` accessors always answer, and a handler that reads the client settings singleton refuses a live store without them, with `livestore.ErrNoClientSettings`) with `handlers.MissingDependency` (it wraps `handlers.ErrMissingDependency` and names the handler and the parameter); the server builds each handler with `server.CreateHandler`, which logs any error and lets boot go on without that handler's routes, and wires and registers it in the same `if h, ok := CreateHandler(...); ok { ... }` block. A constructor takes no parameter it only stores. Handler methods and their helpers hold no nil check on a required dependency. A dependency absent in some modes (the config store, the logs store, the temp-token service, an optional resolver) stays optional: the constructor accepts nil, its godoc says so, and the method keeps its nil check. Flag a constructor without an error result, a required dependency accepted as nil, a parameter only stored in a field no method reads, a server site that does not go through `server.CreateHandler` or registers the handler apart from its creation (except a handler other code reaches before its routes exist, such as the WebSocket hub or the relays and Agent Gateway handlers built with their managers, whose later registration a comment explains), and a nil check on a required dependency in a handler method or its helper (directly or through a local alias). `TestRepositoryHandlerConstructorsReturnAnError`, `TestRepositoryHandlerMethodsHoldNoNilCheckOnARequiredDependency` and `TestRepositoryHandlerConstructorsStoreNoUnreadDependency` (`tests/managersplit`) catch a constructor without an error result, a method's direct nil check on a field its constructor refuses inline, and a stored parameter no method reads.

## MCP Harness

Every MCP change a client can observe ships with cases in the MCP harness, `tests/e2e/api/runners/build-mcp-harness.mjs`. AGENTS.md ("Every MCP change ships with MCP harness cases") and `.claude/skills/mcp-harness/SKILL.md` hold the full rules and, in section 3, the cases each kind of change needs. Review only behaviour a PR adds or changes against them:

- MCP behaviour covers MCP clients and their upstream auth, connection types, `/mcp` and `/mcp/<slug>`, `/v1/mcp/tool/execute`, MCP tools in inference and code mode, tool filtering, virtual keys' MCP grants and Virtual MCPs, per-user discovery and sessions, MCP logs and pricing, the MCP library, Bifrost's OAuth server and the Bifrost MCP on `/v1/mcp`. Its cases go in the MCP harness, never in `provider-harness.json`.
- A new or changed upstream auth type is covered on every connection type that can carry it, from the API and from `config.json`, through expiry and refresh, per caller and shared, in each inbound auth mode, with the credential reaching the upstream on every call path and no answer or log echoing it.
- A connection type or transport change covers every auth type that applies, failure at create and mid-call, recovery and tool sync.
- An inbound auth change covers each auth mode with enforce on and off, every caller credential alone and in pairs, every surface, and the exact refusal (`WWW-Authenticate` only where the mode advertises OAuth).
- A filtering, MCP grant or Virtual MCP change covers each level alone and combined, with every surface that lists or calls tools answering the same.
- Flag cases that cover one connection type, auth mode or surface when the change reaches more and the PR does not say why the others are out of reach.
- A new value on an axis (an upstream auth type, connection type, discovery or credential kind, inbound auth mode, caller credential, surface) is also added to every existing test that enumerates that axis, and the skill's sections 2 and 3 name it (skill section 6). Flag a PR that adds only its own new tests.
- Harness conventions: one folder per test named by its ID, every request titled with the ID, independent tests that restore what they change, exact assertions, no early return on an error status, no 500 as the expected answer, a known bug asserted with `A.skip(...)`.

## Semantic Cache Wiring

Every semantic cache change a client can observe ships with rows in the semantic cache wiring suite, `tests/e2e/api/runners/build-semantic-cache-wiring.mjs`. AGENTS.md ("Every semantic cache change ships with semantic cache wiring cases") and `.claude/skills/semantic-cache-wiring/SKILL.md` hold the full rules and, in section 3, the cases each kind of change needs. Review only behaviour a PR adds or changes against them:

- Semantic cache behaviour covers the `semantic_cache` plugin and its config, what a request writes, hits or misses and what a hit replays, direct and semantic mode on every cacheable request type and route, streams, the `x-bf-cache-*` request headers, `extra_fields.cache_debug` and the `x-bifrost-cache-*` response headers, identity scoping, the `/api/cache` clear endpoints, the vector stores and the cache fields on log rows, logs filters and stats. Its cases go in the semantic cache wiring suite, never in `provider-harness.json`.
- A config field is covered with its default, `null` on a PUT, its exact 400s on create and update, GET echoing it, and its effect in direct and semantic mode.
- A cache key input is covered with a hit on the same request, a miss with only that input changed when it must keep entries apart, and a hit on the first entry when it must not (reordered tools, letter case, surrounding whitespace), in both modes, streamed and not, plus the paraphrase in semantic mode.
- A request type, route or replay change covers a write, a hit and a miss on that type and its stream, a replay equal to the original, the body `cache_debug` and headers agreeing on `/v1` and `/openai` (headers only, with no body `cache_debug`, on the other SDK routes), and the log row.
- A vector store change passes the same rows on Redis and on Weaviate, plus that store's own test file.
- Flag rows that cover one cache mode, request type, route or stream when the change reaches more and the PR does not say why the others are out of reach.
- A new value on an axis (a request type, route, config field, request header, `cache_debug` field or response header, vector store, caller identity, cache key input) is also added to every existing row that enumerates that axis, and the skill's sections 2 and 3 name it (skill section 6). Flag a PR that adds only its own new rows.
- Suite conventions: the collection is regenerated from the generator and never hand-edited; every request of a case is named by its ID; reads that must hit go through `hit()` and are polled with `x-bf-cache-no-store`; a miss runs only after its isolation hit; keys and namespaces carry the run ID; a row that changes the plugin restores the folder's baseline; exact assertions, no early return on an error status, no 500 as the expected answer.

## Routing Harness

Every routing change a client can observe ships with scenarios in the routing harness: `tests/e2e/api/runners/build-routing-wiring.mjs` for the routing path, `build-model-catalog-wiring.mjs` for the model catalog and `build-model-router-wiring.mjs` for model routers. AGENTS.md ("Every routing change ships with routing harness cases") and `.claude/skills/routing-harness/SKILL.md` hold the full rules and, in section 3, the cases each kind of change needs. Review only behaviour a PR adds or changes against them:

- Routing covers model routers (conditional and classifier), the model catalog and key aliases, a model named without a provider, virtual key provider configs and governance load balancing, key selection and key pins, direct keys, session affinity, fallbacks and retries, `extra_fields.routing_info`, the `x-bifrost-routing-info-*` headers and the routing log trail. Its cases go in the routing harness, never as new folders in `provider-harness.json`; updates to the routing folders already there are fine.
- A conditional router change covers a match and a no-match for each CEL input it reads, each scope that can hold it and the order between scopes, priority, each target shape (provider and model, either alone, neither, a key pin, weights, a first-token cutoff), its fallbacks and chains, and an edit, disable and delete between requests.
- A classifier router change covers each classifier picking each tier, a request it cannot classify and a tier with no model (kept or passed on), tier targets and fallbacks, a classifier router after a chained one, session tiers, and the request types that classify.
- A catalog or alias change covers provider and key mutations reaching `/api/models` and `/api/models/details` and the next route, and exact, case-insensitive and regex aliases.
- A virtual key routing change covers weighted, zero and allow-list-only configs, a candidate that cannot serve skipped at any weight, a caller-named provider skipping the balancing, budgets and rate limits, and each refusal's exact status and message.
- A fallback or retry change covers every fallback source, an exhausted chain returning the primary's error and headers, and each upstream outcome it reaches (429, 5xx, a dropped connection, a refused key).
- When a generator has no step for a case (for the routing wiring: streams, sessions, direct keys, a scripted upstream), the PR extends the generator; flag a case left out for that reason.
- Flag scenarios that cover one scope, config, fallback source or entry point when the change reaches more and the PR does not say why the others are out of reach.
- A new value on an axis (an entry point, routing header, router scope, CEL input, target field, fallback source, classifier, key field, `routing_info` field, provider) is also added to every existing scenario that enumerates that axis, and the skill's sections 2 and 3 name it (skill section 6). Flag a PR that adds only its own new scenarios.
- Harness conventions: the collections are regenerated from the generators and never hand-edited; routing requests are sent once and judged once, and only catalog, log, trail and pricing reads poll; everything a scenario creates is run-scoped except standard providers, which keep their fixed name on the clean server; exact assertions, distributions as membership and never exact splits, no early return on an error status, no 500 as the expected answer.

## Path-Specific Checks

For `core/providers/**`:

- Verify error converters populate provider, model, and request type metadata.
- Verify unsupported operations return the repository's standard unsupported-operation error behavior.
- For new provider operations, check all providers and the provider interface are updated consistently.
- For streaming responses, check idle timeout handling and chunk accumulation behavior.
- For streaming provider code, check use of `BuildStreamingClient` or `BuildStreamingHTTPClient` and `ReleaseStreamingResponse` rather than unary-client timeout behavior.

For `core/mcp/**`:

- Check tool filtering across global, client, tool, and per-request filters.
- Review agent loops for bounded depth, deterministic tool execution behavior, and safe error propagation.
- Preserve deterministic tool registration, discovery, and filtering behavior across in-process, SSE, streamable HTTP, and code-mode clients.
- Ask for MCP harness cases for observable behaviour changes (see MCP Harness above).

For `framework/streaming/**`:

- Validate delta copying, accumulator ownership, and final response construction.
- Watch for aliasing bugs where chunks or response fields can be mutated after being published.
- Preserve the pattern where streaming chunks are accumulated into a full response for post-hooks without changing already-published chunks.

For `transports/bifrost-http/handlers/**`:

- Verify handler changes keep SDK integration behavior compatible with OpenAI, Anthropic, Bedrock, Google GenAI, LangChain, LiteLLM, and PydanticAI where relevant.
- Check request parsing, error status codes, and middleware ordering.
- Configuration changes go to the database first and memory follows (see Live Store above). A create or update re-reads the written record; if that read fails, memory keeps the record's previous version and the handler answers 500 saying the write was saved but not reloaded, except a write whose answer carries a value shown once (a rotated key, a webhook secret), which answers 2xx with the value and `loaded: false` (see Live Store above). A manager method, callback or hook a write triggers returns its error for the handler to answer; flag one that returns nothing or only logs. A delete removes its record without a read; if the re-read of the records naming it then fails, they keep their previous records and the handler answers 500, while the deleted record stays removed. Do not ask for a rollback of the committed write.

For `plugins/semanticcache/**` and `framework/vectorstore/**`:

- Every vector store gives the same answer for the same rows: similarity is cosine on every store, and a store-specific change ships with the cosine check in that store's test file.
- Ask for semantic cache wiring rows for observable behaviour changes (see Semantic Cache Wiring above).

For audit events in `transports/bifrost-http/handlers/**`:

- Audit commit point: a handler that saves config must record its typed audit event with `lib.RecordAuditChange` right after the write commits, before any step that can still fail (reload, read-back, rebuild, broadcast, key or cache reload). Flag an error return between a successful write and the record call, including a step a PR inserts above an existing, unchanged record call, so review the whole handler and not just the diff. Also flag a record placed before the write, a handler that saves config with no typed event, and a snapshot that carries a secret.

For `plugins/governance/**`:

- Review budget, rate-limit, virtual key, and RBAC paths for fail-closed behavior where security is involved.
- Check that fallback and retry attempts do not double-count or undercount usage unexpectedly.
- Preserve nil-versus-empty access semantics where configured lists distinguish allow-all, deny-all, and explicit allow-list behavior.
- Ask for routing harness cases when a change alters virtual key routing or load balancing (see Routing Harness above).

For `plugins/routing/**`, `framework/routing/**`, `framework/modelcatalog/**` and `plugins/modelcatalogresolver/**`:

- Ask for routing harness cases for observable routing changes (see Routing Harness above).

For `ui/**`:

- Check interactive workflows for loading, empty, error, and success states.
- Alert on browser crypto API usage because it requires secure contexts and can fail outside HTTPS, except localhost and other secure contexts.
- Preserve existing component conventions and avoid broad visual rewrites in unrelated PRs.
- Reuse existing constants, page structure, shared components, and `data-testid` naming patterns before introducing one-off UI conventions.

For `docs/**`:

- Check examples against actual config schema, handler names, provider support, and Make targets.
- New docs pages should be included in `docs/docs.json` when they are intended to be navigable.
