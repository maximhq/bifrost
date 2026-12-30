# AGENTS.md — Bifrost AI Gateway

> Context for AI agents (Claude Code, Copilot, Cursor, etc.) working on this codebase. Read this fully before making changes.

## What is Bifrost?

Bifrost is a high-performance AI gateway that unifies 20+ LLM providers behind a single OpenAI-compatible API with ~11µs overhead at 5,000 RPS. It also serves as an MCP (Model Context Protocol) gateway, turning static chat models into tool-calling agents.

GitHub: `maximhq/bifrost`

---

## Repository Layout

```
bifrost/
├── core/                           # Go core library — the engine
│   ├── bifrost.go                  # Main struct, request queuing, provider lifecycle (~3.4K lines)
│   ├── inference.go                # Inference routing, fallbacks, streaming dispatch (~1.9K lines)
│   ├── mcp.go                     # MCP integration entry point
│   ├── schemas/                   # ALL shared Go types — 41 files
│   │   ├── bifrost.go             # BifrostConfig, ModelProvider enum, RequestType enum, context keys
│   │   ├── provider.go            # Provider interface (30+ methods), NetworkConfig, ProviderConfig
│   │   ├── plugin.go              # LLMPlugin, MCPPlugin, HTTPTransportPlugin, ObservabilityPlugin
│   │   ├── context.go             # BifrostContext (custom context.Context with mutable values)
│   │   ├── chatcompletions.go     # Chat completion request/response types
│   │   ├── responses.go           # OpenAI Responses API types
│   │   ├── embedding.go           # Embedding types
│   │   ├── images.go              # Image generation types
│   │   ├── batch.go               # Batch operation types
│   │   ├── files.go               # File management types
│   │   ├── mcp.go                 # MCP types
│   │   ├── trace.go               # Tracer interface
│   │   └── logger.go              # Logger interface
│   ├── providers/                 # 20+ provider implementations
│   │   ├── openai/                # Reference implementation (largest, most complete)
│   │   ├── anthropic/             # Non-OpenAI-compatible example
│   │   ├── bedrock/               # AWS event-stream protocol
│   │   ├── gemini/                # Google-specific API shape
│   │   ├── groq/                  # OpenAI-compatible (minimal, delegates to openai/)
│   │   └── utils/                 # Shared: HTTP client, SSE parsing, error handling, scanner pool
│   ├── pool/                      # Generic Pool[T] — dual-mode (prod: sync.Pool, debug: full tracking)
│   │   ├── pool_prod.go           # Zero-overhead sync.Pool wrapper (default build)
│   │   └── pool_debug.go          # Double-release/use-after-release/leak detection (-tags pooldebug)
│   ├── mcp/                       # MCP protocol implementation
│   │   ├── agent.go               # Agent orchestration loop (multi-turn tool calling)
│   │   ├── clientmanager.go       # MCP client lifecycle management
│   │   ├── toolmanager.go         # Tool registration, discovery, filtering
│   │   ├── healthmonitor.go       # Client health monitoring
│   │   └── codemode/starlark/     # Starlark sandbox for code-mode execution
│   └── internal/
│       ├── llmtests/              # LLM integration test infra (48 files, scenario-based)
│       └── mcptests/              # MCP/Agent test infra (40+ files, mock-based)
│
├── framework/                     # Data persistence, streaming, ecosystem utilities
│   ├── configstore/               # Config storage backends (file, postgres)
│   ├── logstore/                  # Log storage backends (file, postgres)
│   ├── vectorstore/               # Vector storage (Weaviate, Qdrant, Redis, Pinecone)
│   ├── streaming/                 # Streaming accumulator, delta copying, response marshaling
│   │   ├── accumulator.go         # Chunk accumulation into full response (~24KB)
│   │   ├── chat.go                # Chat stream handling (~17KB)
│   │   └── responses.go           # Response stream marshaling (~35KB)
│   ├── modelcatalog/              # Model metadata registry
│   ├── tracing/                   # Distributed tracing helpers
│   └── encrypt/                   # Encryption utilities
│
├── transports/
│   ├── config.schema.json         # JSON Schema — THE source of truth for config.json (~2700 lines)
│   └── bifrost-http/              # HTTP gateway transport
│       ├── server/                # Server lifecycle, route registration
│       ├── handlers/              # 27 HTTP endpoint handlers
│       │   ├── inference.go       # Chat/text completions, responses API (~109KB)
│       │   ├── mcpinference.go    # MCP tool execution
│       │   ├── governance.go      # Virtual keys, teams, customers, budgets (~100KB)
│       │   ├── providers.go       # Provider CRUD, key management
│       │   ├── mcp.go             # MCP client registry management
│       │   ├── logging.go         # Log queries, stats, histograms
│       │   ├── config.go          # System configuration
│       │   ├── plugins.go         # Plugin CRUD
│       │   ├── cache.go           # Cache management
│       │   ├── session.go         # Auth/session management
│       │   ├── health.go          # Health checks
│       │   ├── mcpserver.go       # MCP server (SSE/streamable HTTP)
│       │   ├── websocket.go       # WebSocket handler
│       │   ├── devpprof.go        # Pool debug profiler endpoint (~23KB)
│       │   └── middlewares.go     # Middleware definitions
│       ├── lib/                   # ChainMiddlewares, config, context conversion
│       └── integrations/          # SDK compatibility layers
│           ├── openai.go          # OpenAI SDK drop-in compatibility
│           ├── anthropic.go       # Anthropic SDK compatibility
│           ├── bedrock.go         # AWS Bedrock SDK compatibility
│           ├── genai.go           # Google GenAI SDK compatibility
│           ├── langchain.go       # LangChain compatibility
│           ├── litellm.go         # LiteLLM compatibility
│           └── pydanticai.go      # PydanticAI compatibility
│
├── plugins/                       # Go plugins — each has own go.mod
│   ├── governance/                # Budget, rate limiting, virtual keys, routing, RBAC
│   ├── telemetry/                 # Prometheus metrics, push gateway
│   ├── logging/                   # Request/response audit logging
│   ├── semanticcache/             # Semantic response caching via vector store
│   ├── otel/                      # OpenTelemetry tracing
│   ├── mocker/                    # Mock responses for testing
│   ├── jsonparser/                # JSON extraction utilities
│   ├── maxim/                     # Maxim observability
│   └── compat/                    # LiteLLM SDK compatibility (HTTP transport)
│
├── ui/                            # React + vite web interface
│   ├── app/workspace/             # Feature pages (20+ workspace sections)
│   ├── components/                # Shared React components
│   └── lib/                       # Constants, utilities, types
│
├── tests/e2e/                     # Playwright E2E tests
│   ├── core/                      # Fixtures, page objects, helpers, API actions
│   └── features/                  # Per-feature test suites
│
├── docs/                          # Mintlify MDX documentation
│   ├── docs.json                  # Navigation config
│   ├── media/                     # Screenshots (ui-*.png naming convention)
│   └── (architecture|features|providers|mcp|plugins|enterprise|...)
│
├── .claude/skills/                # Claude Code skill definitions (4 skills)
├── go.work                        # Go workspace — requires Go 1.27.4
├── Makefile                       # Build, test, dev commands (1300+ lines)
└── terraform/                     # Infrastructure as Code
```

---

## Go Workspace

Bifrost is a **multi-module Go workspace**. Each module has its own `go.mod`:

```
go.work
├── core/go.mod              # github.com/maximhq/bifrost/core
├── framework/go.mod         # github.com/maximhq/bifrost/framework
├── transports/go.mod        # github.com/maximhq/bifrost/transports/v2
└── plugins/*/go.mod         # 9 plugin modules (governance, telemetry, logging, etc.)
```

**Rules:**
- Run `go mod tidy` in the **specific module directory**, not the root
- Cross-module imports resolve via workspace locally, but need explicit `require` in `go.mod` for releases
- The workspace requires **Go 1.27.4** (`go.work` directive)

---

## Build, Test & Dev Commands

```bash
# Development
make dev                                 # Full local dev (UI + API with hot reload via air)
make build                               # Build bifrost-http binary

# Core tests (provider integration tests — hit live APIs)
make test-core                           # All providers
make test-core PROVIDER=openai           # Specific provider
make test-core PROVIDER=openai TESTCASE=TestSimpleChat  # Specific test
make test-core PATTERN=TestStreaming      # Tests matching pattern
make test-core DEBUG=1                   # With Delve debugger on :2345

# MCP/Agent tests (mock-based, no live APIs)
make test-mcp                            # All MCP tests
make test-mcp TESTCASE=TestAgentLoop     # Specific test
make test-mcp TYPE=agent                 # By category (agent|tool|connection|codemode)

# Framework tests (require local backing services — bring them up FIRST)
docker compose -f tests/docker-compose.yml up -d   # postgres, weaviate, qdrant, pinecone, and the 4 redis variants
make test-framework                                # All framework packages

# Plugin tests
make test-plugins                        # All plugins
make test-governance                     # Governance plugin specifically

# Integration tests (SDK compatibility)
make test-integrations-py                # Python SDK tests
make test-integrations-ts                # TypeScript SDK tests

# E2E tests (Playwright, requires running dev server)
make run-e2e                             # All E2E tests
make run-e2e FLOW=providers              # Specific feature

# Code quality
make lint                                # Linting
make fmt                                 # Format code
```

---

## Architecture

### Request Flow

```
Client HTTP Request
  → FastHTTP Transport (parsing, validation ~2µs)
    → SDK Integration Layer (OpenAI/Anthropic/Bedrock format → Bifrost format)
      → Middleware Chain (lib.ChainMiddlewares, applied per-route)
        → HTTPTransportPreHook (HTTP-level plugins, can short-circuit)
          → PreLLMHook Pipeline (auth, rate-limit, cache check — registration order)
            → MCP Tool Discovery & Injection (if tool_choice present)
              → Provider Queue (channel-based, per-provider isolation)
                → Worker picks up request
                  → Key Selection (~10ns weighted random)
                    → Provider API Call (fasthttp client, connection pooling)
                      → Response / SSE Stream
                → PostLLMHook Pipeline (reverse order of PreLLMHooks)
              → Tool Execution Loop (if tool_calls in response, MCP agent loop)
            → HTTPTransportPostHook (reverse order)
          → Response Serialization
        → HTTP Response to Client
```

### Design Principles

