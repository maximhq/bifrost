---
name: routing-harness
description: Use when a change touches how a request is routed (model routers, conditional and classifier, the model catalog and key aliases, a model named without a provider, virtual key provider configs and governance load balancing, key selection and key pins, direct keys, session affinity, fallbacks and retries, extra_fields.routing_info, the x-bifrost-routing-info-* headers and the routing log trail) or when asked to add routing tests. Lists the cases each kind of routing change needs, where they go in the routing harness, how to write them and how to run them. Routing cases go in the routing harness, never in the provider harness.
---

# Routing harness

Every end-to-end routing case lives in the routing harness, three generated suites:

- `tests/e2e/api/runners/build-routing-wiring.mjs` generates `tests/e2e/api/collections/bifrost-routing-wiring.postman_collection.json`: which provider, model and key a request is routed to, the refusal when it cannot be, its fallbacks, `routing_info`, and the stored log and routing trail.
- `tests/e2e/api/runners/build-model-catalog-wiring.mjs` generates `tests/e2e/api/collections/bifrost-model-catalog-wiring.postman_collection.json`: provider and key changes reaching the catalog read endpoints, and aliases resolving at inference.
- `tests/e2e/api/runners/build-model-router-wiring.mjs` generates `tests/e2e/api/collections/bifrost-model-router-wiring.postman_collection.json`: model routers, conditional and classifier, from their conditions, scopes, priorities, targets, fallbacks, chains and classifier tiers to the stored log row and routing trail, plus the routing rule and Complexity Router paths the gateway does not serve (a GET answers 404, any other method 405). Every upstream, the classifiers included, is `runners/provider-error-fixture.mjs`, so it is deterministic and needs no keys.

The routing and catalog collections are committed: edit the generator, regenerate, and commit both. The model router collection is not committed: its runner generates it at the start of each run, so commit only the generator. Never hand-edit the JSON. Each runner in `tests/e2e/api/runners/individual/` boots a clean Bifrost (no providers, SQLite config and logs stores) with `--binary` and runs its collection; CI runs all three from `.github/workflows/scripts/test-api-integrations.sh`. The routing and catalog runs are live and paid (OpenAI, Anthropic, Gemini, Azure, Bedrock and Vertex through `env.<NAME>` keys): run the free checks in section 5 yourself and hand the live commands to the user. The model router run is free: run it yourself.

Read AGENTS.md "Every routing change ships with routing harness cases" first. Cite names, not line numbers: the helpers below are names in the two generators and in `tests/e2e/api/runners/lib/collection-builder.mjs` on `dev`.

## 1. What goes where

| What changed | Test it in |
|---|---|
| Routing a client can observe: the provider, model and key that serve a request, the refusal, fallbacks, `routing_info`, the routing headers, the log row and `routing_engine_logs` | `build-routing-wiring.mjs`, plus Go unit tests |
| Model routers: how a router's condition, scope, priority, targets, fallbacks, chain or classifier routes a request, its management API, and what its log row and trail record | `build-model-router-wiring.mjs`, plus Go unit tests in `plugins/routing` |
| Provider and key changes reaching `/api/models`, `/api/models/details` and the base model list; aliases resolving at inference | `build-model-catalog-wiring.mjs`, plus Go unit tests |
| A function's logic, a race, an error path no request can reach | Go unit tests beside the code: `plugins/routing` (model routers, the complexity classifiers and suggestions), `framework/routing`, `framework/modelcatalog`, `plugins/modelcatalogresolver`, `plugins/governance`, `core/keyselectors`, `core/sessionaffinity_test.go` and the key selection and fallback tests in `core` |
| How well the complexity suggestions route a labelled corpus | `tests/cmd/complexitysuggesteval` (offline scoring, not a regression gate) |
| The model router and model catalog pages | Playwright (`tests/e2e/features/model-routers/`, `model-catalog/`) |
| How a provider converts the request it was routed to or the response it returns | the provider harness (`.claude/skills/harness-test-writer/SKILL.md`) |

A change that reaches both routing and a provider's conversion needs both.

`provider-harness.json` already holds hand-written routing folders (governance routing, catalog routing, key pool selection, fallback coverage, the routing error fixture, session affinity, direct keys, model routers, and the session, retry and key cases that use a router to set up their route). They stay where they are: a change that alters what one of them pins updates it in place, following `harness-test-writer`, and hands over its provider-harness run as well. New routing cases never go there. List them with:

```bash
node -e 'const c=require("./tests/e2e/api/collections/provider-harness.json");for(const f of c.item)if(/rout|session|fallback|direct.key|catalog|alias|model router|complexity/i.test(f.name))console.log(f.name)'
```

`bifrost-v1-vk-routing.postman_collection.json` is an older hand-maintained stub that CI does not run: add no cases there.

## 2. The axes a case is placed on

Every routing change sits on some of these axes. Section 3 says which ones a kind of change must cover; cover every value the change can reach, not only the one named in the issue.

- **Model string:** provider-prefixed (`provider/model`, split only on a known provider), bare (resolved by a router, a virtual key's load balancing or the catalog), an alias, and a model no provider serves.
- **Entry point:** `/v1/chat/completions`, `/v1/responses` and `/v1/embeddings`, streamed and not; the SDK routes (`/openai`, `/anthropic`, `/genai` and the others), whose integration the catalog resolver prefers; passthrough routes, which fix the provider and skip rules, load balancing and the resolver, among them the Bedrock control-plane GETs (ListInferenceProfiles, GetInferenceProfile, ListFoundationModels and GetFoundationModel under `/bedrock` and `/bedrock_passthrough`), which check a get's id as written, never through a key alias, and name no model on a listing; batch and files, which need a provider and use only keys marked for the batch API; realtime, which runs the routing hooks once per connection and has no fallbacks.
- **Caller credential:** none, a virtual key (`x-bf-vk`), a direct key (`x-bf-direct-key`); with and without a key pin (`x-bf-api-key-id`, `x-bf-api-key`).
- **Virtual key provider configs:** a weight (a number, 0, and `null` for an allow-list with no balancing), `allowed_models` (`["*"]`, explicit names, `[]`), `blacklisted_models`, `key_ids`, budgets and rate limits, one provider and several.
- **Model router (both modes):** scope (virtual key, user, team, customer, global) and the order between them; priority, held once per scope; enabled; the CEL inputs (`model`, `provider`, `request_type` with its `_stream` suffix, `headers` and `params` with lowercased keys, the caller's virtual key, team and customer, `budget_used`, `tokens_used`); `chain` and `routing_chain_max_depth`.
- **Conditional router:** targets (provider and model, either alone, neither, a key pin, weights summing to 1, `ttft_timeout_ms`) and each target's fallbacks in the string, provider-only and object (`key_id`) forms. The dashboard edits one list for the router and writes it onto every target; a router step's `fallbacks` in the generator does the same.
- **Classifier router:** the classifier (semantic, decision, llm) and its similarity or confidence floor, the phrases per tier, each tier's targets and their own fallbacks and first-token cutoff, `empty_target` (keep the request's model or pass it to the next router) for a request it cannot classify or a tier with no model, session tiers, and the request types that classify (chat and Responses, streamed and not; not embeddings).
- **Key:** its `models` and blacklist (written in alias names), its aliases (exact, case-insensitive, regex), enabled, weight, the batch API flag; one key and a pool.
- **Session:** `x-bf-session-id` (and the client session headers it falls back to), `x-bf-session-ttl`, `x-bf-session-affinity` off; the route binding and the key binding.
- **Fallback source:** the caller's (the body's `fallbacks`), a router target's (which replace the caller's), the virtual key's auto-attached ones, and the catalog's inferred ones.
- **Upstream outcome:** success, a caller fault (400, 409, 413, 415, 422), a 429 with and without a retry hint, a 5xx, a dropped connection, a slow first token, a refused key.
- **Where the outcome shows:** `routing_info` (provider, model, key, `resolved_key_alias`, `is_fallback`, `primary_*`, `requested_*`), the `x-bifrost-routing-info-*` headers, the error's status, message and type, `fallback_attempts`, the log row (selected key, virtual key, `fallback_index`, `parent_request_id`) and `routing_engine_logs`.
- **Where the config comes from and when it changes:** created through the API, edited, disabled and deleted between requests, and from `config.json` at boot.