- **Provider isolation**: Each provider has its own worker pool and queue. One provider going down doesn't cascade to others.
- **Channel-based async**: Request routing uses Go channels (`chan *ChannelMessage`), not mutexes. The `ProviderQueue` struct manages channel lifecycle with atomic flags.
- **Object pooling everywhere**: `sync.Pool` wrappers reduce GC pressure. Pools exist for: channel messages, response channels, error channels, stream channels, plugin pipelines, MCP requests, HTTP request/response objects, scanner buffers.
- **Plugin pipeline symmetry**: Pre-hooks execute in registration order, post-hooks in **reverse** order (LIFO). For every pre-hook executed, the corresponding post-hook is guaranteed to run.
- **Streaming**: SSE chunks flow through `chan chan *schemas.BifrostStreamChunk`. Accumulated into full response for post-hooks via `framework/streaming/accumulator.go`.
- **Allowlist changes need the owner's approval first.** `tests/lint/rawmaps/allowlist.txt` and `tests/lint/managersplit/allowlist.txt` change only after the repository owner has approved that exact change: an entry added, edited or removed, its group and reason included. When a lint test reports something unlisted, fix the code so it needs no entry. When you believe it cannot be fixed, stop before editing the file and ask: name the finding, what you tried, why it cannot move, and the entry you propose. A failing lint, a similar existing entry or a general go-ahead for the task is not approval. An agent never adds an entry on its own to make a lint pass, and the PR description lists every entry changed and who approved it.
- **Data lives in the live store**: every piece of data a process keeps (configuration, runtime state, caches) goes in `framework/livestore`. Components keep only handles (connections, goroutines, locks, compiled programs), per-request buffers and in-flight working state: state for one request, stream or run, keyed by its ID and removed on every path that ends it (stream accumulators, pending log entries, traces being built), listed under `inflight` in `tests/lint/rawmaps/allowlist.txt`. Anything that outlives the request belongs in the store. Pick the structure by what a miss means:
  - **Collection**: every row of one config-database kind, loaded at boot and refreshed after every write. A miss means the row does not exist.
  - **Cache**: only the values someone asked for, fetched on a miss by the loader the cache is created with (`NewCache` takes it with the key function, and callers read through `Get` with a request) from wherever they live (the config store included), and dropped by expiry or eviction. A miss means "go fetch".
  - **Table**: what the process itself writes, with no loader. A miss means nothing was written yet. State tables keyed by an entity ID and tables with a generation are tables.
  - **Where each lives**: `Store.Collections` holds config-store collections only, with no methods that merge records or hide state; `Store.Views` holds the tables derived from them that several packages read, rebuilt by a subscriber once per publish; a table only one component uses stays with that component. Follow `.claude/skills/live-store/SKILL.md` when adding or changing anything the live store holds.
  - **Settings are live-store records**: each settings kind stored as one value (client settings with the MCP settings among their columns, framework, global proxy, auth) is a singleton in `Store.Singletons`: a collection holding one record under `livestore.SettingsID`, the config store's own value type, loaded by `LoadAll` (or `LoadRecords` without a config store), never written by its loader and read with `Get`, without a lock. Code that holds a `lib.Config` reads it through its accessor (`ClientSettings`, `FrameworkSettings`, `GlobalProxyConfig`, `AuthSettings`), which returns the settings boot is assembling until the store has loaded and the package default when there is no record; boot code that runs before the load never reads the singleton itself; never add a plain settings field to `lib.Config`, and never change the value an accessor returns. A write saves the rows and refreshes the record (`lib.Config.RefreshClientSettings` and the rest); a component that holds a copy is updated from the record, and a plugin, framework package or handler that follows a setting takes the live store and reads the singleton on each use (`live.Singletons.ClientSettings.Get()`), never a reader function, a pointer into settings or a config store read. `Get` returns nil when nothing is stored, and everything that reads a singleton checks for nil: a plugin, handler or other component once, when it is built, returning an error (`livestore.ErrNoClientSettings` for the client settings), so its reads need no check; one built before the store loads, or that runs without the setting, on each read.
  - A classifier model router's settings live on its own record (`configstore.ModelRouter.ComplexityAnalyzerConfig`, in the model router collection), not in a settings singleton.
  - **Settings writes follow rule 2 below**: the handler saves the rows, then calls its manager's reload (`ReloadClientConfig`, `ReloadFrameworkConfig`, `ReloadProxyConfig`, `ReloadAuthConfig`), which re-reads the record through `lib.RefreshLiveStore` (`lib.Config.RefreshClientSettings` and the rest) and only then applies what follows it (the header matcher, the HTTP client factories, the auth middleware, the routing and compat plugins, the tool manager, the refreshers) from the record, never from the request. Nothing applies a setting to the runtime before its row commits. A failed re-read keeps the previous record and runtime, and the route answers `handlers.SendReloadFailure`. The model catalog download a framework settings save starts is not a step of the save: its failure is logged, and the next sync retries it. A peer runs the same reload with the same retries (`lib.RefreshRetry()`). Every setting follows this, the security ones too. A step of the save that writes the database (the restart-required flag, the session flush after an auth change) runs whatever the reload returned. The client and framework settings rows are written at boot and never deleted, so a missing one is a failed read that keeps the record. The auth rows can be deleted: the record then holds none, and the auth middleware keeps the credentials it runs until the next start, since handed none it would let every request in.
  - **A setting that applies without a restart is read where it is used**: the code that uses it calls its accessor each time (a handler or middleware on each request), or a function set on `lib.Config` before the server starts (`StreamingDecompressThreshold`, called on every compressed request); it never copies the value into a field or a closure at boot, where it would change only at the next restart. The dashboard's restart notice names only the settings that still need one (turning large payload optimization on or off, not its sizes).
  - **Records hold only what their loader fills**: a live-store record type has only the fields its loader fills, and its godoc says what that is; it never reuses a wide table type with fields nobody sets. A snapshot of what a store holds hands out the records themselves (`GovernanceSnapshot`'s keys, teams, customers and model configs), never table-typed views that fill some columns; its budgets and rate limits are the one exception, each a copy of its row's columns with the live usage the governance store keeps, since a limit record's usage columns only seed that store; an adapter answers the one value its reader needs (`VirtualKeyID`), not a row with only that column set; a caller that needs the record's type reads the row and converts it with the loader's converter (`configstore.MCPClientConfigFromTable`), never a store getter that builds it by hand. A reader that needs a row's columns reads the row. `TestRecordsHoldOnlyWhatTheirLoaderFills` and `TestEveryOtherRecordKindHoldsOnlyWhatItsLoaderFills` (`framework/livestore/registry`) cover every collection kind between them and fail on a field of a record that its loader never fills, the fields of a table row it embeds included, unless that kind's `requireLoaderFillsEveryField` call lists the field with the reason its loader leaves it empty. For a new record kind, write fixture rows that set every column its record is read from to a value other than zero (the check counts a zero field, an empty slice or map included, as not filled), read them through the kind's loader in the test, pass the records to `requireLoaderFillsEveryField` with each field the loader leaves empty or zero and its reason, and make a second call over the values of any field holding a struct declared outside the registry (as the MCP client's config and a provider key's key are), since the check descends only into registry structs and embedded ones.
  - **A row this version cannot read fails the read**: a collection loader builds each record as the config store reads its row, so a row stored in a form this version cannot read (a secret that does not decrypt, a value that does not decode) fails every read that reaches it with `configstore.ErrConfigUnreadable` naming it, and is never left out: the boot load and a refresh of the whole kind fail, and a refresh of the row fails and keeps the record (model routers, webhooks, relays, agents). Settings follow their own rule above.
  - **Discovered MCP data travels as `schemas.MCPDiscovery`**: what discovering an MCP client found (its tools, instructions, resources, resource templates and prompts) is never a field of `schemas.MCPClientConfig` or of a live-store record. A create stores it with `CreateMCPClientConfig(ctx, config, discovery)` (nil stores none), a refresh with `UpdateMCPClientDiscovery`, a row becomes one through `configstore.MCPDiscoveryFromTable`, and the runtime gets it from the discovery store (filled from the rows before a client is added, or `SetClientDiscovery`). The `discovered_*` columns stay on `TableMCPClient`.
  - **Listings served from memory** (`from_memory=true`) match the database listing or refuse: they show the database's rows with live usage, or answer 500 when there is no config store or a row read fails, and never fall back to live-store records, which lack columns the rows carry.
- **Adding a config.json section**: Settings read only at boot and never written by the API (server, websocket) stay fields on `lib.Config`; settings the API writes (client, framework, auth, proxy) are live-store records, and they and everything else that becomes live-store data wait in `bootConfig` (`transports/bifrost-http/lib/livestore.go`) until `loadLiveStore`, the one place collections are filled, loads it; a table its owning component fills is the exception (step 5). Until the load the settings accessors return the `bootConfig` value, so a boot step reads settings the same way the request path does. To add a content section or a settings kind:
  1. Add the section to `transports/config.schema.json` (the source of truth, rule 16).
  2. Add the field to `ConfigData`.
  3. Add a field for it to `bootConfig`, saying what fills it and whether a gateway without a config store loads it. A settings kind's loader, with a config store, writes the row boot settled on, so the record read from it holds the same value (boot defaults included).
  4. Write its loader in three steps: parse and validate the section into that `bootConfig` field; with a config store, sync it into the database; for a collection, never write the live store.
  5. Give it a collection and the database loader `LoadAll` uses, or, for content its owning component applies itself, a table that component fills during its own setup, in both modes. Datasheet overrides and the feature flags config.json pins work this way: their owners fill their tables, the feature flag store from `initFeatureFlags` (the flags saved in the database are a collection, `KindFeatureFlag`, which the store reads under the pins) and the model catalog from `loadDatasheetOverridesFromFile`.
  6. For a collection, on a gateway without a config store, add its records to `bootConfig.records` (settings kinds through `bootConfig.settingsRecords`), or say there that it is skipped and keep the loader's early return and warning. A settings kind also gets its accessor on `lib.Config` and its singleton in `Store.Singletons`.
  7. Extend `TestConfigJSONContentPerMode` (`lib/configcontent_test.go`), which pins what each mode loads for every kind `bootConfig` holds.

  Every field config.json can set on an entry that boot compares by hash (a provider key, an MCP client, a relay, a virtual key and the other `Generate...Hash` kinds in `framework/configstore/clientconfig.go`) is written into that hash, or an edit to it in config.json reads as unchanged and is never synced. Each new field gets a case in the kind's hash test (`TestGenerateRelayHash`, `TestGenerateMCPClientHash_*`, ...), and a merge keeps the blocks both sides added to a hash function. A stored MCP client that config.json edits keeps its auth and connection types (`pinMCPClientImmutableFields`), so every setting whose validity depends on them (`per_user_discovery`, `last_user_credential`) is checked again against the stored types before the sync stores it (`pinnedPerUserDiscoveryError`); a new such setting is checked there too, or a block that declares other types stores a setting its client refuses at every boot.

  `TestRepositoryKeepsDataInTheLiveStore` (`tests/lint/rawmaps`, a package of the `tests/lint` module; run every lint with `cd tests/lint && GOWORK=off go test -count=1 ./...`; without `-count=1` Go reports a cached pass, since it does not notice changed files outside the test module) fails on a new `sync.Map` field or package-level `sync.Map`, a map on a struct with a mutex, maps behind an atomic pointer, or a package-level map a function writes; when one genuinely cannot go in the store, ask the owner to approve adding it to `tests/lint/rawmaps/allowlist.txt` with its group and reason.

- **The config.json governance sync is one transaction**: at boot `mergeGovernanceConfig` (`transports/bifrost-http/lib/config.go`) reads the stored governance rows, writes the file's changes, prunes under `source_of_truth: config.json` and moves the windows of limits the writes switched to calendar alignment, all in one transaction, so a failed sync leaves the stored governance as it was. Memory is loaded from the database after the commit.
  1. **Every governance read goes through it**, the prune guard's included: it takes the sync's `tx` and reads through it, in a savepoint, and an error keeps every virtual key the guard was asked about. Only the lookups of names the file refers to (provider keys, MCP clients, relays, agents) read outside it. What the sync publishes outside the store waits for the commit.
  2. **Limits are locked in ID order before they are written**, the order the usage dump takes them in: `lockGovernanceLimits` locks the set `governanceSyncLockSet` returns, before the first write or delete. A new way for the sync to write or delete a limit adds its IDs to that set; `TestPostgres_GovernanceSyncLocksEveryLimitRowItWrites` fails on a limit row changed without the lock.
3. **Limits stored with windows are saved beside the rows.** `limitSync` (`lib/configlimitsync.go`) locks them, shows them to the comparison as config.json states them, takes their entries out of the rows the sync writes, and saves them with `SaveLimit`. The file's own words decide what an unchanged entry keeps and what a changed one replaces, as for a row: a budget whose entry changed only in the owner it names stays where it is, since its hash leaves the owner out (`unmoved`), and has no owner once its limit gives it up. A kind a build adds is the exception, since no row can name its owners: a budget the file gives such an owner leaves the one that had it, whichever kind that is, and one such an owner has goes to the owner its row names. A rate limit has the owner whose entry names it, whatever the hashes show: when the entries of others name it, and that of the one that has it no longer does, it leaves that one and goes to them (`giveRateLimits`). An ID the file does give to another owner starts at zero there. A budget that the entries of two owners state goes to one of them, with an ERROR line that names both: of two kinds the later in `limitOwners` (a key before a team before a customer before a kind a build adds), of one kind the later entry, but the first of a kind a build adds. The owner `governance.budgets` lists it for has it before one whose entry states it. A window has one cap for all the entries on its place and period, the lowest, so an entry whose window loses or changes another one takes its cap from the file again, and a window goes on, with its ID and usage, while one budget that fed it stays (`nameWindows`, `windowUsage`). A model config that names another place takes its limit there and leaves the provider's own caps behind (`splitProvider`), and a budget made in the dashboard keeps its own cap on its `TableLimitV2Row` (`MaxCost`) while an entry of the file shares its window. A start refuses a file with a cap that lacks a usable period (`checkCaps`), since its window would never reset; the own caps of a model config and the own rate limit of a key that were there before keep what is stored instead, with an ERROR line. A listed budget or rate limit is checked when a limit gets it from the file (`checkListedCaps`), so one that only an owner under an access profile would have stops nothing. Such an owner gets nothing from the file at any start: as long as it lacks a limit its entry states, whoever else has that, it is asked about again (`unsaved`). Where config.json decides, an entry that names a budget, a rate limit or an owner that is no longer there does not stop the start: an ERROR line names both, and only that link is left out (`declaredLimits`, `validateLinks`). A virtual key that names a team or a customer the file no longer has still stops it, by the foreign key of its row. An owner whose section holds budgets and rate limits is described in `limitOwners` (`lib/configlimitowners.go`), which says where the file keeps its limits and what they link to; another kind of owner is an entry there, never a branch in the sync. A build adds its own kinds with `RegisterLimitOwnerKinds` from its `ConfigStoreReadyHook`: it hands over the entries it parsed (`configstore.RegisteredOwner`) and saves the row of each in the sync's transaction when it is asked (`LimitOwnerKind.Write`, called before the first limit is saved), and the sync does all there is to do with their limits. Such an entry never stops the start: one that is wrong, or whose row the store refuses (`configstore.IsRefusedRow`), leaves its owner as it is stored with one WARN line that names it and what is wrong (`leaveOut`), any other error of the save fails the sync, and an owner the file has no entry for keeps its limits, since removing it is the build's (`configlimitowners_test.go`). A model config of a scope a build registers (`configstore.RegisterModelConfigOwner`) is applied as everyone's is, but the file takes none away by leaving it out, and one on every model, which would be its owner's own limit, is an ERROR line and left out (`leaveOutOwnersOwn`). A cap the owner's entry states itself, not by naming an entry of a section, can be one the file only makes and never edits after (`keepsBudgets`, `keepsRateLimit`). Of a budget that the entry states and `governance.budgets` lists too, the listed cap counts for such an owner, and the entry's own for another. The hash stored for the latter says so (`entryDecides`), so once no entry states the budget its row counts as changed and gives it the listed cap and period again (`listedBudgetIsAsApplied`). A row of `governance.budgets` that a start applies names its owner too, so one that names nobody any more leaves the owner that had it, unless the owner's entry states the budget (`keeps`).
  4. **It is retried as a whole**: `loadGovernanceConfig` runs it again, from a fresh parse of the file's section and a fresh read, when Postgres aborts it as a conflict or another node deleted a key it read. An attempt edits the parsed rows in place, so a load-time rewrite of the section goes in `prepareGovernance`, which every parse runs.
  5. **A window that already ended is not carried over**: when the file switches calendar alignment on, an open window moves onto the calendar grid as in "One adoption step" ("Limit owners behave alike"), and one whose rolling schedule ran out while no node was up (`RollingWindowEnded`, `RollingWindowsEnded`) is left for the reset sweep to clear.

- **The config.json governance sync is one transaction**: at boot `mergeGovernanceConfig` (`transports/bifrost-http/lib/config.go`) reads the stored governance rows, writes the file's changes, prunes under `source_of_truth: config.json` and moves the windows of limits the writes switched to calendar alignment, all in one transaction, so a failed sync leaves the stored governance as it was. Memory is loaded from the database after the commit.
  1. **Every governance read goes through it**, the prune guards' included: both guard types take the sync's `tx` and read through it, in a savepoint, and an error keeps every row the guard was asked about. Only the lookups of names the file refers to (provider keys, MCP clients, relays, agents) read outside it. What the sync publishes outside the store waits for the commit.
  2. **Limits are locked in ID order before they are written**, the order the usage dump takes them in: `lockGovernanceLimits` locks the set `governanceSyncLockSet` returns, before the first write or delete. A new way for the sync to write or delete a limit adds its IDs to that set; `TestPostgres_GovernanceSyncLocksEveryLimitRowItWrites` fails on a limit row changed without the lock.
  3. **It is retried as a whole**: `loadGovernanceConfig` runs it again, from a fresh parse of the file's section and a fresh read, when Postgres aborts it as a conflict or another node deleted a key it read. An attempt edits the parsed rows in place, so a load-time rewrite of the section goes in `prepareGovernance`, which every parse runs.
  4. **A window that already ended is not carried over**: when the file switches calendar alignment on, an open window moves onto the calendar grid as in "One adoption step" ("Limit owners behave alike"), and one whose rolling schedule ran out while no node was up (`RollingWindowEnded`, `RollingWindowsEnded`) is left for the reset sweep to clear.

- **Writes reach memory the same way for every entity**: after a database write, the live store is updated by one of three rules, whatever the entity:
  1. **Delete**: delete the row. A missing row is `configstore.ErrNotFound`, which the route answers 404 with memory left as it is: no manager call, no audit event. After the commit the handler records the audit event, then makes one manager call carrying the deleted ID, which removes the entity's record with one `Remove` ref. The removal reads nothing for the record and cannot fail, and the live store follows the record's links in the same refresh: the records it owns, and those naming it through a `Cascade` link, go in the same publish, and the records naming it through a `SetNull` link are re-read with retries. A kind whose rows a re-create replaces under the same ID declares `RowID`, so a refresh that finds the row replaced, or reads a record memory does not hold, reads again what names it. Deleting a prompt version updates its prompt, whose latest version can change, so it follows rule 2. Nothing lists what a delete affects, neither the store's delete nor the handler, and nothing re-reads those records through a second call (`reloadGrantingVirtualKeys` is for creates and updates). Bound caches stay the caller's to evict, deferred so they go on every exit. If a re-read still fails, the removal stands and the manager returns a `lib.SavedNotAppliedError`: the handler answers `handlers.SendReloadFailure(ctx, "<X> deleted")`, and the delete stays.
  2. **Create or update**: re-read the written rows with retries: a failed read is retried until the request's deadline, or a small fixed budget when it has none, which decides whether another retry starts rather than how long the re-read takes, and a missing row is read again a fixed number of times, wait apart, which also ends at the request's deadline. If the read still fails, keep the previous record and answer 500, saying the write was saved but not loaded. The re-read goes through `lib.RefreshLiveStore` with `lib.RefreshRetry()`, the one set of retries every re-read and pre-read uses, on the node that took the write and on a peer: a failed read is retried, and a missing row memory holds no record for is read again with retries and then removed, while a missing row whose record memory holds was deleted and is removed at once (`livestore.RetryMissing`). Only a row that is never deleted (the client and framework settings) keeps its record when missing (`livestore.KeepMissing`), and so does a collection's load on a miss (`Collection.Load`): a row it does not find is not a delete, so a record another refresh published meanwhile stays. That load is a read on a miss, not a re-read of a write, so it passes `KeepMissing` alone, without `lib.RefreshRetry()`, and a miss does not wait. Manager reload methods take `...livestore.RefreshOption` so a test can pass shorter waits. Every `Reload*` returns only an error: a handler that answers with the row reads it itself after the reload. A layer that commits and then fails returns `lib.SavedNotAppliedError`, the only saved-but-not-loaded marker (`lib.IsSavedNotApplied`), and the handler answers `handlers.SendReloadFailure(ctx, "<X> created")`: one sentence, with no error text or ID, and the code `saved_not_applied` (`handlers.SavedNotAppliedCode`), which the UI's base query shows as "saved, not applied yet" (`isSavedNotApplied` in `ui/lib/store/apis/baseApi.ts`) while the mutation's tags refetch. A committed write is never rolled back because only its re-read failed; it keeps the row and answers that 500. A row a reload reads before its refresh is read with the same retries: `lib.ReadDBRowWithRetries` takes the reload's options (`lib.RefreshRetry()` when none are given), and since it cannot know what memory holds, it waits for any row it does not find before reporting it missing. So is a row a handler reads back after its write to answer; a read-back that still fails is answered through `sendReadBackFailure`: a row no longer found, or stored in a form this version cannot read, gets the answer the route gives that read (404, 409), and any other failure the same 500. The skill and plugin saves read back with the same retries and keep their own answer when the read still fails. An owner's update refreshes the owner alone: the records it owns (`ChildOf`, `ChildIDsOf`: its budgets, rate limits, scoped model configs, discovery bindings) are re-read with it, and one its read no longer returns is read by ID and dropped once its row is gone, so the update lists nothing it deleted. Steps that follow the commit (a usage reset, a calendar adoption, a pricing reload) answer the same 500 when they fail. A step after the commit that is not memory following the write, such as a further write of its own (a client update's virtual key MCP configs), answers its own 500 naming what failed, not `handlers.SendReloadFailure`. A write whose answer carries a value shown once (a rotated key, a webhook signing secret) answers 2xx with the value and `loaded: false` instead, so the value is not lost; a bulk rotation answers `loaded` as a map from each rotated key's ID to whether memory followed it; the UI shows the value with a warning that it is not applied yet, in place of the success toast, and tests `loaded === false` (each key's entry for a bulk rotation), so an answer without `loaded` reads as applied. A create of an MCP client, relay or agent whose name is taken writes nothing and answers 409, also when another create takes the name after the check, which no lock in one process prevents since every node writes the same database: the store maps the insert's unique violation to its taken-name error through `parseGormError` (`CreateMCPClientConfig`, `CreateRelay`, `CreateAgentRegistration`). A re-read takes the whole row, so a path that re-reads a record for one part of it (a model router's targets or routing, a key's model discovery status) compares it with the record memory held before and applies whatever else changed to the runtime too (`serveMissedModelRouterEdit`, `updateKeyStatus`): from then on the record shows that edit as followed, so no later reload would apply it. A path that needs only what belongs to a record (the per-user discoveries on an MCP client) re-reads those and leaves the record to its own reload.
  3. **Never write configuration to the database from live-store contents**: a partial update merges onto a database read of the row, not onto the live record. A merge the store method does itself reads the row inside its own transaction (`UpdateWebhookEndpoint` keeps masked header values and the config hash from the row it locks, `ModelCatalog.SaveDatasheetOverride` takes the stored spelling and config hash in its upsert's transaction); a handler that merges reads the row first (`updateMCPClient`, `updateConfig`). That covers every value the write takes from the row: a field the request omits, a masked or redacted value sent back, a stored field carried over (a config hash), and the state a rollback writes back. A missing row merges onto the defaults (`lib.DefaultClientConfig`), never onto memory. The live record may still gate a request or be compared with the running client (`updateMCPClient` compares per-call connection, per-user discovery and the headers, TLS settings and credentials it dials with, to decide whether to redial), but never feeds the write. Memory follows only after the commit (rule 2): nothing changes memory or announces the change to other processes before the database write commits, so a refused or failed write leaves memory and every peer as they were. A feature flag toggle is checked with `featureflags.Store.Validate`, written with `UpsertFeatureFlag`, and only then loaded with `ReloadFeatureFlag`, which reads the row back. State the process owns (usage, last reset, reset epochs, discovery status) is exempt.

  Only an explicit delete removes a record without reading it. A reload or reconcile that lists rows itself and finds a held record missing from that list passes it to `Refresh` as a plain ref, which re-reads it, instead of removing it, since the list may be older than the record. `RefreshKind` lists and publishes under every record lock, so its listing is never older than a record memory holds and its removals stand; it is meant for small kinds whose change messages name no row.

  A change applied on behalf of another process follows the same rules with the same `lib.RefreshRetry()`. Every write path that re-reads (a collection's rows, or the records naming a deleted entity) needs a test where that re-read fails, showing which of these outcomes it gives.

- **Config store writes go through GORM**: a run-time write to a config table is a GORM create, save, update, delete, upsert or association call (`Model` or `Table` with `Where`, then `UpdateColumn` or `Delete`; a join table without a model is `Table(name).Where(...).Delete(...)`), never a raw `Exec` or `Raw` statement, so the callbacks registered on the config store pools (the vault callbacks, and any a build adds through `storehooks.RegisterPoolOpened`) see every write. The governance store's batched PostgreSQL `UPDATE ... FROM (VALUES ...)` statements (the usage dump and the rate limit reset), which set only usage, reset and override bookkeeping (counters, reset boundaries and epochs, override cycles), are the one raw write. Migrations run on their own pool and are outside this rule, and so is the SQLite store's cleanup of duplicate and null keys (`removeDuplicateKeysAndNullKeys`), a migration step it runs at open on the config pool before its migrations.
- **Grants are immutable**: what a source grants (a `schemas.Permit` and the provider, MCP, agent and relay lists it carries, down to each entry's models, keys, tools, routes and weight) is never changed once built, as a live-store record is never changed once published. The view a key's grants resolve to (`permitView`, `plugins/governance/permitview.go`) is cached and replaced whole when its source changes, and `grant.NewPermit` and the permit's getters share its lists rather than copy them, so a write through one changes what every request on that grant may reach. Code that needs a different list builds its own. Everything a permit grants comes in as an option, one per kind (`WithProviderPermits`, `WithAllowAllProviders`, `WithMCPPermits`, `WithAgentPermits`, `WithRelayPermits`). `TestAccess_VerdictsCopyNothing` and `TestAccess_QuestionsLeaveTheGrantUnchanged` (`framework/grant/access_test.go`) fail when a verdict copies the grant or a question writes to it.
- **Every relation is a link**: a record that names another kind's record (a foreign key, a name, a scope ID) declares it on its kind's registration, and memory follows the database through that link, never through a list a write gathers of the rows it touched. `ChildOf` or `ChildIDsOf` is for a record the parent owns or holds a field of: the parent's refresh re-reads it. `References`, `GrantReferences` (for a record that holds a grant set) or `ReferencesByIndex` (through an index the kind already has) is for a record that only names its target, when re-reading every such record on each edit of the target would cost more than it gives: only the target's removal follows it. A part of a record that other records name and an edit can drop (a relay's routes, which grants list by ID) is a child kind of its own (`KindRelayRoute`): the edit's refresh drops the part's record, and its link re-reads the records that named it. Either way a removal removes the records naming the target (`Cascade`) or re-reads them (`SetNull`), and a refresh that read a record naming one removed meanwhile reads it again before it publishes. A build that registers kinds of its own links the kinds `New` registers to them through `KindOptions`. `TestEveryReferenceIsALink` (`framework/livestore/registry`) walks the config database's foreign keys and the reference columns that have none (`unkeyedReferences`), and fails on a reference of a held row with no link between the two kinds, and on a collection kind with no table in `heldTables`; a reference that needs no link (the database keeps the rows naming a deleted target, or the target is not held) goes in `unlinkedReferences` with why. The live-store skill's section 2 (`.claude/skills/live-store/SKILL.md`) says which link to pick. A grant never blocks the delete of what it names: it goes in the delete's transaction, through a cascading foreign key or the store delete, which takes the caller's transaction so a build with grant tables of its own removes theirs in it (`DeleteProvider`, `DeleteProviderKey`, `DeleteMCPClientConfig`).

  **Caller-keyed caches follow their caller.** A cache or table that holds something for a caller (keyed by a user or a virtual key, or by a token issued to one) is cleared on every path whose write removes its owner or changes the owner's own record (an update, a rotation, a delete), in every process that applies the change, whatever its TTL or per-request checks. An entry that only names the credential an issued token or ticket stands for (a realtime client secret, a WebSocket ticket) is not one: the credential is checked on every use, so the entry stays until it expires and a removed credential is still refused by name. A record a link re-reads keeps its caller's caches: they hold what was read or verified for the caller, which a change to another record leaves as it was, and each request checks access against the record. The eviction is deferred so it runs on every exit, a failed read or refresh included, and never waits behind a step that can fail. A store keyed by something other than its caller files its entries under labels, `livestore.WithLabels` on a table or `livestore.WithCacheLabels` on a cache (a label is a plain string): `Table.DeleteByLabel` and `Cache.EvictByLabel` clear the entries filed under one label, and `Store.DeleteByLabel` clears it from every labeled table and cache at once. What a store holds for a caller is labeled `registry.CallerLabel(mode, identity)`, so the server's caller drop clears all of it (its MCP OAuth tokens, Cross App Access grants and header credentials included) with one `Store.DeleteByLabel`, and `EvictCallerCaches` also re-reads the caller's discoveries. Each such store carries a `// caller-keyed: <store>` comment right above its `NewTable` or `NewCache` call and a row in a `callerkeyedcaches_test.go` (`TestCallerKeyedCachesFollowEveryRemoval` in `transports/bifrost-http/server`, one row per store and path, failure paths included). `TestRepositoryKeepsCallerKeyedStoresInTheContract` (`tests/lint/callerkeyed`, a package of the `tests/lint` module; run every lint with `cd tests/lint && GOWORK=off go test -count=1 ./...`) fails on a labeled table or cache without that comment and on a marked store no contract file names. It sees the labels passed in the `NewTable` or `NewCache` call, directly or through a variable the same function assigns, so a labeled store's options are built there, not in a package-level variable or a helper, which it cannot follow.

- **Handlers do the database work, managers make memory follow**: the handler does every database write, transaction and row read a request needs, then makes one call to its manager with the IDs it wrote or deleted. The manager refreshes or removes live-store records, starts or stops the runtime and updates node state. A handler may read the live store. Every manager method and hook a write triggers returns its error: a request answers it (`handlers.SendReloadFailure` after a create or update), and a background caller logs it.
  - **Naming**: a handler receives its server through one `<Domain>Manager` interface per handler domain (`ProviderManager`, `MCPManager`, `GovernanceManager`, ...), held in a field named `manager`; `server.Managers` embeds them all. A second domain's manager keeps its domain name (`governanceManager` on the MCP handler). A core or framework runtime the handler drives keeps its own type name and sits in a field named `runtime` (`agent.Manager`); a runtime `bifrost.Init` builds (relays) is reached through the handler's manager (`RelayManager.ValidateRelay`, `ServeRelay`), which calls the client's relay methods, so the handler holds neither the client nor the runtime. A read-only helper keeps a role name (`AccessResolver`, `RedactedKeysResolver`, `MCPToolExecutor`).
  - **Method names**: a manager method a handler calls after its write is named for the memory step it takes: `Reload<X>` brings a created or updated record into memory (a settings singleton: `Reload<X>Config`, never `...FromConfigStore`), `Remove<X>` drops a deleted one, and `Evict<X>` drops what a cache holds. A removal is its own method, never a bool on the reload, and a reload tells a create from an update by whether memory held the record before the call (`ReloadProvider`, `ReloadProviderKey`), never by a flag the handler passes. A method that reads or checks is named for that (`Get`, `List`, `Is`, `Validate`, `Verify`, `Resolve`, ...). The check sees only interfaces named `...Manager`, so a handler reaches its server's memory steps through one.
  - **Exceptions**: a change applied on behalf of another process (no handler runs, so it reads through the manager and never writes), config.json loaders (they run before handlers exist), a kind with no live-store collection (its manager re-reads it), node-owned state and background jobs, stores that own their table and cache, and request-path telemetry.
  - **The agent runtime reads its configuration through the account**: the agent runtime holds no config store. `bifrost.Init` builds it from `BifrostConfig.AgentConfig` (`schemas.AgentsConfig`: the push store, the card auth policy, the external URL, raw capture and private allowlist it reads on every use, and the gRPC endpoint it advertises), with the client's tracer and plugin pipeline; since its push relay starts with it, the server builds its tracer before `Init` and passes it as `BifrostConfig.Tracer`. The transport reaches the runtime only through the `Bifrost` agent methods (`ValidateAgent`, `InspectAgent`, `ReloadAgentRegistration`, `RemoveAgentRegistration`, the `AgentCardHandler`, `AgentRESTHandler`, `AgentProtocolHandler` and `AgentRequestHandler` bindings, `AcceptAgentPushCallback` and the stored push config reads and delete); the agent gateway handler and the gRPC binding call them through their `AgentManager`, which the server implements, and hold no runtime. It builds each agent from `schemas.Account` (`GetConfiguredAgents`, `GetConfigForAgent`), which the transport serves from the live store's agent records, keeps the registration the account returns as given (never a copy, never edited in place), and rebuilds an agent only when its manager says the record changed (`Bifrost.ReloadAgentRegistration`, which retires an agent the account no longer serves). A registration has one validator, `agent.ValidateRegistration`, which reads it and changes nothing: the agent handler builds the registration a write stores from its body (an update puts the stored credentials back in place of masked placeholders with `AgentRegistration.MergeRedacted`) and checks it with `AgentManager.ValidateAgent` (the validator, then what only the node taking the write can check: its credential references resolve and an enabled agent's upstream answers) before it writes the rows, config.json checks each declaration with it, and the runtime runs it again on the registration the account serves before it builds the agent, so a registration that fails keeps the previous runtime serving and its error is returned (boot leaves it out and logs it). Then the handler calls `AgentManager.ReloadAgentRegistration`, which refreshes the record and only then rebuilds the runtime, or `RemoveAgentRegistration` after a delete. A failed re-read of the registration leaves both the record and the runtime as they were; a delete drops the record and retires the runtime whatever the re-read of a key that granted the agent returns, and that failure is returned as saved but not loaded. Push configurations and deliveries are state the runtime owns and go through `schemas.AgentPushStore`.
  - **Constructors**: every `New...Handler` in `transports/bifrost-http/handlers` returns `(handler, error)` and refuses a missing required dependency (its manager, a second domain's manager such as `governanceManager`, its store, config or client, and any field of one its routes need in every mode, such as `config.LiveStore`, the OAuth provider or the per-user discovery store; settings read through the `lib.Config` accessors always answer, and a handler that reads the client settings singleton refuses a live store without them, with `livestore.ErrNoClientSettings`) with `handlers.MissingDependency(handler, param)`, which wraps `handlers.ErrMissingDependency` and names both. The server builds each handler with `server.CreateHandler`, creating, wiring and registering it in one block: `if h, ok := CreateHandler(handlers.NewXHandler(...)); ok { s.x = h; h.RegisterRoutes(...) }`. It logs a constructor error as it happens (`handler not created, its routes are not registered: ...`), so a failed handler's routes are not registered and boot goes on; whatever uses the handler afterwards checks for it. A handler other code reaches before its routes exist is built where that code first needs it and its routes are registered later, with a comment saying why: the WebSocket hub before the broadcasters that write to it. Every other handler is built and registered in one boot step: one whose routes take more than one middleware chain is built once all of them exist (`RegisterAgentGatewayRoutes`), and a manager a handler serves (agents, relays) is built early on its own. Any constructor error, a runtime one (a live-store table, the first MCP sync) included, is handled this way: no handler fails boot. Handler methods and their helpers hold no nil check on a required dependency: the constructor guarantees it. A dependency absent in some modes (the config store without a database, the logs store, the temp-token service, a resolver a build may not register) stays optional: the constructor accepts nil, its godoc says so, and the method keeps its nil check. A constructor takes no parameter it only stores: a field no handler method reads goes with its parameter. A test builds a handler with its constructor, or as a literal that sets every field the methods it calls read. `TestRepositoryHandlerConstructorsReturnAnError` (`tests/lint/managersplit`) fails on a constructor without an error result, `TestRepositoryHandlerMethodsHoldNoNilCheckOnARequiredDependency` on a method comparing to nil a field its constructor refuses when nil (an inline `if x == nil { return ... }` in the constructor; checks through a helper or a local alias are left to review), and `TestRepositoryHandlerConstructorsStoreNoUnreadDependency` on a field a constructor fills from a parameter and no method reads.

  - **No crossing through `lib.Config`**: a handler never reaches memory through a configuration method. A provider or key write is the handler's row write (`ConfigStore.AddProvider`, `UpdateProvider`, `CreateProviderKey`, `UpdateProviderKey`, `DeleteProviderKey`) followed by one manager call that re-reads the record once and rebuilds the provider's instance (`ReloadProvider`, `ReloadProviderKey`, `RemoveProviderKey`, each also re-arming the complexity classifier); pricing attributes are the handler's transaction, then `ReloadPricing`; an MCP client write is the handler's row write followed by `MCPManager.ReloadMCPClient`, which re-reads the record and has the runtime connect, edit or remove the client from it, and an edit to the headers, TLS settings or credentials a held client dials with then calls `MCPManager.ReloadMCPClientCredentials`, which redials a client that holds a connection with them and refreshes the tool list of a shared client running per call, which has no connection to replace. A change applied on behalf of another process calls the same manager method, so memory and the runtime follow it the same way.

  `TestRepositoryKeepsHandlersAndManagersApart` (`tests/lint/managersplit`, a package of the `tests/lint` module; run every lint with `cd tests/lint && GOWORK=off go test -count=1 ./...`) fails on a handler that calls `LiveStore.Refresh` or `RefreshKind`, directly or through a `lib.Config` method that does, on a manager method that writes the config store, directly or through a `lib.Config` method that does, and on a `<Domain>Manager` method named for no memory step (`managerverb`) or taking a bool (`managerflag`); when one genuinely cannot move, ask the owner to approve adding it to `tests/lint/managersplit/allowlist.txt` with its group and reason (a read, an action the request asks for such as a reconnect or a model listing, a runtime binding, a usage write after its owner's reload, or a bool that is a value the method checks).

- **Limit owners behave alike**: every owner of budgets and rate limits (any holder a build adds through `registry.LimitOwner`) takes the same steps, so a behaviour reaches every owner or names the owner it skips and why. The deployment's model and provider limits, a key's, and the own limit of a team or a customer are limits with windows, whose switch and reset the save itself decides ("The deployment's and a key's limits are limits with windows", "An owner's own limit is a limit with windows"); the overlay below reaches them too.
  1. **One adoption step.** A write that switches calendar alignment on moves the open windows of the owner's limits onto the calendar grid, keeping their usage, before the refresh brings the limits in aligned: the owner's reload reads its row (a key also its tiers) and adopts what memory holds unaligned (`adoptCalendarBeforeRefresh` in `server/server.go`), and the governance store adopts the rest as the aligned records arrive, for every record whose holder `registry.SameBudgetHolder` or `registry.SameRateLimitHolder` calls unchanged, a build's own holders included. A window whose duration the same write changed is moved on its previous duration's grid first and onto the new one's when that boundary is later; a window never moves back, so its next reset is the new duration's next boundary either way. A calendar switch reaches every tier the owner holds, in both directions, as a flag written on each tier in the write's transaction that touches no budget row, so the write itself resets no usage; after a switch off, a window already past its rolling reset resets at the next sweep, on a tier as on the owner's own limits.
  2. **One overlay.** A reload returns only an error; a handler that answers with the owner reads its row itself after the reload. A write's response that shows a limit gives it live usage through its manager's `OverlayLiveUsage` (the server's, which runs the governance store's `OverlayLiveUsage`), once the reload and its follow-ups (a usage reset, a calendar adoption) ran, so a write that resets usage answers the figure the reset left: the usage the store counts (a store that also counts usage outside itself adds that), last resets, reset epochs and re-derived override cycles. No write computes a limit's usage for its response any other way.
  3. **Baselines and reset epochs.** A config write keeps a limit's usage, last reset and reset epochs; a calendar adoption moves no epoch; an operator reset clears the usage of the budgets it names and keeps their boundary and reset epoch, which only a window reset moves.

  `TestEveryLimitOwnerTakesTheCalendarSwitchOnEveryTier` and `TestEveryLimitResponseCarriesLiveUsage` (`transports/bifrost-http/server/limitownercontract_test.go`) hold one row per owner and one per write route that shows a limit; a new owner or route adds its row, or an entry in `limitOwnerSkips` with its reason.

- **Limits are stored as limits and windows**: a limit is a `governance_limits` row (`tables.TableLimit`), at most one per place (an owner's scope and scope ID, a provider or none, a model or `*`; the `idx_limit_place` index), and its calendar and cached-read switches hold for every window it has. Its caps are its windows (`governance_limit_windows`, `tables.TableLimitWindow`), at most one per reset period, each capping cost, tokens or requests: the window's `BeforeSave` refuses one the gateway cannot enforce, and `tables.LimitConfig.Validate` checks a body's windows by the same rules. A window keeps its ID when an edit changes its period, so whatever names it follows; a window with no saved ID to keep takes `tables.DerivedWindowID`, which SQL derives the same way (`md5('w/' || limit_id || '/' || period)::uuid::text`). Counters (`governance_limit_counters`) and overrides (`governance_limit_overrides`) are keyed by the window and the consumer, two columns (`consumer_type`, `consumer_id`), both empty for the limit's owner and never joined into one string. No foreign key follows the consumer, whose type decides the table it names, and the counters have no foreign key at all, on purpose: a window can have a counter per consumer, so its removal does not delete them in its transaction, and the counters of a window that is gone are cleaned in batches. In memory the governance store holds one counter per window and consumer (`CounterKey`, `CounterState` in `plugins/governance/limitcounter.go`), made by the first charge: a missing counter is zero usage in the current period, never an error. `periodOver` alone decides whether a period has ended, for the check, the charge and the reset sweep alike, by the rules budgets and rate limits reset by; `TestWindowsCountAsBudgetsAndRateLimitsDo` runs both engines side by side, so a change to one that the other does not make fails there. The counters a request was charged to are recorded as `schemas.LimitRefs` (`BifrostContextKeyGovernanceLimitRefs`, then the `limit_refs` column of the log tables and `batch_jobs`), and an async job's settlement charges exactly the ones its start call named, each once: a new path that charges limits records them with `recordLimitRefs`. Counters are loaded when the governance store is built, which fails when they cannot be read, and saved by `GetLimitCounterDumper` in one guarded upsert per batch: a row is written over only by the same or a later period and the same or a later clear. The upsert locks every row it is given, so `changedCounters` first reads the batch without a lock and leaves out the rows that already hold what the save would write: a column a save updates is compared there too, instants to the microsecond. The save and the clean-ups take rows in the order of `compareCounterKeys`, so two of them wait for each other instead of deadlocking; a new writer of these rows does the same. A build that shares a limit among consumers says per limit and window since when a consumer counts there and which caps hold for it (`SetConsumerTerms`): the window's, or its own in all three units (`ConsumerCaps`), where a unit without a cap says so (`NoCostCap`, `NoTokenCap`, `NoRequestCap`), since one left out is a cap of 0. A consumer without terms on a window is neither refused nor counted there, so a wrong answer of none lets it through: a new kind of consumer has a test that sees it refused. `LimitUse` returns the window with a consumer's own caps in a copy. The cost cap a check compares is `costCap`: the consumer's cap plus an active override, worked out from the override's grant and never from a stored remaining count. The owner's override is on the window's record; a consumer's is a `KindLimitOverride` record. `CleanUpLimitCounters` drops the counters of removed windows. `governance_limit_v2_rows` keeps what a downgrade cannot work out from the other tables; no kind or cache holds it in memory. `ConvertV2Limits` (`framework/configstore/limitsmigration.go`) makes a scope's limits from its budgets, rate limits and model configs (a team's or customer's are on its own row alone, and model configs of these two scopes are counted and left out); scopes are converted in the order of `LimitPlace.Compare`, by which the first owner of a shared rate limit keeps it. `ConvertV2LimitsOf` does the same for owners whose tables only its caller knows, described in `V2LimitOwners`: the caller reads their rows and writes what else becomes rows of those limits in `Finish`, in the same transaction, and never copies the conversion. It only reads those rows, writes with hooks off so that no stored value stops an upgrade, and gives each window the usage and period its rows would have at the next request (`TestConvertedLimitsAnswerAsTheirBudgetsAndRateLimitsDid` asks both engines); the old rows have no part in a request once their scope is converted. The live store holds every limit as a `KindLimit` record, the row with its windows, each holding its reset period's length as the loader parsed it (`registry.LimitWindow.ParsedResetPeriod`); a window whose stored value does not decode fails the read naming its limit. A read finds the limits of an owner by `COALESCE(scope_id, '')`, as the index of the place has it: by the bare column the database goes through every limit of the scope. A condition over the rows of all keys, users or limits is a correlated `EXISTS` or `NOT EXISTS`, never `NOT IN (subquery)`, nor an `IN (subquery)` beside an `OR`: Postgres goes through such a list again for every row once it outgrows its work memory (`TestLeavingOutKeptRowsReadsThemOnce`).
- **The deployment's and a key's limits are limits with windows**: a model limit and a provider's limit are `governance_limits` rows of scope `global`, the provider's the one on every model of it, and a key's are rows of scope `virtual_key`: one on everything it does, one per provider and one per model. So a provider record, a key record and a key's provider configs have no limits, and a refusal names the deployment's as `model_config` and a key's as `vk_model_config`. `configstore.ModelConfigsAreLimits` is the list of model config scopes kept this way, which a build adds a scope of its own to with `RegisterLimitModelConfigScope` (its own migrations, which run in the `ConfigStoreReadyHook` before config.json is applied, convert the scope first), or with `RegisterModelConfigOwner` when the scope's owners have limits of their own too: what such an owner allows on every model is its own limit and no model config (`LimitIsModelConfig`), so the model config routes neither show nor set it. A model config of a scope on the list is only the shape the API and config.json have: `tables.V2FromLimit` (`configstore.ModelConfigFromLimit`, `ModelConfigsFromLimits`) shows a limit as budgets and a rate limit, and `tables.LimitConfig.EditV2` turns an edit in that shape into the limit it asks for. A budget's ID is its window's, and a model config's and its rate limit's are the limit's; nothing else translates between the two. That shape has one token and one request period, so an edit leaves a cap on a longer one as it is while the rate limit it sends caps that kind. A key keeps its calendar switch on its own row (`governance_virtual_keys.calendar_aligned`), also without a limit: a new limit of the key takes it, and a change of the switch reaches every limit the key has. Writes go through `configstore.SaveModelConfigLimit`, which locks the limit and applies the edit to it as it is then; a limit left without a cap is deleted, and one asked for without a cap is not made. A caller's row visibility (a `QueryScope` on the model config table) narrows them through `configstore.VisibleLimits`: every read that answers a caller passes it. The config.json sync works on the limits of every scope in the list: what the file has of their budgets and rate limits is applied to them, and of a scope config.json cannot declare (`fileManagedModelConfigScope`) it refuses a new or changed model config and removes nothing but a budget that a file which decides gives to another owner. An entry that only names another owner for a budget did not change, so unless `source_of_truth` is config.json the budget stays on its limit. A model config the file gives another scope or owner leaves nothing at its old place: its limit goes along with what it used, and out of a scope config.json cannot declare its caps and usage go to a new limit. The rows a limit was made from outlive their owner, so the relations to them carry `constraint:-` and no migration step makes their foreign keys again.
  1. **Counters before the limit.** A window a save made can begin with usage, so `ReloadModelConfig` loads the saved counters of the windows memory does not hold yet (`loadLimitUsage`) before the refresh that brings them in, on the node that wrote them and on a peer, and a failed read keeps the previous record. Never those of a window memory holds: a saved counter holds every node's usage, so it would count twice beside what the other nodes report. A token or request cap that moved to such a window brings what memory counted for it (`MoveLimitUsage`).
  2. **Usage in an answer** comes from the counters: `OverlayLiveUsage` reaches these limits through `OverlayLimitUsage`, which a store that also counts usage outside itself gives that usage.
  3. **The rows a limit was made from stay as they were** and nothing writes, lists, loads or charges them. A read of budgets, rate limits or model configs leaves them out with `WithoutKeptBudgets`, `WithoutKeptRateLimits` and `WithoutKeptModelConfigs`, an owner's preloads included. A rate limit another owner named too went to the deployment's limit, so that owner is read without one. A build whose limits were made from rows of its own tables, or from model configs of a scope that is no longer listed as one, names them with `RegisterKeptLimits` and the step that made the limits, and the same filters and `ReleaseKeptLimits` then cover them (a table whose rows do nothing but tie a rate limit to an owner goes in `RateLimitLinks`, since such a row is deleted rather than cleared); a budget that names another owner in a column of its own stays that owner's. Which of them a database keeps is read once per pool the config store opens (`FollowKeptLimits`), so a read asks nothing more, and a test on a handle it opened itself calls that function after the migrations. The tests are `TestKeptRowsAreInNoList`, `TestRowsABuildKeepsAreInNoList` and `TestATeamAndACustomerLoseARateLimitTheyShareWithAModel` (`framework/configstore`).
- **An owner's own limit is a limit with windows**: a team or a customer has at most one limit, on every provider and model (scope `team` or `customer`, the owner's ID as the scope ID). `configstore.OwnerLimitIsStored` says which owners are kept this way; a build with owners of its own adds them with `configstore.RegisterLimitOwner`, before the store is read, and the rules below hold for them too. The API and config.json keep their shape, the owner's row with `budgets`, `rate_limit` and `calendar_aligned`, by the same translation as the deployment's limits: a budget's ID is its window's and the rate limit's is the limit's.
  1. **The record has no limit.** The live record of the owner names no budget or rate limit; its limit is a `KindLimit` record, a child of the owner (`registry.LimitScope`), so the owner's refresh re-reads it and its removal drops it. The database read that answers the API fills the shape in from the limit (`ShowTeamLimits`, `ShowCustomerLimits`; `ShownOwnerLimits` for a build's own owner), and the governance store's usage overlay finds the counters by the shown IDs.
  2. **The calendar switch is the owner's**, a column of its row, also while it has no limit. A new limit takes it and a change of it is written to the limit in the same transaction (`SaveOwnerV2Limit`), which locks the owner's row first.
  3. **An edit in the old shape** is a `configstore.OwnerLimitEdit` (a handler makes it with `handlers.OwnerLimitEdit`): a list or a rate limit left out keeps what is stored, and an empty one clears it. The owner's reload loads the limit's saved counters before the refresh (`LoadScopeUsage`), as for a model's limit, and the delete of the owner calls `DeleteOwnerLimits`.
  4. **The rows it was made from** stay as in rule 3 of the deployment's limits: nothing writes the old columns of the owner (`rate_limit_id`), and the budgets naming it are read by no list.
- **An owner's limits are saved together, in place**: `configstore.SaveOwnerLimits` makes an owner's limits the given ones in the transaction of the owner's write, with the owner's row locked by the caller. A window is matched by its ID, then by its period, and one that stays keeps its ID, creation time and last reset, so counters follow it through any edit; never delete and insert limits to save them. `configstore.SaveLimit` saves one limit by the same rules and leaves the owner's others alone: it is for a limit edited on its own and for the global scope, which has no owner row to lock. It makes a limit when given no ID and otherwise saves the one named, at another place too; a place already taken is `ErrLimitPlaceTaken`, decided by the unique index and never only by a read before the write. What a save does to usage is said per limit, on `PlacedLimit`: `ResetUsage` clears the windows that stay, and `NewWindowTakesShorterCost` saves a counter for a new cost window holding the cost of the closest shorter one (keys, model limits, providers and customers; a team's new window starts at zero). Always on, for every owner: a token or request cap that is the limit's only one of its kind before and after a save, and moves to another window, takes the owner's usage of it along unless a whole period of that window has passed since the old one's began. A window that was there keeps its own count of the kind when that is higher, and one whose period the save made shorter and that is over counts the usage in the period open now. Memory moves what it counted itself (`GovernanceStore.MoveLimitUsage`, before the refresh), each node its own usage and the `LastDBUsage` all hold alike: the saved row lacks what was used since the last save of the counters, and a node that has not heard of the save yet can write its old count over it (`TestAMovedCapCountsOnInMemory`). Usage a window takes over is saved with when it began to count, the earliest of what it takes, as the counter's `UsageResetAt`, and with the v2 rows its older requests name, so a rebuild from the request logs finds it: `TableLimitWindow.CountsSince` says from when to read, which for a window made inside a calendar period that took nothing over is its creation. A save writes no counter of a consumer, since it does no work per consumer. A build whose consumers take what they used of a moved cap along names them to `MoveLimitUsage`, which moves it in memory for each that has the cap, and the next save of the counters stores it. Only a caller whose limits have IDs of their own makes a limit or window under a given ID (`PlacedLimit.NewID`, `NewWindowsTakeTheirIDs`); an ID that exists is `ErrLimitIDTaken`, so new rows are inserted and never saved over. Turning calendar alignment on or off writes no counter, since a limit can have one per consumer: the save writes when it was turned on, and each window's reset period until then, on the windows (`calendar_aligned_at`, `aligned_from_period`, both cleared when it is turned off), and whoever reads a counter's period start applies `TableLimitWindow.CarriedPeriod`, as `counterAt` does for the engine, so a period open at the switch keeps its usage on every node and across a restart (`TestACalendarSwitchCarriesTheOpenPeriodOver`). A period change ends every override on the window, permanent ones included, and so does taking its cost cap away; any other edit keeps them. A new window is saved with no last reset, so a request already running when it was added counts on it, unless the save clears usage (then it is cleared now) or a Reset Usage had cleared the window whose cap it takes (then it keeps that time): that is what tells a node that has not heard of the reset to leave its old usage behind, never a saved row that is zero, which can also be one that was not saved yet (`TestAMovedCapTakesUsageItsSavedRowLacks`). Nothing ties a limit to its owner with a foreign key, so an owner's delete calls `DeleteOwnerLimits`. An owner's raised cap is read with its window; a consumer's is a `KindLimitOverride` record, a child of the limit, so raising one consumer's cap refreshes one record. A build whose records are the consumers makes the kind their child too (`KindOptions` with `LimitConsumer`), so a consumer's refresh re-reads its raised caps and its removal drops them, and one whose kind owns limits declares its scope with `LimitScope`. A consumer that starts with saved usage, or a new window that does, has it loaded with `LoadLimitCounters` on every node before it is published; nodes read the row at different times, which `CounterState.LoadedAt` lets a build that shares usage between nodes account for. An owner whose limits are a `LimitConfig` refuses the fields they replaced with `RefuseV2LimitFields` when it is decoded, never ignoring them. `OwnerLimitsFor` finds the limits covering a request and shares its walk (`eachPlaceFor`) with model configs, so a model's spelling, base model and key aliases match alike; do not write a second lookup. A settled batch charges the limits naming its models through `CollectModelScopedLimits`, and leaves limits on every model to the create that was charged for them.
- **A request answers to one list of limits**: every limit has windows and can cap cost, tokens and requests at once, so every lookup of an owner's limits (`GlobalModelLimits`, `OwnerLimits`, `PermitModelLimits` and the rest of the `GovernanceStore` vocabulary) returns one `[]schemas.Limit`, `GatherLimits` appends them owner by owner in the order refusals report in, and the list settled on the grant (`ctx.Grant().Limits().Limits()`) is what is checked, named on the log row (`BifrostContextKeyGovernanceLimitRefs`) and charged. The order is the only thing that says which limit a refusal names: `CheckLimits` compares every token and request cap of the list before any cost cap and reports the first spent one, so a caller that reorders the list, checks its parts apart or drops an owner changes an answer. Which limits cover a (provider, model) pair is `eachPlaceFor`'s answer alone. The tests in `limitbehaviour_test.go` (`plugins/governance`) hold every place and the order of all of them; add a new place there.

- **Core runtimes read configuration through the account**: a core runtime (providers, MCP clients, relays and any new one) reads configuration only through `schemas.Account`, which the transport serves from the live store (`lib.BaseAccount`); it never reads or writes a config store. The one setting it takes otherwise is the inherited global proxy, which every outbound client shares and the relay runtime reads through `RelaysConfig.GlobalProxy` when it builds an endpoint. `bifrost.Init` builds the relay runtime from `BifrostConfig.RelayConfig` (with the global proxy and the job lookup), and the transport reaches it only through the `Bifrost` relay methods (`ValidateRelay`, `ReloadRelay`, `RemoveRelay`, `ReloadRelays`, `RelayNames`, `ServeRelay`, `PollRelayJob`), never a manager handed out of the client or an interface over it; the relay handlers call them through their `RelayManager`, which the server implements. The agent runtime is built and reached the same way (`BifrostConfig.AgentConfig`, the `Bifrost` agent methods, `AgentManager`; see the agent rule above). So is the MCP runtime: `bifrost.Init` builds it from `BifrostConfig.MCPConfig` (or on first use), the client holds it privately, and the transport reaches it only through the `Bifrost` MCP methods. `ReloadMCPClient` makes a client follow its record (connected when the runtime does not hold it, edited when it does, removed when the account no longer serves it) and `RemoveMCPClient` drops one. A client record has one validator, `mcp.ValidateClientConfig`: a create or update runs it on the record it is about to store and answers 400 when it refuses it, and the runtime runs it again before it adds or edits a client, so a refused record leaves a held client as it was. `VerifyMCPClient` checks a record the way a build connects it and keeps no connection (a `client_credentials` token it mints stays cached, and a held per-call client's negotiated protocol version is noted, as a connect does): an HTTP or SSE client is dialed with its own credential, initialized and listed, and a stdio client's command is looked up on `PATH` without being started. A client added from the account whose first connect fails is kept unstable with its connection checker retrying, as boot keeps one, so it comes up without another save. Core's own tests run a client over a manager they built through `core/internal/mcpattach`; nothing else hands the client a manager. Providers follow the same verbs: `ReloadProvider` builds a provider the account lists, rebuilds one it already runs and stops one the account no longer lists, and `RemoveProvider` stops one whatever the account serves; stopping a provider with no runtime state left answers nil, so no caller matches an error's text, and a retry finishes a removal that stopped halfway, returning the error of a cleanup that still fails. It keeps only handles built from a record (a compiled endpoint, an HTTP or SDK client, a connection, a worker pool), keyed by the record's identity, each holding the account's value exactly as returned: never a copy, never edited in place (a default it applies is read through a method such as `RelayConfig.AuthType`, not written into the value). It rebuilds a handle when its manager says the record changed: the handler checks a create or update against the runtime before its write (`RelayManager.ValidateRelay`) and never undoes the write afterwards, and the manager refreshes the record, then has the runtime rebuild from the account (`BifrostHTTPServer.ReloadRelay`, then `Bifrost.ReloadRelay`). A rebuild that fails keeps the handle built before (see "Runtimes behave alike" below). State the runtime owns (agent push configs and deliveries, session affinity, MCP credentials and discoveries) goes through a store of its own. `TestRepositoryKeepsHandlersAndManagersApart` also fails on an interface a `core/**` package declares with a store name (`Store`, or a name ending in `Store`) that `tests/lint/managersplit/allowlist.txt` does not list with its group and reason (`state` and what the runtime owns, for a store of runtime state).

- **Runtimes behave alike**: whatever a saved record builds on a node (a provider's instance, an MCP client's connection, a relay's endpoint, an agent's runtime, a model router's classifiers, a plugin's instance) follows a write one way, whatever its kind.
  1. **Core**: `Validate<X>` checks a record as a build would and keeps nothing; `Reload<X>` builds from the account, stops a runtime the account no longer serves, and on a failed build leaves the runtime built before serving and returns the error; `Remove<X>` serves an explicit delete.
  2. **Handler**: a create or update runs the kind's validator through its manager before the write (`RelayManager.ValidateRelay`, `AgentManager.ValidateAgent`, `PluginManager.ValidatePlugin`; a provider or model router runs its handler's checks, since building one to check it would start work a check must not; an MCP client's connection change, a create, an enable or an edit to what its connection is built from, is dialed through `MCPManager.VerifyMCPClient` and answers 422 when the dial fails, or 400 on a create the aws_sigv4 signer refuses: a message endpoint on another origin, a redirect), so a record it refuses writes nothing. A create, and an update that renames, checks that the name is free after the request's own field checks and before that validator or any other check that builds, fetches or dials (a relay's endpoint build, an agent's card fetch, a model router's classifier check, an MCP client's token request or dial, whose create checks its endpoint slug with the name; a plugin create already does), so a taken name answers 409 whatever the check would say; the write still refuses a name another create takes meanwhile. The check does not dial a client a build would not dial either: an OpenAPI or in-process client (nothing is dialed until a tool is called), a disabled client, one waiting for its admin step, and a per-user client whose callers bring their own credential (its admin step checks it). **A stdio MCP client is the one exception**: its server cannot be dialed without starting its process, and a check would start the process twice, so a stdio create, enable or connection edit is checked without starting it (the record validator, and its command looked up on PATH, 400 when it is not found) and started by the build; a start that fails is a failed build (point 4), and the client is kept with a connection checker retrying. A new kind that cannot be checked without starting what it builds is listed here with its reason and takes the same path. Once the write commits and its audit event is recorded, the handler never writes the config store again because its manager failed: no rollback, no restore of the previous row, no delete of the row it wrote.
  3. **Manager**: re-reads the row (a failure is the `lib.SavedNotAppliedError` of rule 2 above, and the record and the runtime stay as they were), then has the runtime build from the account. A delete removes the record, then has the runtime stop serving it. The two errors tell a server that wraps the manager (one that passes the change to other nodes) whether memory holds the change: it does unless the error carries a `lib.SavedNotAppliedError`, so the change is passed on whatever this node's build returned, and each node builds from its own memory.
  4. **A failed build** keeps the runtime built before (none when none was built yet) and is a `*lib.NotAppliedError`, which `lib.IsSavedNotApplied` reports: the route answers `handlers.SendReloadFailure`, the 500 `saved_not_applied`, and the row and the record stay, so the next write or reload builds it again. A `*lib.NotAppliedError` names the record whose runtime it left behind (`Kind`, `ID`): a rebuild of every record of a kind returns one per record that failed, joined (the global proxy's relay rebuild through `relay.SkippedError`), so a caller can tell which runtimes run on older settings.

  `TestAFailedBuildKeepsThePreviousRuntime` (`server/server_test.go`) pins the manager's side: a new kind adds a row to it. `TestRepositoryHandlersRollBackNothingAfterACommit` (`tests/lint/managersplit`) fails on a handler that writes the config store again in the branch of its manager's failure; a kind that cannot avoid one yet goes in its allowlist, with the owner's approval, as `queued`, with the change that will move it.

### Every change states its cost on the request flow

Bifrost's value is ~11µs of overhead at 5,000 RPS, so every change is evaluated for the memory allocations and processing time it adds to the end-to-end flow, not only for correctness. Before a PR is opened:

- **Measure, do not assert.** Code on the request path (handlers, plugins, providers, streaming, key selection, auth) ships with a `Benchmark*` in the existing `_test.go` file, run with `-benchmem`, and the PR body records allocs/op and ns/op before and after. A change that cannot be benchmarked states plainly why ("config load only", "runs once per provider rebuild").
- **The common case must not regress.** A feature that is off by default, or only applies to some keys/providers, adds zero allocations and at most a nil/empty check to requests that do not use it. Put the work behind that check, not in front of it.
- **Per-credential or per-stream state lives in a manager, not per request.** Caches keyed by credential or `RequestID` are built once and reused (see the token cache in `core/providers/utils/tokencache` and the streaming accumulator); the per-request cost is a map load, never a rebuild.
- **Name the memory that is retained.** Anything cached for longer than a request (tokens, connections, slots, buffers) states its bound in the PR body: what it is keyed by, how large an entry is, and when it is freed.

Reviewers treat a missing cost statement the same way as missing tests.

### BifrostContext — Custom Context

`BifrostContext` (`core/schemas/context.go`) is a custom `context.Context` with **thread-safe mutable values**. Unlike standard Go contexts, values can be set after creation:

```go
ctx := schemas.NewBifrostContext(parent, deadline)
ctx.SetValue(key, value)     // Thread-safe, uses RWMutex
ctx.WithValue(key, value)    // Chainable variant
```

**Reserved context keys** (set by Bifrost internals — DO NOT set manually):
- `BifrostContextKeySelectedKeyID/Name` — Set by governance plugin
- `BifrostContextKeyGovernance*` — Set by governance plugin
- `BifrostContextKeyNumberOfRetries`, `BifrostContextKeyFallbackIndex` — Set by retry/fallback logic
- `BifrostContextKeyStreamEndIndicator` — Set by streaming infrastructure
- `BifrostContextKeyTrace*`, `BifrostContextKeySpan*` — Set by tracing middleware

**User-settable keys** (plugins and handlers can set these):
- `BifrostContextKeyVirtualKey` (`x-bf-vk`) — Virtual key for governance
- `BifrostContextKeyAPIKeyName` (`x-bf-api-key`) — Explicit key selection by name
- `BifrostContextKeyAPIKeyID` (`x-bf-api-key-id`) — Explicit key selection by ID (takes priority over name)
- `BifrostContextKeyRequestID` — Request ID
- `BifrostContextKeyExtraHeaders` — Extra headers to forward to provider
- `BifrostContextKeyURLPath` — Custom URL path for provider
- `BifrostContextKeySkipKeySelection` — Skip key selection (pass empty key)
- `BifrostContextKeyUseRawRequestBody` — Send raw body directly to provider

**Gotcha**: `BlockRestrictedWrites()` silently drops writes to reserved keys. This prevents plugins from accidentally overwriting internal state.

**Hard rule — never store stream-sized data in `BifrostContext`.** Context holds small handles only: IDs, durations, booleans, interface pointers. Any per-request state that scales with stream content (chunk buffers, accumulated payloads, replay queues, large per-request slices/maps) must live in a top-level manager keyed by `RequestID`, not in `ctx`. Reference implementations:

- `framework/streaming.Accumulator` — owns a `sync.Map` of per-stream `StreamAccumulator` entries keyed by `RequestID`. Only `BifrostContextKeyAccumulatorID` (the ID string) is stored on the context; the chunk buffers live in the manager. The pause/resume gate (`gate.go`) extends the same per-stream entry with a state machine — again, **no buffer in ctx**.
- The `Tracer` interface (in ctx as a small pointer) is the access path for plugins/providers to reach managers without putting bulky data on the context itself.

When in doubt: if your new ctx key would hold a slice/map that grows with request content, route the storage through a manager and keep only the ID in ctx.

---

## Core Patterns

### Provider Implementation

There are **two categories** of providers:

**Category 1: Non-OpenAI-compatible** (Anthropic, Bedrock, Gemini, Cohere, HuggingFace, Replicate, ElevenLabs):
```
core/providers/<name>/
├── <name>.go              # Controller: constructor, interface methods, HTTP orchestration
├── <name>_test.go         # Tests
├── types.go               # ALL provider-specific structs (PascalCase prefixed with provider name)
├── utils.go               # Constants, base URLs, helpers (camelCase for unexported)
├── errors.go              # Error parsing: provider HTTP error → *schemas.BifrostError
├── chat.go                # Chat request/response converters
├── embedding.go           # Embedding converters (if supported)
├── images.go              # Image generation (if supported)
├── speech.go              # TTS/STT (if supported)
└── responses.go           # Responses API + streaming converters
```

**Category 2: OpenAI-compatible** (Groq, Cerebras, Ollama, Perplexity, OpenRouter, Parasail, Nebius, xAI, SGL):
```
core/providers/<name>/
├── <name>.go              # Minimal — constructor + delegates to openai.HandleOpenAI* functions
└── <name>_test.go         # Tests
```

**Converter function naming convention:**
- `To<ProviderName><Feature>Request()` — Bifrost schema → Provider API format
- `ToBifrost<Feature>Response()` — Provider API format → Bifrost schema
- These must be **pure transformation functions** — no HTTP calls, no logging, no side effects

**Provider constructor pattern:**
```go
func NewProvider(config schemas.ProviderConfig) (*Provider, error) {
    // Validate config, set up fasthttp.Client with connection pooling
    client := &fasthttp.Client{
        MaxConnsPerHost:     config.NetworkConfig.MaxConnsPerHost, // configurable, default 5000
        MaxIdleConnDuration: 30 * time.Second,
    }
    // After ConfigureProxy/ConfigureDialer/ConfigureTLS, build a sibling client
    // for streaming. BuildStreamingClient zeros ReadTimeout/WriteTimeout/MaxConnDuration
    // so streams aren't killed by fasthttp's whole-response deadline; per-chunk idle
    // is enforced at the app layer via NewIdleTimeoutReader.
    streamingClient := providerUtils.BuildStreamingClient(client)
    return &Provider{client: client, streamingClient: streamingClient, ...}, nil
}
```

**Streaming vs unary client:** Every provider holds two clients — `client` for unary requests (`ReadTimeout=30s` bounds the whole response) and `streamingClient` for SSE / EventStream / chunked paths (`ReadTimeout=0`; the per-chunk `NewIdleTimeoutReader` is the only governor). Pass `provider.streamingClient` to every `Handle*Streaming` / `Handle*StreamRequest` helper and to direct `Do` calls inside `*Stream` methods. For new providers, apply the same pattern — missing the switch means streams get killed at 30s.

**Streamed and unary answers end alike:** a converter that builds an answer from neutral items shapes its end the same way in the stream and in the unary answer. An Anthropic-format answer leaves out the signature-only reasoning (`redacted_thinking`) that follows its text with nothing after it in both (`holdTrailingSignature` in the stream, the trailing flush of `ToAnthropicResponsesResponse`), and keeps thinking that ends an answer cut off while thinking. A change to one path's ending changes the other's, with a case for each.

**Note:** Bedrock uses `net/http` (not fasthttp) with HTTP/2 support. Its `http.Transport` is configured with `ForceAttemptHTTP2: true` and `MaxConnsPerHost` from `NetworkConfig` to allow multiple HTTP/2 connections when the server's per-connection stream limit (100 for AWS Bedrock) is reached. Use `providerUtils.BuildStreamingHTTPClient(client)` to derive the streaming variant — it shares the base `Transport` (safe for concurrent reuse) but clears `Client.Timeout`.

### The Provider Interface

`core/schemas/provider.go` defines the `Provider` interface with **30+ methods**. Every provider must implement all of them (returning "not supported" for unsupported operations). The interface covers:

- `ListModels`, `ChatCompletion`, `ChatCompletionStream`
- `Responses`, `ResponsesStream` (OpenAI Responses API)
- `TextCompletion`, `TextCompletionStream`
- `Embedding`, `Speech`, `SpeechStream`, `Transcription`, `TranscriptionStream`
- `ImageGeneration`, `ImageGenerationStream`, `ImageEdit`, `ImageEditStream`, `ImageVariation`
- `CountTokens`
- `Batch*` (Create, List, Retrieve, Cancel, Results)
- `File*` (Upload, List, Retrieve, Delete, Content)
- `Container*` and `ContainerFile*` (Create, List, Retrieve, Delete, Content)

**Streaming methods** receive a `PostHookRunner` callback and return `chan *BifrostStreamChunk`:
```go
ChatCompletionStream(ctx *BifrostContext, postHookRunner PostHookRunner, key Key, request *BifrostChatRequest) (chan *BifrostStreamChunk, *BifrostError)
```

### Error Handling

Each provider has `errors.go` with an `ErrorConverter` function:
```go
type ErrorConverter func(resp *fasthttp.Response, requestType schemas.RequestType, providerName schemas.ModelProvider, model string) *schemas.BifrostError
```

The shared utility `providerUtils.HandleProviderAPIError()` handles common HTTP error parsing. Provider-specific parsers add extra field mapping. Errors always carry metadata:
```go
bifrostErr.ExtraFields.Provider = providerName
bifrostErr.ExtraFields.ModelRequested = model
bifrostErr.ExtraFields.RequestType = requestType
```

### Plugin System

Four plugin interfaces exist:

| Interface | Hook Methods | When Called |
|-----------|-------------|------------|
| `LLMPlugin` | `PreLLMHook`, `PostLLMHook` | Every LLM request (SDK + HTTP) |
| `MCPPlugin` | `PreMCPHook`, `PostMCPHook` | Every MCP tool execution |
| `HTTPTransportPlugin` | `HTTPTransportPreHook`, `HTTPTransportPostHook`, `HTTPTransportStreamChunkHook` | HTTP gateway only (not Go SDK) |
| `ObservabilityPlugin` | `Inject(ctx, trace)` | Async, after response written to wire |

**Key plugin behaviors:**
- Plugin errors are **logged as warnings**, never returned to the caller
- Pre-hooks can **short-circuit** by returning `*LLMPluginShortCircuit` (cache hit, auth failure, rate limit)
- Post-hooks receive both response and error — either can be nil. Plugins can **recover from errors** (set error to nil, provide response) or **invalidate responses** (set response to nil, provide error)
- `BifrostError.AllowFallbacks` controls whether fallback providers are tried: `nil` or `&true` = allow, `&false` = block
- `HTTPTransportStreamChunkHook` is called **per-chunk** during streaming — can modify, skip, or abort the stream

### Pool System

`core/pool/` provides `Pool[T]` with two build modes:

```go
// Production (default): zero-overhead sync.Pool wrapper
// Debug (-tags pooldebug): tracks double-release, use-after-release, leaks with stack traces
p := pool.New[MyType]("descriptive-name", func() *MyType { return &MyType{} })
obj := p.Get()
// ... use obj ...
// MUST reset ALL fields before Put — pool does not auto-reset
p.Put(obj)
```

**Acquire/Release pattern** for types with complex reset logic (used in `schemas/plugin.go`):
```go
req := schemas.AcquireHTTPRequest()    // Get from pool, pre-allocated maps
defer schemas.ReleaseHTTPRequest(req)  // Clears all maps and fields, returns to pool
```

### HTTP Transport Layer

**Handler pattern:** Handlers are structs with injected dependencies:
```go
type CompletionHandler struct {
    client       *bifrost.Bifrost
    handlerStore lib.HandlerStore
    config       *lib.Config
}
```

**Route registration:** Each handler implements `RegisterRoutes(router, middlewares...)` — routes get middleware chains applied per-route via `lib.ChainMiddlewares()`.

**Audit changes:** A management handler that writes config records the change with `lib.RecordAuditChange` right after the write commits, before any step that can still fail (an in-memory reload, a read-back, a client rebuild, a cluster broadcast). The enterprise audit layer writes a recorded change even when the request then fails, so recording later loses the event for a change that is already saved. Never record before the write: a failed write must leave no event.

- Snapshot the row as written. When the response comes from a reload or read-back, call `rec.SetAfter(...)` with it once that step succeeds, so a successful request records what it serves.
- On a branch whose rollback undid the write, call `rec.Discard()`, also when the rollback committed and then returned `lib.SavedNotAppliedError`. Keep the event only when the rollback write itself failed, because the change is still stored.
- A loop of writes records one change per write as it commits.
- Snapshots never carry secrets: pass redacted values (`Redacted()`, `configstore.RedactedKey`).
- `TestCommitPointRule` in `handlers/auditchange_test.go` fails when a handler sends a saved-then-failed 500 ("... in database but failed to ...") before its first `RecordAuditChange`. Fix the handler; don't reword the message to get past it.
- When a lower layer commits and then fails, return `lib.SavedNotAppliedError` so the handler can tell a saved change from a failed write (`lib.IsSavedNotApplied`).

**Audit event names:** A handler that changes state calls `lib.RecordAuditChange` with a `<resource>.<verb>` name (reuse the resource name the entity's other events use) right after the write commits. A route that records nothing is named from its URL and HTTP method by the audit layer, which only reads right for plain `/api/<resource>/{id}` CRUD; a POST that only reads, such as a preview, test, fetch or a protocol endpoint like `/v1/mcp`, would otherwise show up as a `.created` event. Enterprise `AGENTS.md` ("Audit event names") has the checklist.

**SDK integration layers** (`transports/bifrost-http/integrations/`) provide request/response converters between provider-native SDK formats and Bifrost's internal format. This enables drop-in replacement of OpenAI SDK, Anthropic SDK, AWS Bedrock SDK, Google GenAI SDK, LangChain, and LiteLLM.

---

## Gotchas

### 1. Always Reset Pooled Objects Before Put

Every pooled object must have **all** fields zeroed before `pool.Put()`. Stale data leaks between requests. The debug build catches double-release and use-after-release but **not** missing resets.

```go
// WRONG — stale data from previous request leaks to next user
pool.Put(msg)

// RIGHT
msg.Response = nil
msg.Error = nil
msg.Context = nil
msg.ResponseStream = nil
pool.Put(msg)
```

### 2. Channel Lifecycle — ProviderQueue Pattern

`ProviderQueue` uses atomic flags and `sync.Once` to prevent "send on closed channel" panics:
```go
type ProviderQueue struct {
    queue      chan *ChannelMessage
    done       chan struct{}
    closing    uint32         // atomic: 0=open, 1=closing
    signalOnce sync.Once      // ensure signal fires only once
    closeOnce  sync.Once      // ensure close fires only once
}
```
Always check the atomic closing flag before sending. Never close a channel without this pattern.

### 3. NetworkConfig Duration Serialization

`RetryBackoffInitial` and `RetryBackoffMax` are `time.Duration` (nanoseconds) in Go but **milliseconds** (integers) in JSON. Custom `MarshalJSON`/`UnmarshalJSON` handles conversion. If adding new duration fields to any config struct, follow this pattern exactly.

### 4. ExtraHeaders — Defensive Map Copy

`NetworkConfig.ExtraHeaders` is deep-copied in `CheckAndSetDefaults()` to prevent data races between concurrent requests. Apply the same `maps.Copy()` pattern to any new map fields in config structs.

### 5. Provider Interface Has 30+ Methods

Adding a new operation type requires changes across the entire codebase:
1. Add method to `Provider` interface in `core/schemas/provider.go`
2. Implement in **all** 20+ providers (most return "not supported")
3. Add `RequestType` constant in `core/schemas/bifrost.go`
4. Add to `AllowedRequests` struct and `IsOperationAllowed()` switch
5. Add handler endpoint in `transports/bifrost-http/handlers/`
6. Wire up in `core/bifrost.go` and `core/inference.go`

### 6. OpenAI Provider Changes Cascade to 9+ Providers

Groq, Cerebras, Ollama, Perplexity, OpenRouter, Parasail, Nebius, xAI, and SGL all delegate to `openai.HandleOpenAI*` functions. **Any change to OpenAI converter logic affects all of them.** Always test broadly: `make test-core` (all providers).

### 7. Scanner Buffer Pool Has a Capacity Cap

The SSE scanner buffer pool in `core/providers/utils/utils.go` starts at 4KB. Buffers grow dynamically but those exceeding **64KB are discarded** (not returned to pool) to prevent memory bloat. Be aware when working with providers that send very large SSE events.

### 8. Plugin Execution Order is Meaningful

Pre-hooks: registration order (first registered → first to run). Post-hooks: **reverse** order. This creates "wrapping" semantics — the first plugin registered is the outermost wrapper (its pre-hook runs first, post-hook runs last). Changing registration order changes behavior.

### 9. Fallbacks Re-execute the Full Plugin Pipeline

When a provider fails and the request falls to a fallback, the **entire plugin pipeline** re-executes from scratch. Governance checks, caching, and logging all run again for each attempt. Intentional, but surprising when debugging request counts or cost tracking.

### 10. `AllowedRequests` Nil Semantics

A **nil** `*AllowedRequests` means "all operations allowed." A **non-nil** value only allows fields explicitly set to `true`. This applies to both `ProviderConfig.AllowedRequests` and `CustomProviderConfig.AllowedRequests`.

### 11. BifrostContext Reserved Keys Are Silently Dropped

When `BlockRestrictedWrites()` is active, writes to reserved keys (governance IDs, retry counts, fallback index, etc.) are **silently ignored** — no error. If your plugin needs to pass data through context, use your own custom key type.

### 12. `fasthttp`, Not `net/http`

Bifrost uses `github.com/valyala/fasthttp` for provider HTTP calls. The API is different from `net/http`:
- Use `fasthttp.AcquireRequest()`/`fasthttp.ReleaseRequest()` for lifecycle
- `fasthttp.Client` pools connections per-host (`NetworkConfig.MaxConnsPerHost`, default 5000, 30s idle)
- Request/response bodies accessed via `resp.Body()` (returns `[]byte`, not `io.Reader`)
- **Exception:** Bedrock uses `net/http` (for AWS SigV4 signing) with `http.Transport` configured for HTTP/2 multi-connection support

### 13. `sonic`, Not `encoding/json`

JSON marshaling in hot paths uses `github.com/bytedance/sonic` for performance. `core/schemas/` uses standard `encoding/json` for custom marshaling (e.g., `NetworkConfig`). Don't mix them accidentally.

For reading or writing a **single field** (or a handful) inside a larger raw JSON payload, prefer `github.com/tidwall/gjson`/`github.com/tidwall/sjson` over decoding into `map[string]interface{}` and re-encoding — the shared helpers `providerUtils.GetJSONField`/`SetRawJSONField`/`DeleteJSONField`/`JSONFieldExists`/`GetJSONSubtree` (`core/providers/utils/utils.go`) wrap these and should be reused where the path is a lookup on an already-in-scope `[]byte`/`json.RawMessage`. Full-document decode into a map/struct is still correct when you need the whole shape (e.g. re-marshaling an entire object to normalize it) — the point is not to round-trip an entire object through a `map[string]interface{}` just to inspect one key. When marshaling back out, always use `providerUtils.MarshalSorted` (never a raw `sonic.Marshal`/`json.Marshal`), since unsorted map keys reorder nondeterministically and break prompt-cache-relevant byte stability.

### 14. Atomic Pointer for Hot Config Reload

`Bifrost` uses `atomic.Pointer` for providers and plugins lists. On updates: create new slice → atomically swap pointer. **Never mutate the slice in place** — concurrent readers would see partial state.

### 15. MCP Tool Filtering is 4 Levels Deep

Tool access follows: Global filter → Client-level filter → Tool-level filter → Per-request filter (HTTP headers). All four levels must agree for a tool to be available. Changes to filtering logic must respect this hierarchy.

### 16. `config.schema.json` is the Source of Truth

`transports/config.schema.json` (~2700 lines) is the authoritative definition for all `config.json` fields. Documentation examples must match. When adding config fields: update schema first → handlers → docs.

The Helm chart (`helm-charts/bifrost`) renders only the fields the gateway reads. A field the gateway stops reading stays accepted in `values.schema.json`, marked `deprecated` with a description naming the setting that replaced it, and `templates/_helpers.tpl` stops rendering it; `.github/workflows/scripts/validate-helm-config-fields.sh` asserts it is absent from the rendered config.

A list of key IDs reads the same wherever the schemas carry one: `["*"]` covers every key and an empty or missing list covers none, as a virtual key provider config's `key_ids` does under the default config version and a circuit breaker policy's `primary_key_ids` does. The one exception is config.json's `"version": 1`, under which an empty or omitted virtual key `key_ids` list allows every key; a description that gives each version's meaning is right. Its description in `config.schema.json` and `values.schema.json` says so, and an example sets `["*"]` where it means every key.

### 17. UI `data-testid` Attributes Are Load-Bearing

E2E tests depend on `data-testid` attributes. Convention: `data-testid="<entity>-<element>-<qualifier>"`. If you rename or remove one, search `tests/e2e/` for references. If you add new interactive elements, add `data-testid`.

### 18. E2E Tests — Never Marshal Payloads to Maps

In `tests/e2e/core/`, **never marshal API payloads to a `Record`/`Map`/plain-object and then re-serialize**. Field ordering matters for backend validation and snapshot comparisons. Construct payloads as object literals with fields in the intended order and pass directly to Playwright's `request.post({ data })`. Avoid `Object.fromEntries()`, `JSON.parse(JSON.stringify(...))` round-trips, or destructuring into an intermediate `Record<string, unknown>` — these can silently reorder fields.

### 19. Framework Tests Need `tests/docker-compose.yml`, Not `framework/docker-compose.yml`

`make test-framework` fails ~30 tests in `framework/vectorstore` with no services running. Bring the stack up first:

```bash
docker compose -f tests/docker-compose.yml up -d
```

Two compose files define overlapping services on the **same host ports** (9000, 6379, 6334, 5081), so only one can run at a time. Use the `tests/` one:

| | `tests/docker-compose.yml` | `framework/docker-compose.yml` |
|---|---|---|
| Redis | plain 6379, **TLS 6380, cluster 7000, cluster-TLS 7100** | plain 6379 only |
| TLS certs | `redis-certs-init` writes `tests/redis-certs/` | none |
| Weaviate | 1.39.13, pins `CLUSTER_ADVERTISE_ADDR` | 1.39.13, no advertise addr |

The differences are load-bearing, not cosmetic:

- `redis_test.go` dials **6380** and **7100** for the TLS and TLS-cluster client tests, and `readTestCACert` reads `tests/redis-certs/ca.crt`. The `framework/` file provides neither, so 5 tests fail against it.
- Weaviate's memberlist aborts startup with `Failed to get final advertise address: No private IP address found` unless `CLUSTER_ADVERTISE_ADDR` is set ([weaviate#7474](https://github.com/weaviate/weaviate/issues/7474)). The `tests/` file pins a static IP; the `framework/` file does not, so its Weaviate crash-loops and 4 more tests fail.

Note that `qdrant` and `pinecone` report `(unhealthy)` in `docker compose ps` under the `framework/` file because those images have no `wget` for the healthcheck. The services themselves are fine, so ignore that specific signal and probe the port instead.

Only `framework/vectorstore` needs any of this. Every other framework package passes with nothing running.

### 20. Every URL Bifrost Emits About Itself Carries `server.base_path`

Bifrost can be mounted under a URL prefix (`server.base_path`, e.g. `/bifrost` for `https://host/bifrost`). Routing, the UI shell, assets, API calls and WebSockets already handle it; the recurring regression is a **self-referencing URL or path built by hand** that assumes the domain root. Any place that prints, returns, redirects to, copies, or navigates to a Bifrost URL must go through the helpers, never string-concatenate from `/`:

| Layer | Use | Never |
|---|---|---|
| Go, absolute URL | `lib.BuildBaseURL(ctx, override)` (scheme + host + prefix; a valid explicit override is used instead, trimmed of surrounding whitespace and a trailing `/`, and never gets `BasePath()` appended; an invalid one falls back to the inferred URL) | `"https://" + host + "/..."` |
| Go, root-relative path in a response body, `Location`, or `Link` header | `lib.WithBasePath("/api/...")` | `fmt.Sprintf("/api/...")` |
| Go, scheme decisions (HSTS, cookie `Secure`, trace attributes) | `lib.RequestIsHTTPS(ctx)` | reading `X-Forwarded-Proto` yourself |
| UI, copyable or displayed URL | `getExampleBaseUrl()` / `getEndpointUrl()` (`ui/lib/utils/port.ts`), `getExternalBaseUrl()` for MCP and A2A surfaces | `window.location.origin + "/mcp"` |
| UI, path label, `window.open`, `router.history.push` | `withBasePath()` (`ui/lib/utils/basePath.ts`), or `router.navigate({ href })` which applies the router basepath | a literal `/workspace/...` outside the router |
| Docs, Helm `NOTES.txt`, Terraform, Makefile | state the prefix form next to every self URL a client or browser reaches through the proxy (`https://host/<prefix>/login`); probes and health checks that hit the service directly, bypassing the ingress, may stay on `/health` because requests are accepted without the prefix | a root-only example for a proxied URL |

Rules that follow from the implementation:

- **Requests are accepted with or without the prefix.** `basePathMiddleware` strips it, so route handlers and the `whitelisted_routes` allowlist always see root-relative paths. A base path whose first segment matches a route (`api`, `v1`, ...) or a dashboard page root (`workspace`, `login`, `oauth`, `agent`, `pprof`, compared case-insensitively because the TanStack basepath rewrite is) is rejected at startup by `lib.CheckBasePathCollision`.
- **Admin-supplied public URLs are used verbatim.** `mcp_external_client_url`, `a2a_external_client_url` and the OAuth `issuer_url` must already include the prefix; the code never appends it. Say so in any help text or doc that introduces such a setting.
- **`.well-known` discovery lives at the origin root** (RFC 8414, RFC 9728 §3.1): an issuer of `https://host/bifrost` advertises `https://host/.well-known/oauth-protected-resource/bifrost/mcp`, built by `oauth2ResourceMetadataURL`, and the proxy must forward `/.well-known/`.
- **Session cookies stay `Path=/`** on purpose: a `/bifrost/`-scoped cookie would not ride the unprefixed `/api` calls the contract allows, and fasthttp's `SetCookie` keys by name so logout could not expire both paths.
- **A redirect to a third party is marked external** with `markLocationExternal(ctx)` so `prefixLocation` leaves it alone. Otherwise, on a prefixed request, `prefixLocation` re-prefixes a root-relative `Location` and an absolute one whose authority is the request host; protocol-relative (`//host/...`) and other-host URLs are left as they are.

Tests to extend, never duplicate: Go sets the prefix with `lib.SetBasePath("/bifrost")` plus `t.Cleanup(func() { lib.SetBasePath("") })` (`lib/basepath_test.go`, `handlers/middlewares_test.go`, `handlers/mcp_test.go`); UI vitest stubs `window.__BIFROST_BASE_PATH__` (`ui/lib/utils/basePath.test.ts`, `port.test.ts`); E2E has its own worker started with `--base-path` under `tests/e2e/features/base-path/`, where every self URL the dashboard shows is asserted against `basePathOf(testInfo)`. A new self URL ships with a case in each layer it touches.

### 21. Every Logs Table Has an `inc_number` Column and Index

Every `framework/logstore` table that holds log rows (`logs`, `mcp_tool_logs`, `agent_logs`, `relay_logs`, any new `*_logs`) needs a nullable `inc_number` column fed by its own `<table>_inc_number_seq` sequence, and a btree index on it in `performanceIndexes`, both added when the table is created. Use `incNumberStep`: one migration step per table, so each table's lock is held briefly. The usage sync reads rows by `inc_number` ranges, and without the index each range read scans the whole table.

### 22. Usage Rebuilt from Logs Follows What Governance Charges

Two readers in `framework/logstore` rebuild budget and rate limit usage from log rows: the usage sync (`usageSourceRow` says what a row carries, `UsageRow.valueFor` what it adds to a counter) and the recovery of a node that went away (`GetNodeUsageAfter` hands over each row's cost, tokens and cached reads per limit, and `EachCounterCharged` of the governance store says what of it each counter adds). A change to what `plugins/governance` charges a request, or a setting on a limit that changes how it counts, such as `exclude_cached_read_tokens`, updates both in the same PR; otherwise a rebuild moves a counter away from what its requests were charged. A setting reaches them per counter, as `UsageCounter.ExcludeCachedReads` does, never as a rule for the whole row, since limits named by one row can count it differently. `TestUsageTotalsLeaveCachedReadsOutPerCounter` and `TestNodeUsageHandsOverCachedReads` are the patterns to copy. A counter of a limit with windows is named by `limit_refs`, a limit and its consumer, in both readers (`UsageTotals.Follow` and the callback of `GetNodeUsageAfter`), and counts all three units. A path that charges counters takes a usage ticket (`usageticket.Book.Enter`, `Ticket.Extend`) naming the ref of every limit it charges, before it charges them, so a usage sync can hold it; `TestEveryPathRecordsTheCountersItCharged` checks each path.

### 23. A Background Response Is Charged Once

A Responses create with `background: true` is charged once. A create that answers with usage, and a stream that runs to the end, are charged from that usage and leave no response job. A create that answers queued or in progress with no usage is charged when the response finishes, through the response job it recorded (`handleResponseJob`, `recordResponseJob` in `plugins/logging`; `framework/jobaccounting`), and the read that finds it finished is not charged for the usage it shows. A stream that ends before the background response it created finishes reports the response on the error that ends it, an error event the provider sent included (`backgroundStreamReporter` notes it on the context while it is queued or running and clears it once the stream shows it finished), carries no partial usage of its own, and is recorded as a response job with the tool settings a unary create keeps (`recordInterruptedResponse`); a stored run of another kind stays an interaction. A change to how a background create, its stream or a read is charged keeps both paths charging the response exactly once, with a case for each.

---

## Warp Tools Cover Every Logs Filter

Warp must be able to query by every filter the logs data supports. Any change that adds, renames or removes a field in `logstore.SearchFilters` (`framework/logstore/tables.go`) handles Warp in the same PR and runs the guard tests:

```bash
go test ./framework/warp -run 'TestWarp(ToolsAcceptEveryLogsFilter|SemanticFiltersClassifyEveryField|LogsViewLinkCarriesEveryFilter)'
```

They fail when a field is missing from `FilterSchema`, unclassified for semantic search, or absent from the Logs link, but they cannot see everything: a field in `FilterSchema` that `parseFilters` drops, or a field listed as applied that semantic search never matches, still passes. The steps below close those gaps.

- **A filter** (it narrows which requests match):
  - Add it to `FilterSchema` and `parseFilters` (`framework/warp/tools.go`), and add a `parseFilters` assertion for it in `TestWarpToolsAcceptEveryLogsFilter`.
  - Semantic search either refuses it in `unsupportedSemanticFilters` (`search.go`), or applies it: match it in `matchesSemanticFilters` (`search.go`), list it in the `applied` map of `TestWarpSemanticFiltersClassifyEveryField`, and test that semantic search drops a result that does not match.
  - If the Logs page has that filter, carry it in `logsViewLink` and add its parameter to `logsPageParams` (both `links.go`), or link repair treats the link as invented. If not, make `linkableInLogsView` (`links.go`) return false when it is set, as `error_types` and `error_codes` do, so Warp gives no link rather than one that opens a wider set, and add it to `notInURL` in `TestWarpLogsViewLinkCarriesEveryFilter` with a one-line reason.
- **Not a filter** (a display mode like `group_sessions`, a query option like `ranking_limit` or `model_group_by`): add it to `notAnArgument` in `TestWarpToolsAcceptEveryLogsFilter` and `notInURL` in `TestWarpLogsViewLinkCarriesEveryFilter`, each with a one-line reason. For semantic search, refuse it in `unsupportedSemanticFilters` or list it in the `applied` map with a comment saying it is not a filter (as `RankingLimit` is); that map only classifies fields for the test.
- **A removed or renamed field**: delete its property from `FilterSchema`, its handling in `parseFilters` and `logsViewLink`, and its entries in the three tests' maps. The guard tests only check that every field is offered, so a stale `FilterSchema` property passes them and leaves Warp offering an argument that does nothing. A rename is a removal plus an add.

---

## Adding a New Provider — Full Checklist

1. Create `core/providers/<name>/` with files per the pattern (see "Provider Implementation" above)
2. Add `ModelProvider` constant in `core/schemas/bifrost.go`
3. Add to `StandardProviders` list in `core/schemas/bifrost.go`
4. Register in `core/bifrost.go` — add import + case in provider init switch
5. **UI integration** (all required):
   - `ui/lib/constants/config.ts` — model placeholder + key requirement
   - `ui/lib/constants/icons.tsx` — provider icon
   - `ui/lib/constants/logs.ts` — provider display name (2 places)
   - `docs/openapi/openapi.json` — OpenAPI spec update
   - `transports/config.schema.json` — config schema (2 locations)
6. **CI/CD**: Add env vars to `.github/workflows/pr-tests.yml` and `release-pipeline.yml` (4 jobs)
7. **Docs**: Create `docs/providers/supported-providers/<name>.mdx`
8. **Test**: `make test-core PROVIDER=<name>`

---

## Testing

### Every fix and every change ships with regression tests

Any issue fix or code change lands together with regression tests that pin the new behavior. This applies to every issue type (bug, feature, refactor) and every layer, not only bug fixes in `core/`:

- **Unit tests wherever possible**, added to the existing test file per the convention below.
- **A provider-harness case for every wire-visible change** (next sections).
- **MCP harness cases for every MCP behaviour change** ("Every MCP change ships with MCP harness cases" below). MCP cases go in the MCP harness, not the provider harness.
- **Semantic cache wiring cases for every semantic cache behaviour change** ("Every semantic cache change ships with semantic cache wiring cases" below). Semantic cache cases go in the semantic cache wiring suite, not the provider harness.
- **Routing harness cases for every routing behaviour change** ("Every routing change ships with routing harness cases" below). Routing cases go in the routing harness, not the provider harness.
- **E2E coverage for `ui/` changes** (`tests/e2e/`) - the harness cannot see the UI.

The only exemptions: no wire-visible effect AND no testable behavior change (comments, internal renames, log lines). An exempt change must say so explicitly in the PR.

### Bug fixes: red before green

Before writing a fix, add (or extend) a test that reproduces the bug and confirm it fails for the expected reason — a wrong assertion, not a compile error or an unrelated panic. Only then implement the fix, and confirm the same test now passes. For bugs reachable through `make run-provider-harness-test`, add the harness regression case (see `.claude/skills/harness-test-writer/SKILL.md`) alongside Go-level tests: Go tests give a fast, free red/green loop while coding; the harness case is the live end-to-end pin, expected red pre-fix and green post-fix, validated structurally (`augment-provider-harness.mjs` / `filter-collection.mjs`) without needing a live paid run during development. For MCP bugs, the end-to-end pin is an MCP harness case instead (`.claude/skills/mcp-harness/SKILL.md`), run red and green with `TESTS=<ID> make run-mcp-harness-test`. For semantic cache bugs, it is a semantic cache wiring row (`.claude/skills/semantic-cache-wiring/SKILL.md`): check it with the generator and the suite's library tests while coding, and hand the user its live run. For routing bugs, it is a routing harness scenario (`.claude/skills/routing-harness/SKILL.md`): check it with the generators and the collection script tests while coding, and hand the user its live run.

### Add tests to existing test files, never new ones

Do not create a new `_test.go` file for a package that already has one. Put the test in the existing file that covers the same code: `<name>_test.go` next to `<name>.go`, or the topical file that already exists (`chat_test.go`, `counttokens_test.go`). One test file per bug or feature scatters a package's tests across many small files and makes it hard to find what already covers a source file. Create a new test file only for a source file that has no test file yet, and name it after that source file.

### Every wire-visible change ships with a provider-harness case

Any change under `core/`, `framework/`, `transports/bifrost-http/`, or `plugins/` that a client can observe on the wire must land together with a case in `tests/e2e/api/collections/provider-harness.json` (see `.claude/skills/harness-test-writer/SKILL.md`). This covers new features and refactors, not only bug fixes - the rule in the previous section is the narrower instance of this one. MCP behaviour is the exception: its cases go in the MCP harness ("Every MCP change ships with MCP harness cases"); only a change to how a provider converts tool definitions or tool calls also needs a provider-harness case. Semantic cache behaviour is another exception: its cases go in the semantic cache wiring suite ("Every semantic cache change ships with semantic cache wiring cases"); only a change that also alters what a provider receives or returns on a request the cache does not answer needs a provider-harness case too. Routing behaviour is a third: its cases go in the routing harness ("Every routing change ships with routing harness cases"); only a change that also alters how a provider converts the request it was routed to or the response it returns needs a provider-harness case too.

Relay cases (`/relay/{name}/{path}`, `/api/relays`, `/api/relay-logs`) are the exception: they live in the generated relay harness, not in `provider-harness.json`. Add them to the case modules in `tests/e2e/api/runners/relay-harness/` (shared builders and tables in `runners/lib/relay-harness.mjs`), check them with `node tests/e2e/api/runners/build-relay-harness.mjs --out tmp/relay-harness.json` and `node tests/e2e/api/runners/lib/relay-harness.test.mjs`, and run them with `make run-relay-harness-test`, which is hermetic and free.

These layers all sit on the request path, so any of them can change the bytes a client sees - and that end-to-end behaviour is what the harness exists to pin. A Go unit test proves the function does what you meant; only the harness proves the bytes a real client sends still come back correct through the whole stack. The gap between those two is where regressions live: a fail-soft that fires on one request shape and silently skips a sibling shape passes every unit test it has.

**Never skip any error status code in a harness test script.** Do not open a test with an early-return guard like `if ([401, 403, 429, 500, 502, 503, 504].indexOf(pm.response.code) !== -1) { return; }` — every unexpected status, including auth failures, rate limits, and 5xx, must fail the assertion loudly rather than silently passing the case. Assert the exact status (or bound) the case expects and include `pm.response.text()` in the failure message.

Write the case so it is **red before the change and green after**, and validate it structurally while developing — no live paid run needed:

```bash
node tests/e2e/api/runners/augment-provider-harness.mjs --source tests/e2e/api/collections/provider-harness.json --out tmp/harness-augmented.json
node tests/e2e/api/runners/filter-collection.mjs --source tmp/harness-augmented.json --out tmp/filtered.json --feature "<keyword>"
```

Insert into the collection surgically (a script that splices the new object in, never a whole-file reserialize) — the file is ~50k lines and a reformat buries the actual change.

The narrow exemptions: changes with no wire-visible effect (comments, internal renames, log lines) and behaviour no HTTP request can reach. If a change is exempt, say so explicitly in the PR rather than leaving the omission unexplained.

### Every MCP change ships with MCP harness cases

Any change to MCP behaviour a client can observe lands together with cases in the MCP harness, `tests/e2e/api/runners/build-mcp-harness.mjs` (see `.claude/skills/mcp-harness/SKILL.md`). MCP behaviour covers MCP clients and their upstream auth, connection types, `/mcp` and `/mcp/<slug>`, `/v1/mcp/tool/execute`, MCP tools in inference and code mode, tool filtering at every level, virtual keys' MCP grants and Virtual MCPs, per-user discovery and the sessions API, MCP logs and pricing, the MCP library, Bifrost's OAuth server and the Bifrost MCP on `/v1/mcp`. These cases never go in `provider-harness.json`.

The skill lists, for each kind of MCP change, every case it needs: a new upstream auth type is checked on every connection type that can carry it, on each inbound auth mode, through expiry and refresh, per caller and shared, and on every surface that calls tools; a filtering change is checked at each level and on every surface that lists or calls tools. Cover every value the change reaches, not only the one named in the issue, and state in the PR any the change cannot reach.

The MCP harness is hermetic: it boots its own Bifrost and an mcpchaos fleet and calls nothing outside the machine. Run it yourself, scoped to your cases, and report the IDs and results (new or changed cases red before the change and green after, the existing tests the change reaches green before and after):

```bash
TESTS=<ID>,<ID> make run-mcp-harness-test
```

The same harness rules as above apply: never skip an error status in a test script, assert exact statuses and messages, and never assert a 500 as the expected answer; a known bug is asserted with `A.skip(...)` until its fix lands.

### Every semantic cache change ships with semantic cache wiring cases

Any change to semantic cache behaviour a client can observe lands together with cases in the semantic cache wiring suite, `tests/e2e/api/runners/build-semantic-cache-wiring.mjs` (see `.claude/skills/semantic-cache-wiring/SKILL.md`). Semantic cache behaviour covers the `semantic_cache` plugin and its config, what a request writes, hits or misses and what a hit replays, direct and semantic mode on every cacheable request type and route, streams, the `x-bf-cache-*` request headers, `extra_fields.cache_debug` and the `x-bifrost-cache-*` response headers, identity scoping, the `/api/cache` clear endpoints, the vector stores the plugin runs on, and the cache fields on log rows, logs filters and stats. These cases never go in `provider-harness.json`.

The skill lists, for each kind of semantic cache change, every case it needs: a new input to the cache key is checked with a hit and a miss in direct and semantic mode, streamed and not; a new request type with a write, a hit, a replay equal to the original, the response headers and the log row; a config field with its default, its exact 400s and its effect. Cover every value the change reaches, not only the one named in the issue, and state in the PR any the change cannot reach.

The suite is generated: edit the generator, regenerate the committed collection with `node tests/e2e/api/runners/build-semantic-cache-wiring.mjs`, and commit both. Its run is live and paid (it boots a clean Bifrost on Redis and on Weaviate and calls real providers), so, like the provider harness, it is the user's to trigger. Run the offline checks yourself: unit tests written on the plugin's fake stores, the transport tests, and `node tests/e2e/api/runners/lib/semantic-cache-wiring.test.mjs`. Most of the plugin package's existing tests call OpenAI through `env.OPENAI_API_KEY` and a running Weaviate, and skip themselves when either is missing, so `go test ./...` there prints `ok` without proving anything; report every `--- SKIP` as skipped, never as passed. Then end the report with the whole plugin package and the suite's run scoped to the folders the change reaches (`--folder`, repeatable), every placeholder filled in:

```bash
docker compose -f tests/docker-compose.yml up -d
(cd plugins/semanticcache && set -o pipefail && go test -count=1 -v ./... 2>&1 | grep -E -- '--- (FAIL|SKIP)|^(ok|FAIL)')
# build from the local modules: a plain `make build` sets GOWORK=off and uses the published plugin
[ -f go.work ] || make setup-workspace
make build LOCAL=1
tests/e2e/api/runners/individual/run-newman-semantic-cache-wiring-tests.sh --binary tmp/bifrost-http --port <port> --store both --folder "<folder>"
```

The same harness rules as above apply: never skip an error status in a test script, assert exact statuses and messages, and never assert a 500 as the expected answer. The suite has no skip, so a known bug's row lands with its fix.

### Every routing change ships with routing harness cases

Any change to how a request is routed that a client can observe lands together with cases in the routing harness: `tests/e2e/api/runners/build-routing-wiring.mjs` for the routing path, `tests/e2e/api/runners/build-model-catalog-wiring.mjs` for the model catalog and `tests/e2e/api/runners/build-model-router-wiring.mjs` for model routers (see `.claude/skills/routing-harness/SKILL.md`). Routing covers model routers (conditional and classifier), the model catalog and key aliases, a model named without a provider, virtual key provider configs and governance load balancing, key selection and key pins, direct keys, session affinity, fallbacks and retries, `extra_fields.routing_info`, the `x-bifrost-routing-info-*` headers and the routing log trail. These cases never go in `provider-harness.json`. Its existing routing folders stay where they are, and a change that alters what one of them pins updates it there too.

The skill lists, for each kind of routing change, every case it needs: a model router change is checked on each scope, CEL input, target shape and classifier tier it reaches, with its fallbacks and chains; a load balancing change on weighted, zero and allow-list-only configs and on a candidate that cannot serve; a fallback change on every fallback source. Cover every value the change reaches, not only the one named in the issue, and state in the PR any the change cannot reach. When the generator has no step for a case (for the routing wiring: streams, sessions, direct keys, a scripted upstream), extend the generator in the same PR; never put the case anywhere else.

The suites are generated: edit the generator, regenerate the committed collection, and commit both. The model router collection is the exception: it is not committed, and its runner generates it at the start of each run, so commit only the generator. The routing and catalog runs are live and paid (each runner boots a clean Bifrost and calls real providers), so, like the provider harness, they are the user's to trigger. The model router suite routes through the provider error fixture and needs no keys, so run it yourself. Run the Go unit tests, both generators and `node tests/e2e/api/collections/collection-scripts.test.mjs` yourself, then end the report with the runs the change reaches, every placeholder filled in:

```bash
# build from the local modules: a plain `make build` sets GOWORK=off and uses the published core, framework and plugins
[ -f go.work ] || make setup-workspace
make build LOCAL=1
tests/e2e/api/runners/individual/run-newman-routing-wiring-tests.sh --binary tmp/bifrost-http --port <port>
tests/e2e/api/runners/individual/run-newman-model-catalog-wiring-tests.sh --binary tmp/bifrost-http --port <port>
```

The same harness rules as above apply: never skip an error status in a test script, assert exact statuses and messages, and never assert a 500 as the expected answer. The generators have no skip, so a known bug's case lands with its fix.

### Provider-native features are tested on every route that reaches the provider

A provider is reachable through more than its own SDK endpoint, and a fix that only looks at the route named in the issue is incomplete. Before calling a provider-native feature (a content block type, a beta header, a request parameter) fixed or added, enumerate every inbound route that can carry it to that provider and cover each one:

- **The provider's native surface**: `/anthropic/v1/messages`, `/genai/...`, `/bedrock/...` and the matching SDK integration under `transports/bifrost-http/integrations/`.
- **The neutral OpenAI-shaped surfaces**: `/v1/responses` and `/v1/chat/completions`, routed by the `provider/model` prefix. The payload arrives in neutral shape (for example a Responses `function` tool, not an Anthropic `input_schema` tool), and the client cannot set provider headers such as `anthropic-beta`, so any header the feature needs must be derived from the body by the gateway.
- **The Go SDK**, which enters at the same neutral types as `/v1/responses`.
- **Other hosts of the same model family** that reuse the provider's converters: Bedrock, Bedrock Mantle, Vertex, Azure, OpenRouter. Find them with `grep -rl "providers/<provider>\"" core/providers transports/bifrost-http` and check the per-host gates (`ProviderFeatures`, placement gates like `DefaultSupportsMidConversationSystem`) rather than assuming the converter change reaches them.

For each route the change reaches: a unit test that drives that route's ingress type into the provider egress, and a provider-harness case in the same folder with the route in the case name, using the shape and headers a real client on that route would send (so a `/v1/responses` case must not carry `anthropic-beta`). Routes the change does not reach are not silently skipped: the PR states each one and why (no equivalent construct on that wire, gated off by the feature table, dropped by a placement fallback), so the gap is a recorded decision and not an omission. If the fix leaves a host with the beta header on but the body construct dropped, say so explicitly; that mismatch is itself a bug to track.

### Every non-exempt wire-visible fix ends with unit tests, then a harness command handed to the user

Unit tests and `make test-core` are the finish line for the agent. Run the Go-level red/green loop and the regression reruns, and report what passed and what failed.

The live provider harness is the user's to run, not the agent's. Do not launch it. Instead, end the report with both final commands in a plain code block, ready to paste: the `make dev` line that starts Bifrost from the code under test, and the single-line `make run-provider-harness-test` line that runs against it. No box drawing around them, since border characters make the commands impossible to select. Naming the scope is the agent's job; spending the money is the user's call. A semantic cache change hands over the semantic cache wiring run instead ("Every semantic cache change ships with semantic cache wiring cases"), and both when it also changes what a provider receives or returns on a request the cache does not answer. A routing change hands over the routing harness runs instead ("Every routing change ships with routing harness cases"), and the provider harness as well when it also changes what a provider receives or returns, or touches an existing routing folder there.

**RUN THE PROVIDER HARNESS.** Unit tests are green. The live run is yours to trigger.

```bash
# 1. backing services: start Weaviate (idempotent)
docker compose -f tests/docker-compose.yml up -d weaviate

# 2. wait until Weaviate HTTP is ready (-f fails on 503) AND gRPC answers (the client does not check it at startup)
until curl -sf http://localhost:9000/v1/.well-known/ready >/dev/null && nc -z localhost 50051; do sleep 2; done

# 3. pick a free port (worktrees run side by side, so never assume 8080)
lsof -nP -iTCP:<port> -sTCP:LISTEN

# 4. start Bifrost from the code under test on that port, then wait for /health
make dev PORT=<port> APP_DIR=$(pwd)/tests/integrations/python

# 5. run the harness against that server
make run-provider-harness-test PROVIDER=<provider> FEATURE="<keyword>" BASE_URL=http://localhost:<port>
```

Do not pass `APP_DIR` or `CI=1` to `run-provider-harness-test`. `APP_DIR` already defaults to `tests/integrations/python` (Makefile:2255), the same profile `make dev` is pointed at, and `CI=1` suppresses the interactive HTML viewer that makes a live run readable. `make dev` is the one that needs `APP_DIR` spelled out, because it is what decides which code and config the server runs. Always pass `PORT` to `make dev` and the matching `BASE_URL` to the harness: several worktrees may be running at once, and the harness viewer itself listens on 8090, so pick a port that is neither 8080 nor 8090 unless `lsof` shows both free.

Never print that block with a placeholder still in it. `<provider>`, `<keyword>`, and `<port>` belong to the template; substitute the real values for the change so every line pastes straight into a shell. The keyword is descriptive text from the case or folder names (for example `"sdk fidelity"`), never an issue or PR number.

The exemptions are the ones in the previous section: a change with no wire-visible effect (comments, internal renames, log lines, test-only or guidance-only edits) or behaviour no HTTP request can reach is exempt. For an exempt change, say so explicitly instead of printing the block.

```bash
# Scoped to the change (preferred): the provider and a keyword from the affected cases
make run-provider-harness-test PROVIDER=<provider> FEATURE="<keyword>"

# Curated ~100-request smoke set across all providers, when the change is cross-cutting
make run-provider-harness-test SMOKE=1
```

The profile is the shared provider config at `tests/integrations/python/config.json` that every live check uses. Pass it to `make dev` as `APP_DIR=$(pwd)/tests/integrations/python` so a stale server or another config never answers for the code under test; the harness target already defaults to it and does not need it repeated.

`HARNESS_MAX_REQUESTS=<n>` is an optional enforced spend bound: the recipe checks every newman launch against its exact filtered request count before it starts and refuses any launch that would cross the cap (exit 3), so the live total never exceeds the approved number. Add it when a run is broad enough that the cost is worth capping; a `PROVIDER=` + `FEATURE=` scoped run is usually small enough not to need it. The preflight count from `filter-collection.mjs` is only an estimate because shared producers repeat per provider fork. Stream-cancellation probes are never sent under a cap.

The gateway port is a blocking precondition worth restating in the block: the recipe reuses any server whose `/health` answers at `BASE_URL` and never starts the `APP_DIR` one, so a stale listener silently tests old code. `lsof -nP -iTCP:<port> -sTCP:LISTEN` must come back empty, or show only a Bifrost started from the code under test. Starting it first with `make dev PORT=<port> APP_DIR=$(pwd)/tests/integrations/python` and waiting for `/health` is the reliable pattern, since a cold start can outlast the recipe's 60s health wait. Weaviate must be up before that `make dev`: the profile enables a `weaviate` vector store on `localhost:9000`, so bring it up with `docker compose -f tests/docker-compose.yml up -d weaviate` first or the server fails to bootstrap. `up -d` returns before Weaviate is ready, so retry until `curl -sf http://localhost:9000/v1/.well-known/ready` passes (`-f` makes a 503 fail) and `nc -z localhost 50051` succeeds: the profile sets `grpc_config` to `localhost:50051`, and the client does not check gRPC reachability at startup, so a missing gRPC port only fails on the first gRPC-backed call.

### Always prefer `make test-core` over raw `go test` for provider-level tests

The `make test-core` target is the canonical harness for provider tests — it wires up env vars from `.env` (provider API keys), invokes the per-provider `{provider}_test.go` entrypoint in `core/providers/<provider>/`, and routes through the shared `core/internal/llmtests/` scenario suite that validates end-to-end behavior (including streaming).

Running bare `go test ./core/providers/<provider>/...` only executes unit tests and skips the llmtests scenarios — so it won't catch regressions in streaming, tool-calling, or provider-specific response shapes.

```bash
make test-core PROVIDER=anthropic TESTCASE=TestChatCompletionStream   # exact test
make test-core PROVIDER=openai PATTERN=Stream                          # substring match
make test-core PROVIDER=bedrock                                        # all scenarios for one provider
make test-core DEBUG=1 PROVIDER=gemini TESTCASE=TestResponsesStream    # attach Delve on :2345
```

`PATTERN` and `TESTCASE` are mutually exclusive. Provider name must match a directory under `core/providers/` (e.g. `anthropic`, `openai`, `bedrock`, `vertex`, `azure`, `gemini`, `cohere`, `mistral`, `groq`, etc.).

### LLM Tests (`core/internal/llmtests/`)

Scenario-based tests that run against **live provider APIs** with dual-API testing (Chat Completions + Responses API):

```go
func RunMyScenarioTest(t *testing.T, client *bifrost.Bifrost, ctx context.Context, cfg ComprehensiveTestConfig) {
    // Use validation presets: BasicChatExpectations(), ToolCallExpectations(), etc.
    // Use retry framework for flaky assertions
}
```

- Register in `tests.go` `testScenarios` slice
- Add `Scenarios.MyScenario` flag to `ComprehensiveTestConfig`
- Run: `make test-core PROVIDER=<name> TESTCASE=<TestName>`

### MCP Tests (`core/internal/mcptests/`)

Mock-based tests with `DynamicLLMMocker` and declarative setup:

```go
manager, mocker, ctx := SetupAgentTest(t, AgentTestConfig{
    InProcessTools:   []string{"echo", "calculator"},
    AutoExecuteTools: []string{"*"},
    MaxDepth:         5,
})
// Queue mock LLM responses, assert tool execution order
```

Categories: `agent_*_test.go`, `tool_*_test.go`, `connection_*_test.go`, `codemode_*_test.go`

Run: `make test-mcp TESTCASE=<TestName>`

These prove the logic; the end-to-end MCP cases live in the MCP harness ("Every MCP change ships with MCP harness cases").

### E2E Tests (`tests/e2e/`)

Playwright tests with page objects, data factories, fixtures:

- Page objects extend `BasePage`, use `getByTestId()` as primary selector strategy
- Data factories use `Date.now()` for unique names (prevents collision in parallel runs)
- Track created resources in arrays, clean up in `afterEach`
- Import `test`/`expect` from `../../core/fixtures/base.fixture` (never from `@playwright/test`)
- **Never marshal API payloads to a `Record`/`Map`/plain-object and then re-serialize.** Field ordering matters for snapshot comparisons and some backend validations. Construct payloads as object literals with fields in the intended order and pass directly to Playwright's `request.post({ data })`. Do NOT destructure into an intermediate `Record<string, unknown>` or use `Object.fromEntries()` / `JSON.parse(JSON.stringify(...))` round-trips, as these can reorder fields.

Run: `make run-e2e FLOW=<feature>`

---

## Claude Code Skills

Skills are available via `/skill-name`:

### `/docs-writer <feature-name>`
Write, update, or review Mintlify MDX documentation. Researches UI code, Go handlers, and config schema. Validates `config.json` examples against `transports/config.schema.json`. Outputs docs with Web UI / API / config.json tabs.

Variants: `/docs-writer update <doc-path>`, `/docs-writer review <doc-path>`

### `/e2e-test <feature-name>`
Create, run, debug, audit, or auto-update Playwright E2E tests.

Variants:
- `/e2e-test fix <spec>` — Debug and fix a failing test
- `/e2e-test sync` — Detect UI changes, update affected tests automatically
- `/e2e-test audit` — Scan specs for incorrect/weak assertions (P0-P6 severity scale)

### `/harness-test-writer <PR# | issue# | URL>`
Add regression test cases to the provider harness (`tests/e2e/api/collections/provider-harness.json`), or to the relay harness generator for relay changes, from a merged PR or GitHub issue. Traces the affected wire path, checks existing coverage, designs cases per harness conventions, inserts them surgically without reformatting the file, and validates via the augment and filter scripts. This is the skill the Testing section's harness-case rule points at.

### `mcp-harness`
Which MCP harness cases each kind of MCP change needs (upstream auth, connection types, inbound auth on `/mcp`, filtering and Virtual MCPs, tool execution, MCP tools in inference, per-user discovery, logs, the library, the Bifrost MCP), where they go in `tests/e2e/api/runners/build-mcp-harness.mjs`, how to write them and how to run them. This is the skill the Testing section's MCP harness rule points at.

### `semantic-cache-wiring`
Which semantic cache wiring cases each kind of semantic cache change needs (config fields, cache key inputs, request types and routes, streams, per-request headers, semantic matching, identity scoping, the plugin and clear APIs, vector stores, `cache_debug`, response headers and logs), where they go in `tests/e2e/api/runners/build-semantic-cache-wiring.mjs`, how to write them and how to run them. This is the skill the Testing section's semantic cache rule points at.

### `routing-harness`
Which routing harness cases each kind of routing change needs (model routers, conditional and classifier, the model catalog and key aliases, virtual key routing and governance load balancing, key selection, key pins and direct keys, session affinity, fallbacks and retries, entry points, `routing_info` and the routing log), where they go in `tests/e2e/api/runners/build-routing-wiring.mjs`, `build-model-catalog-wiring.mjs` and `build-model-router-wiring.mjs`, how to write them and how to run them. This is the skill the Testing section's routing rule points at.

### `live-store`
How to add or change anything a Bifrost process keeps in memory (a collection, cache, table, view or settings kind) and the write paths that change it: picking the structure, registering it and its links, the delete, create-or-update and never-write-from-memory rules, runtime kinds, request-path reads, boot loading, the live-store primitives and the tests each change needs. This is the skill "Data lives in the live store" points at.

### `/investigate-issue <issue-id>`
Investigate a GitHub issue from `maximhq/bifrost`. Fetches issue details, classifies by type/area, searches codebase, traces dependencies, analyzes side effects, plans the required regression tests (unit/harness/LLM/MCP/E2E), and presents an implementation plan with per-change approval gates.

### `/resolve-pr-comments <pr-number>`
Systematically address unresolved PR review comments. Uses GraphQL to get unresolved threads, presents each with FIX/REPLY/SKIP options, collects fixes locally, and only posts replies **after code is pushed** to remote.

---

## Common Workflows

### Modify chat completions across all providers
1. Change types in `core/schemas/chatcompletions.go`
2. Update converter functions in each provider's `chat.go`
3. If streaming affected, update `framework/streaming/` (accumulator, delta copy)
4. Run `make test-core` (all providers)
5. Add/extend unit tests and a provider-harness regression case (see Testing section)

### Add a new field to API responses
1. Add to schema type in `core/schemas/`
2. Map in provider response converter (`ToBifrost*Response`)
3. Handle in streaming accumulator if applicable
4. Update HTTP handler if field needs special serialization
5. Update `transports/config.schema.json` if configurable
6. Add/extend unit tests and a provider-harness regression case (see Testing section)

### Document a write route in the OpenAPI spec
1. Edit the YAML sources under `docs/openapi/`, never the bundles
2. Document every answer the handler can send: the 500 of a write saved but not applied (`$ref: "#/components/responses/SavedNotApplied"`), except a write that returns a value shown once (a rotated key, a webhook secret), which answers 2xx with the value and `loaded: false` instead (a bulk rotation answers `loaded` as a map from each rotated key's ID to whether memory followed it); the `loaded` field on an answer that carries one; and the 404 the route answers when the row it names is missing
3. Rebuild `openapi.json` and `openapi-oss.json` with `cd docs/openapi && python3 bundle.py`, then run `python3 spec_invariants_test.py` there

### Add a new plugin
1. Create `plugins/<name>/` with its own `go.mod`
2. Implement `LLMPlugin`, `MCPPlugin`, or `HTTPTransportPlugin` interface
3. Add to `go.work`
4. Register in transport layer or Bifrost config
5. Add test targets to `Makefile`
6. Add unit tests, plus the end-to-end cases its wire-visible behaviour needs: MCP harness cases for MCP behaviour (an `MCPPlugin`, tool filtering, MCP logs), otherwise a provider-harness regression case (see the Testing section)

### Modify a UI feature
1. Find workspace page: `ui/app/workspace/<feature>/`
2. Check existing `data-testid` attributes — E2E tests depend on them
3. Add `data-testid` to new interactive elements
4. Put every user-visible string through i18n (see [UI i18n](#ui-i18n)) and run `cd ui && npm run i18n:check`
5. Run `make run-e2e FLOW=<feature>` to verify
6. If E2E tests break, use `/e2e-test sync` to update them

### Keep the reference docs in step with the code
- The Go SDK guide (`docs/quickstart/go-sdk/setting-up.mdx`) implements every `schemas.Account` method and states how many there are; a method added to or removed from the interface changes both, and the other Go SDK pages that implement the account follow
- Helm and deployment examples set only values the chart renders: never a value `values.schema.json` marks `deprecated`, but the setting its description names (`enforceAuthOnInference`, not the governance plugin's `is_vk_mandatory`)
- A page that documents a list of key IDs says what `["*"]` and an empty list cover, as `config.schema.json` does (rule 16), in its prose, its examples and the OpenAPI schema of the route that takes it; a page that documents config.json's `"version": 1` says that under it an empty or omitted virtual key `key_ids` list allows every key

---

## Key Files Quick Reference

| What | Where |
|------|-------|
| Main Bifrost struct & queuing | `core/bifrost.go` |
| Inference routing & fallbacks | `core/inference.go` |
| Provider interface (30+ methods) | `core/schemas/provider.go` |
| ModelProvider enum & context keys | `core/schemas/bifrost.go` |
| Plugin interfaces & pooled HTTP types | `core/schemas/plugin.go` |
| BifrostContext (mutable context) | `core/schemas/context.go` |
| Chat completion types | `core/schemas/chatcompletions.go` |
| Responses API types | `core/schemas/responses.go` |
| Object pool (prod + debug) | `core/pool/pool_prod.go`, `pool_debug.go` |
| Shared provider utils & SSE parsing | `core/providers/utils/utils.go` |
| Streaming accumulator | `framework/streaming/accumulator.go` |
| HTTP inference handler | `transports/bifrost-http/handlers/inference.go` |
| Governance handler | `transports/bifrost-http/handlers/governance.go` |
| Config schema (source of truth) | `transports/config.schema.json` |
| Pool debug profiler | `transports/bifrost-http/handlers/devpprof.go` |
| LLM test infrastructure | `core/internal/llmtests/` |
| MCP test infrastructure | `core/internal/mcptests/` |
| E2E test infrastructure | `tests/e2e/core/` |
| Docs navigation config | `docs/docs.json` |
| CI/CD workflows | `.github/workflows/` |

---

## Code Style

- **Go**: `gofmt`/`goimports`. No custom linter config.
- **TypeScript/React**: Oxfmt. TanStack Router.
- **JSON tags**: `snake_case` matching provider API conventions.
- **Error strings**: Lowercase, no trailing punctuation (Go convention).
- **Provider types**: Prefixed with provider name in PascalCase (`AnthropicChatRequest`, `GeminiEmbeddingResponse`).
- **Converter functions**: Pure — no side effects, no logging, no HTTP.
- **Pool names**: Descriptive string passed to `pool.New()` (e.g., `"channel-message"`, `"response-stream"`).
- **Context keys**: Use `BifrostContextKey` type. Custom plugins should define their own key types to avoid collisions.
- **Struct comments**: Keep struct field comments to a short trailing one-liner (or none). Long multi-line explanations do not belong inside struct definitions; put the rationale in the doc comment of the function that uses the field, or in the package doc.
- **Comments describe the code, not the issue that prompted it**: a comment or godoc says what the code does and why, in terms that hold for every input it handles. Never quote the bug report, PR or review thread, the customer, client, test prompt or values that exposed the problem, and never write "fixes the X issue" or "previously this did Y". That history belongs in the commit message and PR. Test names and test comments name the behaviour they check, not the incident that reproduced it.
- **Go filenames**: No underscores. The only permitted underscore is the `_test.go` suffix. Examples: `pluginpipeline.go`, `pluginpipeline_test.go` — never `plugin_pipeline.go` or `plugin_pipeline_race_test.go`. Concatenate words (lowercase, no separators) for multi-word filenames.

# Frontend Code Guidelines & Patterns

This document defines the standards, structure, and best practices for writing frontend code in this project.

---

## Tech Stack

- **React** (with Vite)
- **TypeScript**
- **@tanstack/react-router** (type-safe routing)
- **Tailwind CSS v4**
- **Radix UI** (primitives)
- **Local UI component library** (`ui/components/ui/`) built on Radix primitives

---

## Folder Structure

```text

/ui
├── app                # Routes & pages
├── components        # Shared components
│   └── ui            # Core design system components
├── hooks             # Custom React hooks
├── lib               # Utilities, helpers, shared logic
└── app/enterprise    # Enterprise-specific code (via symlink)

```

### Rules

- All frontend code must live inside `/ui`
- Routes and pages → `ui/app`
- Shared/reusable components → `ui/components`
- Core UI primitives → `ui/components/ui`
- Utilities and libraries → `ui/lib`
- Custom hooks → `ui/hooks`

---

## Libraries & Usage

### Core Libraries

- `react` → UI library
- `typescript` → Type safety
- `tailwindcss` → Styling
- `@tanstack/react-router` → Routing

### UI & Visualization

- `@radix-ui/react-*` → UI primitives
- `ui/components/ui/*` → Project's Radix-based component system
- `recharts` → Charts
- `monaco-editor` → Code editor

### Utilities

- `date-fns` → Date/time formatting
- `nuqs` → Query param state management

### Tooling

- `Oxfmt` → Code formatting
- `vitest` → Testing

---

## Routing Convention

For every new route:

```text

ui/app/<route-name>/
├── layout.tsx   # Route definition using createFileRoute
├── page.tsx     # Page content
└── views/       # Optional: route-specific components

```

### Rules

- Folder name must match route name
- Always use `createFileRoute` in `layout.tsx`
- `page.tsx` should only handle composition (not heavy logic)
- Route-specific components go inside `views/`

---

## Component Guidelines

### Reusability First

- Always check if similar components/functions already exist
- Prefer extending or refactoring existing code over duplication
- Only create new components if reuse is not feasible

---

### Component Placement

- Shared → `ui/components`
- Route-specific → `views/` inside route folder

---

### Entity Selectors — never hand-roll an entity picker

Any UI that lets a user pick an existing entity (virtual key, team, customer, user, business unit, …) **must** go through `ui/components/entitySelectors/`. Do not build a new `Select`/`Combobox` + `useState` + debounce + fetch stack for this — that pattern was already duplicated across surfaces and consolidated here.

**Use an existing selector** — import it and pass one of the three modes:

```tsx
import { VirtualKeySelector } from "@/components/entitySelectors/virtualKeySelector";

<VirtualKeySelector value={id} onChange={setId} fallbackOption={{ value: row.id, label: row.name }} />   // single
<VirtualKeySelector multiple value={ids} onChange={setIds} />                                            // multi (chips inside the control)
<VirtualKeySelector mode="add" onSelect={(o) => appendRow(o)} />                                         // fire-and-forget add
```

Available today: `virtualKeySelector`, `teamSelector`, `customerSelector` (OSS); `userSelector`, `businessUnitSelector` (enterprise — reached via registry, see below).

**Always pass `fallbackOption` / `fallbackOptions`** when editing an existing row. Selectors fetch nothing until the popover opens, so a preselected id renders as a raw UUID otherwise.

**Adding a selector for a new entity** — write a thin wrapper, never a new picker. Copy `customerSelector.tsx` (the simplest one) and change only what genuinely differs: the list query, the by-id label resolver, and the label/description fields. The wrapper must:

1. Call `useEntitySelectorSearch()` for open/search/debounce state, and pass `skip` to the RTK Query hook — nothing is fetched until the picker opens.
2. `useMemo` the `options` array. Multi mode feeds it to react-select as `defaultOptions`, which re-syncs on identity change and will loop if the identity churns.
3. Ship a `LabelResolver` component (`EntityLabelResolverProps`) that fetches one entity by id and calls `onResolved` — this is what keeps selected-but-unfetched ids from rendering as UUIDs.
4. Type its props as `OwnProps & EntitySelectorModeProps` and extend `EntitySelectorCommonProps`, so all three modes and the shared prop surface come for free.
5. Default `limit` to `ENTITY_SELECTOR_PAGE_SIZE`; expose a `filters` prop only if the endpoint supports server-side scoping.
6. Search is **server-side** — never fetch a page and filter it client-side.

Do not edit `entitySelector.tsx` to accommodate one surface. It only carries behaviour identical across every entity; per-entity differences belong in the wrapper, per-surface differences in props (`trigger`, `triggerClassName`, `excludeIds`, `noPortal`, `className`).

**OSS ↔ enterprise placement.** `entitySelector.tsx` and any selector whose API is OSS live in `ui/components/entitySelectors/`. A selector for an enterprise-only API lives in `bifrost-enterprise/enterprise-ui/app/components/entitySelectors/` and OSS must never import it directly — OSS reaches it through a runtime registry (`ui/lib/registries/userPicker.tsx`, `ui/lib/registries/modelLimitScopes.tsx`), with an empty fallback under `ui/app/_fallbacks/enterprise/` so OSS-only builds simply hide the option. Keep single mode prop-compatible with the registry contract (`{ value, onChange, disabled, fallbackOption }`) so the selector can be registered as-is.

---

### Provider and model pickers — always `ProviderSelector` / `ModelSelector`

Every provider or model picker goes through `ui/components/ui/providerSelector.tsx` or `modelSelector.tsx`. Never hand-roll a `Select` over `VisibleProviderNames`, a `Combobox` over `useGetProvidersQuery`, or a search box over `useGetModelsQuery`: these already carry provider icons and labels, server-side model search with paging, deprecated demotion, a pinned "Selected" row for a value no longer in the list, and multi-mode chips.

```tsx
<ProviderSelector value={p} onChange={setP} />                              // single
<ProviderSelector multiple value={ps} onChange={setPs} />                   // multi
<ProviderSelector mode="add" onSelect={add} trigger={<Button>Add</Button>} /> // fire-and-forget
<ModelSelector provider={p} value={m} onChange={setM} allowCustomModel />
```

- `source` on `ProviderSelector`: `"configured"` (default, what the user set up), `"catalog"` (everything Bifrost supports, for add flows), `"values"` (a list from elsewhere, e.g. analytics labels that may name a deleted provider).
- Scope models with `provider` / `keys` / `vks`; `baseModelsWithoutProvider` collapses duplicates when no provider is picked, `allowCustomModel` accepts a name off-catalog, `unfiltered` bypasses the provider's model pool.
- Rows outside the source list go in `extraOptions` (above), `footerOptions` (below), or `allOption` for an "All Providers" sentinel. `ALL_MODELS_OPTION` is exported for the `*` row. Never merge them into the fetched array yourself.
- They own fetch, search, paging and reset. No parent `useState` mirror, debounce, or refetch-on-open.
- Per-surface differences are props, not forks: `size="sm"`, `contentWidth`, `noPortal` (inside a sheet), `className`, `inputId` / `ariaDescribedBy` / `ariaInvalid`, `data-testid`, `optionTestId`, `contentTestId`. For selectability use `getOptionState` (model) or `disabled` + `disabledReason` on an option (provider). Anything new is a prop defaulting to today's behaviour.
- Pure helpers live in `providerSelector.utils.ts` with a case in `providerSelector.test.ts`, since the components pull in the store.

---

### JSX & Rendering

- Avoid deeply nested conditional rendering
- Break complex UI into smaller components
- Keep components readable and maintainable

---

### Lists & Keys

- Always use **stable, unique keys**
- Never use array index as key (unless unavoidable)

---

## React Best Practices

- Avoid unnecessary or unstable dependencies in hooks
- Prevent infinite loops in `useEffect`
- Keep dependency arrays accurate and minimal
- Prefer derived state over duplicated state

---

## State Management

### Priority Order

1. Query Params (`nuqs`) → for persistent/shareable state
2. Local State → for UI-only state
3. Redux → only when truly necessary

---

### Query Params (`nuqs`)

- Use for state that should persist across refresh/navigation
- Use proper parsers like `parseAsString` or `parseAsInteger`
- Do NOT mix query param state with local/redux state
- Follow a single consistent pattern across the codebase

---

### Redux

- Use only when global/shared state is required
- Avoid unnecessary slices
- Prefer simpler alternatives when possible

---

### RTK Query (`@reduxjs/toolkit/query`)

- Use for API calls and caching
- Use **granular tags** for cache invalidation
- Avoid invalidating entire datasets unnecessarily
- Implement **optimistic updates** where applicable

---

## Forms

We use:

- `react-hook-form`
- `zod v4` (for schema validation)

### Rules

- Always define a Zod schema
- Include meaningful validation messages
- Prefer **inline field errors** (not toast notifications)
- Use `refine` / `superRefine` for complex validation
- Store schemas in: `ui/lib/types/schemas.ts`

---

## Tables

- Use `@tanstack/react-table` **only for large/complex datasets**
- For simple tables → build custom lightweight components
- Prioritize performance over abstraction

---

## ⚡ Performance Guidelines

- Lazy load heavy or rarely-used libraries
- Avoid unnecessary re-renders
- Split large components into smaller ones
- Keep bundle size minimal

---

## Dependency Rules

- Do NOT add new dependencies unless absolutely necessary
- Always pin exact versions (no `^` or `~`)
- Prefer existing libraries in the codebase

---

## UI i18n

Every user-visible string in `ui/` goes through i18next. That covers JSX text, text props (`label`, `placeholder`, `title`, `description`, `tooltip`, `aria-label`, `alt`), toasts, zod validation messages, and `label`/`title`/`description` fields in option, tab and column arrays.

- In components: `const { t } = useTranslation("<ns>")`. Outside React: `i18n.t("key", { ns: "<ns>" })` from `@/lib/i18n`. Never write `"ns:key"`; `nsSeparator` is off.
- Keys are typed against `ui/locales/en`, so an unknown key fails `npm run typecheck`. Do not cast `t` to get around it.
- Namespaces: `common` (shared verbs, entity names, `validation.*`, `apiErrors.*`), `shell` (nav and layout), `login`, `observability` (logs, metrics, traces), `models` (providers, routing, pricing), `mcp`, `governance` (virtual keys, budgets, teams), `config` (settings). Reuse an existing `common` key before adding a new one.
- Adding a key: add it to `locales/en/<ns>.json` and to every other locale directory (de, es, fr, it, ja, ko, pt, ru, zh-CN, zh-TW) with a real translation, not the English text. Keep the same `{{placeholders}}`, the same `<Trans>` tags (`<b0>`, `<code1>`) and the same array lengths. Edit catalogs surgically; never re-serialize a whole file by hand.
- One whole sentence per key. Interpolate values (`t("deleted", { name })`); never concatenate translated fragments or build sentences with `+`.
- Plurals: `key` plus `key_other` in English, and pass `count`. Russian also needs `_few` and `_many`.
- Inline markup goes through `<Trans>` with indexed components rather than splitting a sentence into several keys.
- Static config arrays store a `labelKey` and translate at render time. Template keys (`` t(`x.${v}`) ``) are fine only when `v` is a typed union.
- Zod messages must stay lazy so they follow a language switch: `.min(1, msg("validation.nameIsRequired"))` with `msg` from `@/lib/i18n/validationMessage`, and `message: i18n.t("validation.…")` inside `superRefine`/`addIssue`. A string literal is resolved once, in English.
- Dates and numbers follow the UI language: pass `getLocale()` to `toLocaleString`, `toLocaleDateString`, `toLocaleTimeString` and `Intl.*`, and `dateFnsLocale(getLocale())` to date-fns calls that print words or AM/PM. Never hardcode `"en-US"`.
- Do not translate provider or model names, API field names, code samples, log payloads, or the dev-only pages (`app/pprof`, `components/devProfiler.tsx`). Mark an intentional literal with `// i18n-ignore` (or `{/* i18n-ignore */}`) on the same line or the line above, with a short reason.
- New namespace: create the JSON file in every locale directory, then import the English file and add the name to `NAMESPACES` in `ui/lib/i18n/resources.ts`. Other languages load lazily through `import.meta.glob`, so they need no registration.
- New language: add the folder under `ui/locales/` (and `enterprise-ui/app/locales/` in the enterprise repo), an entry in `SUPPORTED_LOCALES` in `ui/lib/i18n/index.ts`, and a date-fns locale in `ui/lib/i18n/dateLocale.ts`.

Before finishing UI work, run from `ui/`:

```bash
npm run i18n:check                 # hardcoded strings, validation messages, catalog parity; CI runs this
npm run i18n:check -- app/workspace/logs   # limit the literal scan to the paths you touched
npm run i18n:check -- --unused     # optional: English keys nothing references
```

It must exit 0. The `ui-i18n` workflow fails a pull request otherwise.

---

## TypeScript Guidelines

- Avoid using `any` unless absolutely unavoidable
- Prefer strict typing and inference
- Define reusable types in shared locations

---

## Code Quality & Formatting

After writing code, format only the files you changed:

```bash
cd ui && npm run format:changed          # oxfmt on files changed against HEAD, plus untracked ones
cd ui && npm run format:changed:check    # same set, check only
```

Do not run `npm run format` or `npm run format:check` across the tree. The committed files were not all formatted with the same oxfmt version, so a repo-wide run rewrites unrelated files that then have to be reverted. If a formatter run touched files outside your change, restore them with `git checkout -- <file>` before committing.

Then verify the build and the i18n check:

```bash
cd ui && npm run build
cd ui && npm run i18n:check
```

* Code must pass formatting, build and i18n checks
* Follow consistent naming and structure conventions

---

## Anti-Patterns to Avoid

* Duplicate components without considering reuse
* Mixing multiple state management approaches unnecessarily
* Overusing Redux
* Using unstable hook dependencies
* Adding heavy libraries for simple use cases
* Poorly structured or deeply nested JSX

---

## Summary

* Prioritize **reusability, performance, and consistency**
* Follow **strict folder structure and routing conventions**
* Use **the right tool for the right problem**
* Keep code **simple, predictable, and maintainable**