## 3. The cases each kind of change needs

Each block lists what the cases must prove and which generator they go in. For every kind of change, also cover: the change on and back off, the change taking effect on the next request without a restart, and every entry point it reaches. Where a block needs a step the generator does not have yet, add the step in the same PR (section 6).

**Conditional routers**: CEL, scope, priority, targets, fallbacks, chains (model router wiring):
- A match and a no-match for each CEL input the change reads, and a header or parameter that is absent not matching, with the trail's no-match line naming it.
- Each scope that can hold the router and the order between scopes, deleting each in turn handing the request down; priority within a scope and the 409 for a taken priority, on create and on a move.
- Each target shape: provider and model; provider only, which keeps the requested model; model only, which keeps the requested provider; neither, which keeps the request; a key pin, which wins over the caller's pin; weights across targets (`distribution`, membership, never an exact split) and their validation; a first-token cutoff on a stream.
- The router's fallbacks replacing the caller's, and none leaving the caller's; the string, provider-only and key-pinned forms; one pinned to a missing key and one whose provider was deleted, skipped with a trail warning; a target and a fallback the virtual key refuses.
- Chains: the next router sees the chosen model, each router fires once, only the last router that chose a target sets the key and fallbacks, and a router that keeps the request leaves the chained router's choice and record.
- A router created, edited, disabled and deleted between requests; an invalid CEL answered 400 on create and on update.
- The log row (`model_router_id`, `model_router_name`, `routing_engines_used`), the router filter on the logs list and an old `routing_rule_ids` link, and the trail.

**Classifier routers** (model router wiring):
- Each classifier (llm, decision, semantic) picking each tier, recorded on the row with its tier and its call in `routing_metadata`; a request it cannot classify, and an answer below its confidence or similarity floor, getting no tier.
- A tier with no model and a request with no tier, kept or passed on by `empty_target`; a tier target's own fallbacks and first-token cutoff.
- A classifier router after a chained conditional router seeing its rewritten model; only the first router that matches each pass tried.
- Session tiers only rising; the request types that classify and one that does not.
- Validation: phrases for every tier, a tier on every classifier target and none on a conditional one, the confidence floor's range.

**The model catalog, key aliases and a model named without a provider** (catalog wiring for the read endpoints, routing wiring for the route):
- A provider or key added, updated, disabled, re-enabled and deleted, reaching `/api/models` and `/api/models/details`, and the next request's route.
- Aliases: exact, case-insensitive and regex; one alias on two keys, each resolving its own target; the resolved name routed directly refused when only the alias is allowed; allow-lists and blacklists written in alias names; `routing_info.resolved_key_alias`.
- A bare model resolved through the catalog: the candidates, the integration route's own provider preferred, the others as inferred fallbacks, which stop after a caller-fault error but not after no key supporting the model.
- Discovery failing or disabled keeping the allow-listed models; a keyless provider; the base model list unchanged by key edits.
- The catalog bounding a virtual key's `["*"]`.

**Virtual key routing and governance load balancing** (routing wiring):
- Weighted, zero and allow-list-only configs; `allowed_models` as `["*"]`, explicit names and `[]`; blacklisted models; `key_ids`.
- A bare model balanced across the providers that can serve it (`providerDistribution`), skipping one that cannot (a key gate, a blacklist, a disabled key) even at the highest weight; the auto-attached fallbacks.
- A caller-named provider skipping the balancing.
- A candidate over its budget or rate limit dropping out of the pick, and 402 or 429 when nothing else can serve.
- Each refusal's exact status and message: 401 when a key is required, 403 for a blocked provider or model, 400 when no key can serve the model.
- An update applying to the next request; weight validation on update.

**Key selection, key pins and direct keys** (routing wiring; direct keys need steps):
- A pool of two or more keys: the share under weights (`keyDistribution`, membership, never an exact split), a disabled key, a key whose `models` or blacklist excludes the request; the errors when nothing is left (400 no key supports the model, 503 no eligible keys, 502 every key's credential refused).
- A pin by ID and by name, and an unknown pin's error; a rule's pin winning over the caller's; a fallback's own `key_id`.
- Batch and file requests using only batch API keys.
- A direct key with the server setting on and off: it skips the pool and the virtual key's key filter, is held to the literal model name, is dropped on a fallback, and a provider refusing it returns that provider's error whatever `max_retries` is.

**Session affinity** (routing wiring; no steps yet):
- The session headers, the TTL and `x-bf-session-affinity` off.
- A bound route moved to the front of the chain only when the caller named no provider; a caller key pin on the head provider blocking the move; a stale binding dropped.
- The key binding: pools of two or more keys, the first attempt only, never realtime, batch or files.
- What binds: the route that served; a followed binding that failed is dropped; a cancellation keeps bindings; a fallback served with a direct key binds nothing.
- A session over a rule's pick and over a virtual key's pick.

**Fallbacks, retries and upstream errors** (routing wiring; errors need a scripted upstream, section 6):
- Each fallback source, and which one replaces which.
- Tried in order until one serves; one the virtual key refuses; a provider with no config skipped; `is_fallback` and `primary_*`; the fallback's own log row (`assertFallbackRow`).
- An exhausted chain returning the primary's error and headers with `fallback_attempts`, on `/v1` and on the SDK routes.
- Retries: a 429 rotating keys after its hint, a 5xx or a dropped connection retrying the same key, a refused key marked dead with an extra attempt, `max_retries`.
- A stream dropped mid-way and a slow first token against a first-token cutoff.

**An entry point or request type that reaches routing** (routing wiring):
- The change on each `/v1` route and stream it reaches and on the SDK routes that carry it, with the route in the scenario title and the shape a real client on that route sends.
- Passthrough, batch and files, and realtime where the change reaches them, each with what it skips.
- The Bedrock control-plane GETs (`controlPlaneRoute`), when a change reaches virtual key access, key restriction or key aliases: both listings and GetInferenceProfile under both `/bedrock` and `/bedrock_passthrough` (GetFoundationModel shares GetInferenceProfile's path handling and has no case yet); a get served by the only key the virtual key may use with its id coming back as sent and no `x-bifrost-routing-info-alias-*` header, under a key that aliases that id; each listing served within the key restriction; a listing that leaves out a profile the virtual key allows but no key it may use lists in its models (`expectListIds`); a blacklisted id that is also allowlisted, and an unlisted one, refused with the exact 403 and message. The listing filter itself (entries trimmed to the access) is pinned in the provider harness, folder 162.

**`routing_info`, the routing headers and the routing log** (routing wiring):
- Every field the change touches, set on a success and on errors after a route is chosen, and absent on errors before a route is chosen; the `x-bifrost-routing-info-*` headers agreeing with the body (`expectHeaderProviderRef`); the log row's key, virtual key and fallback index (`assertLog`); `routing_engine_logs` (`assertRoutingTrail`).

**The routing management APIs**: model routers (model router wiring):
- Each invalid field's exact 400 and each conflict's 409; create, read, update and delete round trip; the change reaching the next request; a router declared in `config.json` loading and routing, and a `config.json` that still declares routing rules, the Complexity Router settings or a router's `tier_boundaries` refused at boot with the migration command (both checked by the model router runner before its collection); the routing rule and Complexity Router paths not served (404 on GET, 405 on any other method).

## 4. Writing a case

- **Generator and ID:** routing goes in `build-routing-wiring.mjs`, catalog reads in `build-model-catalog-wiring.mjs`. A scenario is `{ id, title, description, steps }`. The `id` is kebab-case and unique, and it names every run-scoped resource the scenario creates. The `title` is the Newman folder name; `collections/collection-scripts.test.mjs` finds some scenarios by their title, so renaming one means updating that test.
- **Routing wiring steps:** `addProvider` (`ref`, `providerType` from `PROVIDERS`, `providerKind: "standard"`, keys built with `key()`), `createVK` (configs built with `vkProvider()`), `updateVK`, `assertVKWeight`, `updateKey`, `deleteProvider`, `route` (`model`, `bareModel`, `routeRef`, `useVk`, `pinKey`, `fallbacks`, `endpoint`, `requestId`, and the `expect*` checks), `storageRoute`, `controlPlaneRoute` (a Bedrock control-plane GET under `/bedrock` or `/bedrock_passthrough`: `prefix`, `path`, `query`, `useVk`, `pinKey`, `expectJson`, `expectListIds` (the ids of one array of a listing, with those to `include` and to `exclude`), and either `expectServedBy` for a 200 or `expectStatus` with `expectErrorType` and `expectErrorMessage` for a refusal; a 200 without `expectServedBy` is refused by the generator, since the generic success check expects a chat answer), `keyDistribution`, `providerDistribution`, `assertLog`, `assertFallbackRow`, `assertRoutingTrail`, `aliasPricing`, and `cleanup` last. A scenario has at most one virtual key. Routing by model router belongs in the model router wiring.
- **Model router wiring steps:** `provider` (a fixture-backed provider; its keys, `<ref>-k1` or the `keys` named, serve every model the scenario names unless `keyModels` narrows one, `keyWeights` sets a weight, and `readd: true` creates a deleted provider again), `customer`, `team`, `vk` (`providers` with `keyRefs` for key_ids, `teamRef`), `router` (`cel`, `scope` with `scopeRef`, `priority`, `chain`, `emptyTarget`, `targets`, `fallbacks`, `classifier` for a classifier router, and `mode` or `name` to send a refused one), `routing`, `targets`, `deleteRouter`, `deleteProvider`, `updateKey`, `directKeys` (allows direct keys; teardown restores the client config), `getRouter`, `waitReady` (a semantic classifier's warm-up), `api` (a management call's status and message), `send` (`model`, `text`, `stream`, `endpoint`, `vkRef`, `pinKeyRef`, `keyNameRef`, `session`, `headers`, `query`, `fallbacks`, `saveAs` to keep the provider and key that served, and `expect`), `distribution` (`by: "key"`, `share` bounds), `turns` (many turns of one session judged against each other: `reroll`, `hold` or `same`), `log`, `fallbackLog`, `trail` (`has`, `hasNot`, and `counts` for a line that must appear a set number of times) and `logFilter`; teardown is generated for everything the scenario created. A scenario is built with `scenario(id, title, description, (h) => steps)`: `h.m(kind, tag)` names a fixture model (`upstream-ok`, `upstream-503`, `upstream-slow`), `h.route(ref, model)` the `provider/model` string, and `h.gate()`/`h.and(...)` a condition on the run-scoped `x-mr-case` header that every request of the scenario carries, so no router takes another scenario's traffic. Text carrying `TIER=SIMPLE`, `TIER=MEDIUM` or `TIER=COMPLEX` (with `@<confidence>` for a decision answer) is that tier to every classifier.
- **Catalog wiring steps:** `addProvider`, `addKey`, `updateKey`, `deleteKey`, `deleteProvider`, `assertModels`, `assertModelDetails`, `captureModel`, `assertProviders`, `assertBaseModels`, `assertInference`. A contract in `scenariosFor` runs once for each entry in its `PROVIDERS`; one in `GLOBAL_SCENARIOS` runs once.
- **Sent once, judged once:** `route` and the distribution steps are sent once and judged once. Before the first of them, one step per newly added provider polls until the catalog lists its models. Only catalog, log, trail and pricing reads poll, so a route that shows up only on a retry fails. A new step that sends inference joins `inferenceSteps`.
- **Names:** providers are `catwiring-rt-<id>[-<ref>]-{{run_id}}`. A model a rule's CEL matches is a run-scoped alias (`catwiring-<tag>-{{run_id}}`), so the rule never sees another run's traffic. A standard provider (`providerKind: "standard"`, and Azure, Bedrock and Vertex always) is the server's global one, which is why the runners boot a clean server.
- **Teardown** is generated: the rule, the virtual key, then every provider the scenario added; a failing step jumps to it. A new step that creates something adds its delete there.
- **Credentials:** keys are always `env.<NAME>`, never written into the collection. A new provider adds its entry to `PROVIDERS` and its variables to the README's list.
- **Assert facts, exactly:** the status, the type (`expectErrorType`), the provider and key, and the message (`expectErrorMessage`, compared whole, where the full message is known; `expectErrorSubstr`, a substring match, only where it is not, with enough of the message that a different error cannot contain it). Both resolve run variables such as `{{run_id}}`. Distributions assert membership (`expectOnly`, `expectNever`, `expectAll`, `expectKeyIds`), never exact splits. Never return early on an error status, and never assert a 500 as the expected answer: a case for an exhausted chain or for retries scripts its primary with the error fixture's `upstream-503` or a 4xx, so the primary's error it expects back is never a 500.
- **A known bug:** the generators have no skip. Add the case in the PR that fixes the bug, asserting the intended answer.
- **Red before green:** state in the report which assertion fails on the code before the change and why, so the user's run before and after the change confirms it.
- **Regenerate:** `node tests/e2e/api/runners/build-routing-wiring.mjs` and `node tests/e2e/api/runners/build-model-catalog-wiring.mjs` reproduce the committed files byte for byte on unchanged code, so `git diff` shows only your scenarios.

## 5. Running

Run these yourself:

```bash
# Go first: the packages the change touches
(cd plugins/routing && go test ./...)
(cd plugins/governance && go test ./...)
(cd plugins/modelcatalogresolver && go test ./...)
(cd framework && go test ./modelcatalog/... ./routing/...)
(cd core && go test .)

# the generators: regenerate, then read the diff and confirm every changed scenario is one you meant to change
node tests/e2e/api/runners/build-routing-wiring.mjs
node tests/e2e/api/runners/build-model-catalog-wiring.mjs
git diff tests/e2e/api/collections/

# the collection script tests (offline)
node tests/e2e/api/collections/collection-scripts.test.mjs

# the model router suite: free and offline, so run it yourself against a local build (--binary boots the one built here);
# the runner generates its collection first
node --test tests/e2e/api/runners/build-model-router-wiring.test.mjs
[ -f go.work ] || make setup-workspace
go build -o tmp/bifrost-http ./transports/bifrost-http
tests/e2e/api/runners/individual/run-newman-model-router-wiring-tests.sh --binary tmp/bifrost-http --port <port> --fixture-port <port>
```

No Makefile recipe runs these packages' tests by name (`make test-governance` runs the separate `tests/governance` module, not `plugins/governance`), so run them with `go test` as written; the Makefile-only rule in `resolve-pr-comments` is about provider tests. Report a `--- SKIP` as skipped, never as passed: the governance package's Postgres tests skip themselves without a local Postgres.

The live runs are the user's to trigger: end the report with the ones the change reaches, every placeholder filled in. Each runner needs Bash 4 or later (on macOS, Homebrew's bash), a free port, and these keys in the shell it starts from, since the server it boots inherits them: `OPENAI_API_KEY`, `ANTHROPIC_API_KEY` and `GEMINI_API_KEY` for both, plus `AZURE_API_KEY`, `AZURE_ENDPOINT`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_REGION`, `VERTEX_PROJECT_ID`, `VERTEX_PROJECT_NUMBER` and `VERTEX_CREDENTIALS` for the routing wiring. The Bedrock control-plane scenarios also need `AWS_REGION` set to a US region that serves the US cross-region inference profiles (`us-east-1`, for one), and the AWS credentials allowed `bedrock:GetInferenceProfile`, `bedrock:ListInferenceProfiles` and `bedrock:ListFoundationModels` besides invoking the models.

```bash
# build from the local modules: a plain `make build` sets GOWORK=off and uses the published core, framework and plugins
[ -f go.work ] || make setup-workspace
make build LOCAL=1
lsof -nP -iTCP:<port> -sTCP:LISTEN
tests/e2e/api/runners/individual/run-newman-routing-wiring-tests.sh --binary tmp/bifrost-http --port <port>
tests/e2e/api/runners/individual/run-newman-model-catalog-wiring-tests.sh --binary tmp/bifrost-http --port <port>
```

The runners take no folder filter, so each runs its whole collection. Report the scenarios you added or changed, the runs the user should start, and the provider-harness run for any existing routing folder the change touched.

## 6. Adding a new value to an axis

A new entry point, request type, routing header, rule scope, CEL input, target field, fallback source, classifier, key field, `routing_info` field or provider is a new value on one of the axes in section 2. Its own new scenarios are not enough:

1. **Add it to every existing scenario that enumerates the axis.** Grep for an existing value of the axis to find them: an entry point in the `route` step's `endpoint` map and the scenarios that run on more than one route (`exhausted-fallback-headers`); a provider in both generators' `PROVIDERS` (the catalog contracts run once per entry); a `routing_info` field in `routeAssertLines`; a log field in `logAssertLines`. A scenario that deliberately leaves the new value out says why in its `description`.
2. **Update this skill.** Add the value to its axis in section 2 and to every block in section 3 that names that axis. A new kind of change gets its own block in section 3. Keep the AGENTS.md rule and the review configs (`.coderabbit.yaml`, `.greptile/`) in step when the rule itself changes.
3. **Extend the generator when it cannot express the case, in the same PR.** Add a case to `expandScenario`'s switch (an unknown step type throws), built from the `lib/collection-builder.mjs` helpers: `request`, `item` and `events`, `singleTest` for a request sent once, `pollTest` for a read that waits, `mutationTest` and `cleanupTest`. Join `inferenceSteps` if it sends inference, add the teardown for what it creates, and pin script logic that is easy to get wrong with a test in `collections/collection-scripts.test.mjs`, as the alias collision, key split and `updateVK` tests do.
4. **Extend the runner when the clean server cannot produce the setup.** A scripted upstream (errors, retry hints, slow first tokens, dropped streams) is `runners/provider-error-fixture.mjs`, which answers by model name: the runner starts it and a custom provider's `base_url` points at it. A server setting or plugin config the clean server lacks (direct keys, a model router's classifier, a `config.json` object to read back) goes in the config `runners/lib/clean-bifrost.sh` writes, or is set through the management API inside the scenario.

Not covered today in the routing wiring, so a change that reaches one of these extends the generator for it in the same PR: streams, `/v1/responses`, `/v1/embeddings`, `/genai` and the other SDK routes, passthrough other than the Bedrock control-plane GETs, batch and files, realtime; session affinity; direct keys; key pins and the `routing_info` checks on `/anthropic`; retries and upstream errors; more than one virtual key; virtual key budgets and rate limits, teams and customers, `key_ids` on update; `deleteKey`; anything loaded from `config.json`. The model router wiring covers routers on streams, `/v1/responses` and `/v1/embeddings`, scopes, sessions, key pins, direct keys and a scripted upstream; it does not cover routers on the SDK routes, passthrough, batch and files, realtime, or `routing_chain_max_depth`.
