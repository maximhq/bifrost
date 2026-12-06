# IMPLEMENT.md — twsl OSS-style edition layer

Status: **partially applied**. The OSS seams, the `twsl/` edition layer and the `twsl-plugins/`
module skeleton are in the tree (§4.1, §4.2, §5); feature code moves in as it is built.

This document is the blueprint for adding your own features on top of Bifrost while keeping maximum
compatibility with the existing OSS structure. The idea is the same on both sides of the stack: keep
every private feature in **one injected folder** instead of scattering edits through `core/`,
`framework/`, `transports/` and `ui/`, and connect it through the **seams the codebase already
provides** — plugin interfaces and hook variables in Go, alias paths, runtime registries, the store
and the locale catalogs in the frontend.

The injected folder is in the tree today. `ui/app/twsl/` is a real, committed directory wired into
`ui/tsconfig.json` ahead of `ui/app/_fallbacks/enterprise/`, so anything implemented under
`ui/app/twsl/` overrides the fallback OSS implementation. There is no build flag: the frontend is
built from the twsl tree as long as that directory is present, and the fallback tree stays as the OSS
baseline and the contract every injected module must match.

The code can move to a separate repository later and use the upstream
`ui/app/enterprise` symlink path directly instead of an in-tree directory; for now everything stays
in this repository. The same aliases then point at the symlink when it exists and at the fallbacks
when it does not — that is when a checkout produces an OSS-only frontend build (§1.1). Until then,
an OSS-only frontend build from this checkout is not available; deleting the folder is not a
supported workflow.

The Go side is independent and split by reusability. Pure plugins live in `twsl-plugins/`; anything
that needs the edition server lives in `twsl/` (the composition root, routes, tables, migrations and
auth). No OSS module imports either module, so an OSS `GOWORK=off` build cannot pull the edition in.
The point of the split is reviewability and rebases: your features are grouped in two places by what
they depend on, upstream files stay untouched except for narrow seams, and registration goes through
the same contracts the built-in features use.

It has two parts:

- **Part A — Go backend** (§1-§10): the edition module, plugin factories, and OSS seams.
- **Part B — Frontend** (§B1-§B9): the injected `@twsl` path, fallback replacement, runtime
  registries, store/API injection, and locale injection.

---

## 1. Goal and invariants

1. **Two injected folders, split by reusability.** Pure plugins live in `twsl-plugins/`; the edition
   layer lives in `twsl/`. Both are leaf Go modules at the repo root, not edits scattered through
   `core/`, `framework/`, `transports/`, and `plugins/`. A plugin belongs in `twsl-plugins/` only
   when it could run on an unmodified Bifrost: it depends on `core/schemas` (and framework
   interfaces), implements a plugin hook interface, and needs no transport edit, route or OSS seam of
   its own. Anything that needs the edition server, a private route, a table, a migration or an auth
   chain belongs in `twsl/`.
2. **OSS stays compilable and behaviourally identical.** The OSS tree may contain only *seams*
   (interfaces, hook variables, exported fields, registries) and their **no-op defaults**. No OSS
   file may import `twsl-plugins/` or `twsl/`.
3. **Registration, not forking.** twsl features register themselves at boot, the same way the
   frontend's `@enterprise/lib/registrations/*` side-effect modules call `register*` at module load.
4. **Plugins for request-path behaviour.** Self-contained features are ordinary in-process Go
   plugins (`schemas.BasePlugin` + hook interfaces), not `.so` files.
5. **Explicit seams for everything else.** Routes, database tables/migrations, auth middleware,
   handler resolvers, and the UI shell go through the exported server seams, not through plugins.
6. **Cost rule still applies.** A hook added to the request path ships with a `Benchmark*` run with
   `-benchmem` and must add only a nil/empty check to requests that do not use the feature.
7. **Upstream contributions go straight into OSS source.** A fix or feature meant for every Bifrost
   user is written directly in `core/`, `framework/`, `transports/`, `plugins/` or `ui/` and can be
   sent upstream as-is. `twsl-plugins/`, `twsl/` and `ui/app/twsl/` hold edition-only code; OSS-side
   edits are limited to narrow seams with no-op defaults (§4). See §1.2.

### 1.1 Edition lifecycle — in-tree now, separate repository later

| Phase | Frontend source | How it is selected | Fallback tree |
|---|---|---|---|
| Now | `ui/app/twsl/` is a real, committed directory | injected in `ui/tsconfig.json` ahead of `_fallbacks/enterprise`; Vite/Vitest aliases point at the same root | always present as the baseline; anything implemented in `ui/app/twsl/` overrides it |
| Later | twsl code lives in another repository, symlinked into `ui/app/enterprise` (upstream layout) | the same aliases resolve to the symlink when present, to `_fallbacks/enterprise` when absent | a checkout without the symlink builds the OSS UI |

Rules that follow from this:

- There is no build flag and no opt-out while `ui/app/twsl/` is committed. The frontend built from
  this checkout is the twsl edition; the fallback tree is the OSS implementation that twsl layers
  over, not a second build mode.
- `ui/tsconfig.json` lists `app/twsl/*` first and `_fallbacks/enterprise/*` second. TypeScript takes
  the first existing path, so any module present under `app/twsl/` overrides the fallback with the
  same relative path. Keep the fallback exports and props in sync — they are the contract each
  injected module must satisfy.
- Vite and Vitest resolve the aliases to the injected root so the runtime matches typecheck.
  `BIFROST_IS_ENTERPRISE` is the resulting compile-time define; with `app/twsl/` in the tree it is
  true (§B2).
- Moving to a separate repository changes only where the injected source lives — on-disk directory
  today, `app/enterprise` symlink tomorrow. No consumer import changes, and a checkout without the
  symlink falls back to the OSS UI automatically (§B2).
- The Go side is unaffected: no OSS module imports `twsl-plugins/` or `twsl/`, and `go.work` only
  includes them when `setup-workspace` finds their `go.mod` (§4.3). `GOWORK=off` builds never see
  them.

### 1.2 Where a change goes — upstream contribution vs edition code

Choose the location by who the change is for, before writing any code:

| Change | Where it lives | Why |
|---|---|---|
| Fix or feature useful to every Bifrost user, intended for upstream | The OSS source itself: `core/`, `framework/`, `transports/`, `plugins/`, `ui/` | It ships in the OSS build and goes upstream as an ordinary diff |
| A narrow hook or no-op default that lets twsl register a feature | OSS source, seam only (§4) | The seam belongs to the upstream contract; no OSS file may import `twsl-plugins/` or `twsl/` |
| twsl-only behaviour that needs the edition server: private routes, tables, migrations, auth, branding | `twsl/` (Go) and `ui/app/twsl/` (frontend) | Private features stay in injected folders so rebases stay clean |
| A plugin that runs on unmodified Bifrost: guardrails, policy, header translation, observability | `twsl-plugins/` | It needs no OSS edit and can be reused by any Bifrost build |
| A UI component replacing an OSS fallback | `ui/app/twsl/` at the same relative path | Injection is by path; the OSS fallback remains the contract |

Rules that follow:

- If you would be comfortable opening an upstream PR for it, write it in the OSS tree. Do not put it
  in `twsl-plugins/`, `twsl/` or `ui/app/twsl/` "for now" and plan to extract it later — that turns a
  contribution into a rebase.
- An OSS contribution carries no edition dependency: no `@twsl` imports, no `twsl-plugins`/`twsl`
  module references, no `BifrostContextKeyIsEnterprise` checks, and no assumption that an edition
  registry has been filled. It must work with the no-op defaults in place.
- A seam is not a contribution. Add one only when edition code genuinely needs a hook that does not
  exist, keep it a nil/empty default, and prove with a test that OSS behaviour is unchanged (§4.4).
- The dependency is one-way: edition code may consume OSS contributions, OSS code must never consume
  edition code. The only doors across the boundary are the typed seams — `@enterprise/*` aliases,
  registries, hook variables, and the `BootstrapOption`s.

---

## 2. What the code shows today

### 2.1 The frontend pattern (the thing to copy)

The frontend combines three mechanisms:

- **Injected folder / alias.** Upstream, `ui/app/enterprise` is a symlink to the external
  `bifrost-enterprise` checkout; here the injected folder is a **real directory**, `ui/app/twsl/`,
  kept directly in the tree and injected in `ui/tsconfig.json`. `@enterprise/*` resolves to
  `app/twsl/*` first, then `app/_fallbacks/enterprise/*` (`ui/tsconfig.json:18-20`,
  `ui/vite.config.mts:37-45`, `ui/vitest.config.ts:6,13`), so anything implemented in `ui/app/twsl/`
  overrides the OSS fallback. Vite keeps `preserveSymlinks: true` for compatibility with the
  upstream layout; it has no effect on a real directory. The later plan is to move the code into
  another repository and use the `app/enterprise` symlink path directly.
- **No-op fallbacks.** `ui/app/_fallbacks/enterprise/lib/registrations/*.ts` are empty side-effect
  modules (`export {}`), and the component fallbacks are placeholder views/reducers/RBAC stubs.
- **Runtime registries.** `ui/lib/registries/*.tsx` own a typed contract plus `registerX`/`getX`
  with a safe default: `userPicker.tsx:38`, `modelLimitScopes.tsx:94`, `entityGovernance.tsx:38`,
  `logs.tsx:23`, `dashboard.tsx:33`, `liveNotices.tsx:39`, `mcpClientAccessGrants.tsx:44`.
  OSS consumers side-effect-import `@enterprise/lib/registrations/<name>` and read through the
  getter. Enterprise replaces the registration module, which calls `register*` at module load.
- `process.env.BIFROST_IS_ENTERPRISE` (`ui/vite.config.mts:49`) is the compile-time edition flag;
  with `app/twsl/` in the tree the Vite/Vitest aliases point there and the define is `"true"`.

The three portable ideas are: **narrow typed seam with safe default**, **registration at boot before
first use**, and **all implementations in one injected folder**.

### 2.2 Go already has most of the seams

The Go code was clearly written with a downstream edition in mind:

| Concern | Where |
|---|---|
| Edition flag | `core/schemas/bifrost.go:389` `BifrostContextKeyIsEnterprise`; checked in `transports/bifrost-http/server/plugins.go:277,302` and `server/server.go:3939,4033`. Enterprise replaces prompts/governance/auth. |
| Enterprise plugin skip list | `server/server.go:73-78` (`datadog`, `bigquery`, `pubsub`, `kafka`), used at `plugins.go:418-421`. This is the existing optional connector pattern via `.so`. |
| Plugin creation | `plugins.go:49` `InstantiatePlugin`, `plugins.go:99-213` name→constructor switch, `plugins.go:258-385` fixed load order, `lib/config.go:9715` `ReloadPlugin`, `lib/config.go:9787` `SetPluginOrderInfo`. |
| Plugin contracts | `core/schemas/plugin.go:312` `BasePlugin`, `:322-517` LLM/MCP/A2A/Relay/HTTPTransport, `:574` `ConfigMarshallerPlugin`, `:601` `ObservabilityPlugin`, `:536-544` placement, `plugin_native.go:21` short-circuits. |
| Route overrides | `server/server.go:83` `Managers`, `:97-99` `GovernanceRouteOverridesProvider`; `handlers/governance.go:334,1921` `GovernanceRouteOverrides` / `RegisterRoutesWithOverrides`. |
| Edition wiring fields | `server/server.go:143` `ShellRewriter`, `:171` auth middleware, `:181-220` OAuth2 extensions, quota/assignee/business-unit/Warp resolvers. |
| Cross-cutting hooks | `core/schemas/vault.go:14-36` vault hooks; `notification.go:72-83` publisher/resolver; `modelcaps.go:18` `SetCapabilityResolver`; `core/schemas/visibility.go` `VisibilityFilterProvider`; `framework/featureflags/registry.go:21-46` `EnterpriseOnly`/`EnterpriseDefault`; `framework/configstore/migrations.go:128` `RunSingleMigration`; `core/schemas/bifrost.go:306,432,435,440,465-484,516` enterprise-set context keys. |
| UI/MCP spec seams | `handlers/ui.go:23` `ShellRewriter`; `handlers/bifrostmcp.go:43,486` served-spec seam. |
| Modules | No `go.work` is committed. `Makefile:1913-1943` generates it from `./cli ./core ./framework ./transports`, every `plugins/*/go.mod`, and `tests/cmd/*/go.mod`; builds use `GOWORK=off` unless `LOCAL=1`. |

### 2.3 Why the frontend trick cannot be copied literally

- Go has no import alias with fallback and no runtime module substitution.
- `go build ./...` does not reliably walk symlinked package directories.
- A build-tag stub pair would mean maintaining two copies of every exported symbol.
- `internal/` packages cannot be imported from a separate module (that is why
  `core/network/proxytest/proxytest.go:12` was moved out of `internal/` "so bifrost-enterprise can
  reuse it").

The Go equivalent is therefore: **a leaf module + explicit registration from its `init()`/main**,
with OSS-side no-op defaults. That preserves all three frontend invariants and adds compile-time
safety.

---

## 3. Target layout

```
<repo>/
├── core/ framework/ transports/ plugins/ ui/     # untouched OSS (except the seams in §4)
├── Makefile                                       # + edition workspace injection and build-twsl (§4.3)
├── twsl-plugins/                                  # pure plugins (separate Go module)
│   ├── go.mod
│   └── plugins/
│       └── <feature>/plugin.go                   # schemas.BasePlugin + hook interfaces only
└── twsl/                                          # the edition layer (separate Go module)
    ├── go.mod
    ├── cmd/bifrost-http/main.go                   # composition root
    ├── boot/
    │   └── registrations.go                       # AfterPlugins + route registrar
    ├── handlers/                                  # twsl-only routes / route overrides
    ├── tables/  migrations/                       # config-store tables + gormigrate migrations
    └── auth/                                      # SCIM, RBAC, SSO, OAuth2Extensions
```

Both editions read the same `config.json`; edition plugins take their settings from their own
plugin entries there, through `lib.Config` (§5.5). `transports/config.schema.json` is not extended
for them.

The frontend counterpart is **not** a subfolder of either module for now: `ui/app/twsl/` is a real,
committed directory in the tree, injected in `ui/tsconfig.json` ahead of the fallbacks (§1.1, Part
B). The three halves are independent: the Go modules are opt-in through `go.work`, while the
frontend half is active as long as the directory is present. The later move to a separate repository
and the `app/enterprise` symlink changes only the frontend source location.

Naming: module paths are placeholders — use something like `github.com/twsl/bifrost/twsl` and
`github.com/twsl/bifrost/twsl-plugins` and keep them consistent in `go.mod`, `go.work`, and imports.
`twsl` may import `twsl-plugins`; the reverse is forbidden (a pure plugin cannot depend on the
edition server).

---

## 4. OSS-side changes (keep this list small)

The edits in this section are seams: they exist only so edition code can register itself and stay
out of the OSS tree. A fix or feature you intend to contribute upstream is different — it goes
straight into the OSS source as an ordinary change, with no edition flag or registry dependency
(§1.2). Only add a seam here when no existing one reaches the feature.

### 4.1 No plugin factory registry — edition plugins load from `twsl/boot`

An earlier draft added a `RegisterPluginFactory` registry to the OSS plugin loader. It is not
needed: `lib.Config` already exports everything an edition needs to add a plugin after the OSS set
is loaded (`ReloadPlugin`, `SetPluginOrderInfo`, `SortAndRebuildPlugins`,
`UpdatePluginOverallStatus`), and `BootstrapWith(WithAfterPlugins(...))` runs before `bifrost.Init`
reads the plugin slices. Keeping this in `twsl/boot` leaves the OSS plugin loader, its switch and
its `config.json` handling untouched.

```go
// twsl/boot
func (e *Edition) AfterPlugins(ctx context.Context, s *bifrostServer.BifrostHTTPServer) error {
    plugin, err := factory(ctx, s.Config)
    if err != nil {
        return err
    }
    if err := s.Config.ReloadPlugin(plugin); err != nil {
        return err
    }
    s.Config.SetPluginOrderInfo(plugin.GetName(), &placement, &order)
    s.Config.UpdatePluginOverallStatus(plugin.GetName(), name, schemas.PluginStatusActive, nil,
        bifrostServer.InferPluginTypes(plugin))
    s.Config.SortAndRebuildPlugins()
    return nil
}
```

Consequences:

- Edition plugins are not in the OSS plugin switch and not known to the OSS `/api/plugins` routes.
  Their settings and enabled state come from their own `config.json` plugin entries (§5.5); a
  management API for them is a twsl route (§5.7).
- `pre_builtin` only for plugins that must run before governance/routing; everything else is
  `post_builtin`.
- No change to `core/` is needed: `bifrost.Init` already receives the sorted plugin slices from
  `server.Bootstrap`.

### 4.2 Boot composition hook — `transports/bifrost-http/server/server.go`

`Bootstrap` (`server.go:3692`) is monolithic: it loads plugins (`3782`), builds `bifrost.Init`
(`3837`), decides auth (`3939`), and calls `RegisterAPIRoutes(ctx, s, ...)` (`4008`). A downstream
main therefore cannot inject its own `Managers` implementation (needed for
`GovernanceRouteOverridesProvider`) or register plugins at the exact right moment.

Add an explicit option seam:

```go
type BootstrapOption func(*bootstrapOptions)

type bootstrapOptions struct {
    managers      Managers
    beforePlugins func(ctx context.Context, s *BifrostHTTPServer) error
    afterPlugins  func(ctx context.Context, s *BifrostHTTPServer) error
}

func WithManagers(m Managers) BootstrapOption { ... }
func WithBeforePlugins(f func(context.Context, *BifrostHTTPServer) error) BootstrapOption { ... }
func WithAfterPlugins(f func(context.Context, *BifrostHTTPServer) error) BootstrapOption { ... }

func (s *BifrostHTTPServer) BootstrapWith(ctx context.Context, opts ...BootstrapOption) error {
    // apply opts into local vars, then run the existing Bootstrap body with:
    //   opts.beforePlugins before s.LoadPlugins(ctx)
    //   opts.afterPlugins  after s.LoadPlugins(ctx), before bifrost.Init
    //   managers = opts.managers ?? s  at s.RegisterAPIRoutes(...)
    return s.bootstrap(ctx, options)
}
```

Keep `Bootstrap(ctx)` as a thin wrapper with no options, so OSS behaviour and every existing test
stay unchanged. Registration of factories/resolvers is still done from `init()`; the options only
handle *ordering* and *substitution* that cannot be expressed with `init()` alone.

### 4.3 Workspace injection and build target — `Makefile`

Extend `setup-workspace` (around `Makefile:1913-1943`) with the same auto-discovery used for plugins:

```make
@for edition_dir in ./twsl ./twsl-plugins; do \
    if [ -d "$$edition_dir" ] && [ -f "$$edition_dir/go.mod" ]; then \
        $(ECHO) "  Adding edition module: $$edition_dir"; \
        go work use "$$edition_dir"; \
    fi; \
done
```

Add a `build-twsl` target next to `build` that compiles the edition composition root with the
workspace active, so it builds against this checkout's OSS modules rather than registry versions:

```make
build-twsl: ## Build the twsl edition server (run make setup-workspace first)
	@mkdir -p ./tmp
	@cd twsl && go build -o ../tmp/bifrost-http-twsl ./cmd/bifrost-http
```

Do **not** add `twsl/` or `twsl-plugins/` to `cleanup-enterprise` — that target only removes the
legacy UI link, and both folders hold real source. Deleting a folder is not a build mode: it just
removes that code from this checkout. When the code later moves to a separate repository, use the
`app/enterprise` symlink and keep `cleanup-enterprise` scoped to that link (§B2). Keep `GOWORK=off`
builds working: they must not reference either module.

### 4.4 Keep the existing no-op defaults

Do not change these when adding twsl code — they are the OSS half of the contract:

- `enterprisePlugins` skip list (`server.go:73`) and the silent skip at `plugins.go:418`.
- `BifrostContextKeyIsEnterprise` gates at `plugins.go:277,302` and `server.go:3939,4033`.
- nil hook variables in `core/schemas/vault.go`, `notification.go`, `modelcaps.go`, and the
  `EnterpriseOnly` flag behaviour in `framework/featureflags`.
- fixed built-in lists at `lib/config.go:145-185`.

If a new seam is needed, add it with a nil/empty default and a test proving OSS behaviour is
unchanged. That is the Go analogue of `export {};`.

---

## 5. The two Go modules

### 5.1 `twsl-plugins/go.mod` — pure plugins

```go
module github.com/twsl/bifrost/twsl-plugins

go 1.27.4

require (
    github.com/maximhq/bifrost/core v1.x
    github.com/maximhq/bifrost/framework v1.x
)
```

No `transports` requirement: a package here that needs `lib.Config` or a route belongs in `twsl/`
instead. The module may be empty (a `doc.go` and a README) until the first pure plugin lands.

### 5.2 `twsl/go.mod` — the edition layer

```go
module github.com/twsl/bifrost/twsl

go 1.27.4

require (
    github.com/maximhq/bifrost/core v1.x
    github.com/maximhq/bifrost/framework v1.x
    github.com/maximhq/bifrost/transports/v2 v2.x
    github.com/twsl/bifrost/twsl-plugins v0.0.0 // only when it imports one
)
```

With `go.work` present, resolution is local; without it neither module is built. `twsl` may import
`twsl-plugins`; the reverse is forbidden, because a pure plugin must keep running on an unmodified
Bifrost.

### 5.3 `twsl/cmd/bifrost-http/main.go` — composition root

Mirror `transports/bifrost-http/main.go:106-167`, keeping the edition thin:

```go
func main() {
    flag.Parse()
    // same flags/logger setup as OSS main

    s := bifrostServer.NewBifrostHTTPServer(version, uiContent)
    // wire edition fields before Bootstrap:
    //   s.ShellRewriter = branding.Rewrite
    //   s.OAuth2Extensions = auth.NewOAuth2Extensions(...)
    //   s.<Resolver fields> = resolvers.New...
    //   s.<Warp reader fields> = warp.New...

    err := s.BootstrapWith(context.Background(),
        bifrostServer.WithRouteRegistrar(boot.RegisterRoutes),
        // bifrostServer.WithManagers(twslboot.NewManagers(s)),
        // bifrostServer.WithBeforePlugins(...), WithAfterPlugins(...),
    )
    if err != nil { /* log, exit */ }
    if err := s.Start(); err != nil { /* log, exit */ }
}
```

Blank-import `twsl/boot` for its `init()` side effects. The rule from the frontend registries
applies exactly: **all registration happens once, at load time, before any request is served**.

Do **not** set `BifrostContextKeyIsEnterprise` unless the edition replaces the OSS governance,
prompts and auth stack: OSS uses it to skip its own governance and prompts plugins
(`plugins.go:277,302`) and its auth middleware (`server.go:3939,4033`). An additive edition leaves
it unset and keeps the OSS stack.

### 5.4 `twsl/boot/registrations.go` — the Go equivalent of `@enterprise/lib/registrations/*`

```go
package boot

// Edition carries the edition's compiled-in plugins into the server's
// registration seams.
type Edition struct {
    plugins []pluginRegistration
}

func New() *Edition {
    e := &Edition{}
    // e.register("twsl-guardrails", guardrailsFactory, schemas.PluginPlacementPostBuiltin, 10)
    return e
}

// AfterPlugins adds edition plugins after the OSS set is loaded and before
// bifrost.Init reads the plugin slices.
func (e *Edition) AfterPlugins(ctx context.Context, s *bifrostServer.BifrostHTTPServer) error {
    // ReloadPlugin → SetPluginOrderInfo → UpdatePluginOverallStatus → SortAndRebuildPlugins
}

// RegisterRoutes adds edition routes after the OSS route table.
func (e *Edition) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
    // h, err := handlers.New...
    // if err != nil { return }
    // h.RegisterRoutes(r, middlewares...)
}
```

Cross-cutting hooks (vault, capability resolver, feature flags) that must be set before any
request can keep an `init()`; plugin and route registration go through the methods above so they
see the loaded config.

Register each seam in exactly one place. Keep a short comment per registration naming the OSS seam
it fills; that is how the frontend fallback comments document their contract.

### 5.5 Edition settings — `config.json` plugin entries

Edition settings live in the same `config.json` the OSS server reads, under the plugin entry for
the feature. `lib.Config` already carries the decoded entries, so no OSS config type or schema is
extended and no separate edition file is loaded:

```json
{
  "plugins": [
    { "name": "guardrails", "enabled": true, "config": { "block": ["pii"] } }
  ]
}
```

```go
for _, entry := range cfg.PluginConfigs {
    if entry == nil || entry.Name != guardrails.PluginName || !entry.Enabled {
        continue
    }
    settings, err := server.MarshalPluginConfig[guardrails.Settings](entry.Config)
    if err != nil {
        return nil, err
    }
    // ...
}
```

Rules:

- An absent entry leaves the feature on with its defaults; `enabled: false` skips it.
- A malformed entry's config fails startup.
- Do not add edition-only top-level keys to `config.json` or extend `transports/config.schema.json`.
- A feature that owns stored state keeps its seed in its plugin entry and its live document in the
  edition's config-store table.

### 5.6 Pure plugins — `twsl-plugins/plugins/<feature>/plugin.go`

A pure plugin takes its own config and the interfaces it needs; it never imports `transports/...`.
The adapter that turns `*lib.Config` into that config is a small factory in `twsl/`, registered
from `boot`.

```go
package guardrails

type Plugin struct {
    schemas.MCPPluginNoOpHooks // if only some hooks are needed
    // dependencies captured at construction, no per-request state
}

func New(cfg Config, logger schemas.Logger) (*Plugin, error) {
    return &Plugin{ /* ... */ }, nil
}

func (p *Plugin) GetName() string { return "twsl-guardrails" }
func (p *Plugin) Cleanup() error  { return nil }

func (p *Plugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
    return nil // routing-phase work
}

func (p *Plugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (
    *schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error,
) {
    // short-circuit with LLMPluginShortCircuit when the feature decides to block
    return req, nil, nil
}

func (p *Plugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (
    *schemas.BifrostResponse, *schemas.BifrostError, error,
) {
    return resp, err, nil
}
```

Rules for these packages:

- A package belongs here only if it compiles without `transports/`. If it needs `lib.Config`,
  a route, a store handle from the edition, or a handler, move it to `twsl/`.
- The factory adapter in `twsl/boot` reads its settings from its `config.json` plugin entry with
  `server.MarshalPluginConfig` (and any OSS handles from `*lib.Config`) and calls the pure
  constructor; the plugin itself never sees `lib.Config` or the config file.
- Pick the narrowest interface that reaches the feature. Use `HTTPTransportPlugin` for
  header/body/auth translation, `LLMPlugin` for inference behaviour, `MCPPlugin`/`A2APlugin`/
  `RelayPlugin` for those surfaces, `ObservabilityPlugin` for async export.
- `PluginPlacement`: `pre_builtin` only when the feature must precede governance/routing;
  otherwise `post_builtin`. Register with an explicit order so it is deterministic.
- No `.so` for features compiled into the binary. Keep `.so` only for optionally loaded connectors;
  those stay in `enterprisePlugins` (`server.go:73`) and use `PluginConfig.Path` with the loader at
  `framework/plugins/soloader.go:70`.
- Never put stream-sized state in `BifrostContext`; store an ID and keep buffers in a manager keyed
  by `RequestID` (same rule as `framework/streaming.Accumulator`).
- Every request-path hook needs `Benchmark*` with `-benchmem` in the feature's `_test.go`, and the
  disabled path must be a nil/empty check only.

### 5.7 Routes and handlers

Plugins cannot register routes. For twsl-only endpoints:

- Extend `handlers.GovernanceRouteOverrides` / implement the route registrar passed through
  `GovernanceRouteOverridesProvider` (`server.go:97`) to replace governance route families where
  twsl's model differs (teams, customers, access profiles, users).
- Add genuinely new routes in `twsl/handlers/` and register them in the composition root
  through `BootstrapWith(WithRouteRegistrar(...))`, using `lib.ChainMiddlewares` and the same
  `apiMiddlewares`/`inferenceMiddlewares` chains OSS uses. Never duplicate a method/path that OSS
  already registers.
- Handlers must follow the repo's handler/manager split: handlers do DB work, managers make the live
  store follow it, constructors return `(handler, error)` and refuse missing dependencies.
- Config-JSON sections used by twsl must exist in `transports/config.schema.json` (source of truth)
  even if OSS does not act on them; see the `enterprise-only` fields list maintained by
  `.claude/skills/schemasync/main.go:68-90`.

### 5.8 Database tables and migrations

- Define twsl tables in `twsl/tables/` and migrations in `twsl/migrations/`; register
  them through the downstream-migration seam `framework/configstore/migrations.go:128`
  `RunSingleMigration` and the retry options in `framework/configstore/storeoptions.go`
  `MigrationLockRetryOptions`.
- Do not write configuration to the database from live-store contents; a partial update merges onto
  a database read.
- Every write path that re-reads after commit needs a test where the re-read fails, asserting the
  `saved_not_applied` answer (`lib.SavedNotAppliedError` / `handlers.SendReloadFailure`).
- Audit changes are recorded right after commit and before any step that can fail.

### 5.9 Auth, identity, and row visibility

- Supply twsl auth through `Bootstrap`. `BifrostContextKeyIsEnterprise` already suppresses the OSS
  setup lock (`server.go:3939`) and OSS inference auth (`server.go:4033`); the enterprise main is
  expected to install its own chain.
- Wire `s.OAuth2Extensions`, the resolver fields at `server.go:181-220`, and
  `core/schemas/visibility.go` `VisibilityFilterProvider` from `boot`/`main`, not from a plugin.
- Supply `WarpUserGovernanceReader`, `WarpCallerRestrictionResolver`, `ExternalQuotaBudgetResolver`,
  etc., only when the corresponding twsl feature exists; leave them nil otherwise so OSS read
  paths keep their current answer.

### 5.10 UI
Use the frontend model described in Part B: `ui/app/twsl/` is a real directory in the tree, injected
in `ui/tsconfig.json`, so `@enterprise/*`/`@twsl/*` resolve there and override the fallbacks (§1.1).
`ui/lib/registries/*` stay in OSS;
`ui/app/twsl/lib/registrations/*` call `register*`;
`ui/app/_fallbacks/enterprise/lib/registrations/*` stay as no-ops. Do not import enterprise
components directly from OSS pages except through the alias. Run `npm run i18n:check` and
`npm run format:changed` in `ui/` after any UI change.

---

## 6. Feature → mechanism decision table

| Feature kind | Mechanism | Live in |
|---|---|---|
| Guardrails, PII redaction, prompt injection defence | `LLMPlugin` hooks + short-circuit | `twsl-plugins/plugins/<feature>` |
| Header/body translation, credential supply | `HTTPTransportPlugin` (`PreAuth` vs `Pre`) | `twsl-plugins/plugins/<feature>` |
| Custom routing / load balancing | `LLMPlugin.PreRequestHook` + context keys (`RoutingAllowedProviders`, `LoadBalancerAttempt`) | `twsl-plugins/plugins/<feature>` |
| MCP / A2A / Relay policy | `MCPPlugin`, `A2APlugin`, `RelayPlugin` | `twsl-plugins/plugins/<feature>` |
| Async export (Datadog, BigQuery, …) | `ObservabilityPlugin.Inject` or `.so` connector | `twsl-plugins/plugins/connectors` |
| New admin endpoints | Route registrar / `GovernanceRouteOverrides` | `twsl/handlers` |
| New config entities | Tables + migrations + manager refresh | `twsl/tables`, `twsl/migrations` |
| RBAC / SCIM / SSO | `Bootstrap` auth chain, `OAuth2Extensions`, resolvers | `twsl/auth` |
| Feature flags | `framework/featureflags.MustRegister` with `EnterpriseOnly` | `twsl/boot` |
| Edition-only settings | `config.json` plugin entry decoded by the owning feature | `twsl/boot` |
| Vault | `schemas.Vault*Hook` | `twsl/boot` |
| Branded shell | `ShellRewriter` | `twsl/boot` |
| Row-level visibility | `VisibilityFilterProvider` on context | `twsl/auth` |
| UI pages / pickers | `@enterprise` alias + registries | `ui/app/twsl/` |

---

## 7. Migration checklist (do this order)

1. [x] Add `BootstrapWith` / `BootstrapOption` (`server/bootstrapoptions.go`) and make `Bootstrap` a wrapper; the OSS path passes no options.
2. [x] Add `twsl/go.mod`, `twsl-plugins/go.mod` and the `go work use` block in `Makefile:setup-workspace`, plus `make build-twsl`; verify a clean `make build` (GOWORK=off) still succeeds without either folder.
4. [x] Create `twsl/cmd/bifrost-http/main.go` mirroring OSS main, and `twsl/boot/registrations.go` with the route registrar.
5. [x] Read edition plugin settings from their `config.json` plugin entries through `lib.Config`; never extend OSS `ConfigData` or `transports/config.schema.json` for them.
6. [ ] Move feature flags and cross-cutting hooks into `twsl/boot` as they are needed.
7. [ ] Move each pure plugin into `twsl-plugins/plugins/<feature>/` and register its factory from `twsl/boot`; move everything that needs the server into `twsl/`.
8. [ ] Move enterprise-only handlers/routes into `twsl/handlers/`; replace forked OSS handler code with `GovernanceRouteOverrides` wherever possible.
9. [ ] Move tables/migrations into `twsl/tables/`/`twsl/migrations/`.
10. [ ] Move auth/identity wiring into `twsl/auth/`.
11. [ ] Verify the UI resolves `@enterprise/*` to `ui/app/twsl/` and overrides the fallbacks; run
    `npm run i18n:check` and `npm run format:changed` in `ui/`.
12. [ ] Run the Go test targets that touch changed code (`make test-core`, `make test-plugins`, relevant transport tests) and add the wire-visible cases each change needs (provider harness / MCP harness / routing harness / semantic cache suite as appropriate).

---

## 8. Tests and quality gates

- **Every change ships with regression tests** in the *existing* test file for the package; do not
  create a new `_test.go` for a package that already has one.
- **Bug fixes: red before green.** Add the failing test first, confirm it fails for the right reason,
  then implement.
- **Wire-visible changes** need a provider-harness case in
  `tests/e2e/api/collections/provider-harness.json` (MCP behaviour → MCP harness; routing → routing
  harness; semantic cache → semantic cache wiring suite). Never skip an error status in a harness
  script; assert exact statuses and include `pm.response.text()`.
- **Request-path changes** need `Benchmark*` with `-benchmem` and a before/after allocs/op and ns/op
  note. A feature that is off by default must add zero allocations to other requests.
- **Handlers/managers split** and live-store write rules stay in force; run
  `cd tests/managersplit && GOWORK=off go test -count=1 ./...` and
  `cd tests/rawmaps && GOWORK=off go test -count=1 ./...` if you add state or write paths.
- **UI:** `npm run i18n:check`, `npm run format:changed`, `npm run build` from `ui/`.

---

## 9. Constraints and gotchas

- `go.work` is generated, not committed. Any new module (`twsl`, `twsl-plugins`) must be added in
  `setup-workspace`, and `GOWORK=off` builds must never import them.
- Cross-module imports cannot reach Go `internal/` packages. Anything twsl needs from OSS must be
  exported and outside `internal/`.
- `.so` plugins have an exact exported-symbol ABI (`GetName`, `Cleanup`, optional hooks) and require
  matching toolchain/module versions; prefer compiled-in plugins.
- Plugin order is load-bearing: pre-hooks run in registration order, post-hooks in reverse. A
  fallback re-runs the whole pipeline.
- `BifrostContextKeyIsEnterprise` is set by an enterprise-style bootstrap before `Bootstrap`; OSS
  code checks it during plugin loading and auth setup, so setting it later has no effect, and an
  additive edition (like twsl today) leaves it unset to keep the OSS governance/prompts/auth stack.
- Both editions use one `config.json`: twsl-only settings go in their own plugin entry there,
  read through `lib.Config`. Do not add edition-only top-level keys or extend OSS `ConfigData` or
  `transports/config.schema.json`.
- Do not change `transports/config.schema.json` casually — it is the source of truth, and the
  enterprise-only fields are already enumerated by the schema-sync skill.
- Context keys reserved by Bifrost are silently dropped when `BlockRestrictedWrites()` is active;
  plugin-private data must use its own key type.
- Any new self-referencing URL must go through `lib.WithBasePath`/`BuildBaseURL` or the UI
  `withBasePath()` helpers; never hard-code a root-relative path.

---

## 10. Appendix — seam inventory (quick reference)

- `core/schemas/bifrost.go`: context keys (389 and enterprise-set keys at 306, 387, 432, 435, 440, 465-484, 516).
- `core/schemas/plugin.go`: plugin interfaces 312-638, placement 536-544.
- `core/schemas/plugin_native.go`: short-circuit types 21-47.
- `core/schemas/vault.go`: vault hooks 14-36; `notification.go`: publisher/resolver 72-83;
  `modelcaps.go`: capability resolver 18; `visibility.go`: visibility provider.
- `framework/featureflags/registry.go`: `FlagDef` 21-46, `Register`/`MustRegister` 69-91.
- `framework/configstore/migrations.go:128`, `storeoptions.go`: downstream migration support.
- `framework/plugins/soloader.go:70`, `loader.go:6`: `.so` loader and contract.
- `transports/bifrost-http/server/plugins.go`: `InstantiatePlugin` 49, `loadBuiltinPlugin` 99,
  `loadBuiltinPlugins` 258, enterprise skip 418.
- `transports/bifrost-http/server/bootstrapoptions.go`: `BootstrapWith`, `WithRouteRegistrar`,
  `WithManagers`, `WithBeforePlugins`, `WithAfterPlugins`.
- `transports/bifrost-http/server/server.go`: `enterprisePlugins` 73, `Managers` 83,
  `GovernanceRouteOverridesProvider` 97, `ShellRewriter` 143, resolver fields 181-220,
  `Bootstrap` 3692, `bifrost.Init` 3837, auth gates 3939/4033, `RegisterAPIRoutes` 4008.
- `transports/bifrost-http/lib/config.go`: built-in name lists 145-185, `ReloadPlugin` 9715,
  `SetPluginOrderInfo` 9787.
- `transports/bifrost-http/handlers/governance.go`: overrides 334, `RegisterRoutesWithOverrides` 1921;
  `ui.go:23` shell rewriter; `bifrostmcp.go:43` served spec.
- `Makefile:102` (`cleanup-enterprise`), `Makefile:1913` (`setup-workspace`).
- Frontend: `ui/tsconfig.json:18`, `ui/vite.config.mts:11,37,49`, `ui/lib/registries/*`,
  `ui/app/_fallbacks/enterprise/lib/registrations/*`.

---

# Part B — Frontend: the injected `twsl` path

## B1. Goal and invariants

1. All twsl UI code lives in **one real directory**, `ui/app/twsl/`, committed directly in the tree
   for now — no symlink and no external checkout are required. OSS source keeps importing
   `@enterprise/...` unchanged. The later move to a separate repository and the `app/enterprise`
   symlink needs no consumer changes (§1.1).
2. **Injection is by path, not by build flag.** `ui/tsconfig.json` lists `app/twsl/*` before
   `_fallbacks/enterprise/*`, and Vite/Vitest point the aliases at the same root. Anything
   implemented in `ui/app/twsl/` therefore overrides the fallback OSS implementation. There is no
   flag or opt-out while the directory is in the tree.
3. Add a named **`@twsl/*` route in `tsconfig.json`** for the injected implementation, with the
   existing `_fallbacks/enterprise` tree as the second candidate so typecheck passes. `tsc` takes
   the first existing path, so it typechecks the injected code; CI covers twsl automatically.
4. **Replace components by path**, following the fallback structure: for every stub under
   `ui/app/_fallbacks/enterprise/...`, put a real implementation at the same relative path under
   `ui/app/twsl/...`, with identical exports and prop shapes.
5. Fill the **runtime registries** from one side-effect registration module loaded before first
   render. The injected path also supplies the **Redux store additions, RTK Query API endpoints,
   and locale catalogs** through the existing seams.
6. Keep the fallback tree as the OSS baseline and contract: `typecheck`, `i18n:check` and `build`
   must pass with the injected tree present. After the code moves out to another repository, a
   checkout without the `app/enterprise` symlink builds the OSS UI from those fallbacks (§1.1).
7. **Upstream UI work goes in OSS `ui/` directly.** A fix or feature meant for every Bifrost user is
   written in the OSS source and contributed upstream, not in `ui/app/twsl/`. The injected folder is
   for edition-only UI only (§1.2).

---

## B2. Alias wiring — exact files to change

### `ui/tsconfig.json:17-21`

Add the `@twsl` route and point `@enterprise`/`@schemas` at the injected folder first:

```json
"paths": {
  "@/*": ["./*"],
  "@enterprise/*": ["./app/twsl/*", "./app/_fallbacks/enterprise/*"],
  "@twsl/*": ["./app/twsl/*", "./app/_fallbacks/enterprise/*"],
  "@schemas/*": ["./app/twsl/lib/schemas/*", "./app/_fallbacks/enterprise/lib/schemas/*"]
}
```

TypeScript takes the first path that exists. `app/twsl/` is committed, so every module implemented
there overrides the fallback at the same relative path; a path with no twsl implementation still
resolves to `_fallbacks/enterprise`, and OSS code keeps importing `@enterprise/...` unchanged.
`tsc --noEmit` therefore typechecks the injected code as part of CI. `@twsl/*` is a named route for
**twsl-authored code** and for tests; OSS code must not import it (that would create a dependency on
the edition).

### `ui/vite.config.mts:10-11,32-49`

Vite uses a hard two-way choice, not a two-entry fallback; with `app/twsl/` in the tree the injected
root wins:

```ts
const twslRoot = path.join(__dirname, "app", "twsl");
const legacyRoot = path.join(__dirname, "app", "enterprise");
const enterpriseRoot = fs.existsSync(twslRoot) ? twslRoot : legacyRoot;
const isEnterpriseBuild = fs.existsSync(twslRoot) || fs.existsSync(legacyRoot);

resolve: {
  preserveSymlinks: true,              // :36 — kept for upstream compatibility; no-op for a real folder
  alias: {
    "@": path.resolve(__dirname),
    "@enterprise": isEnterpriseBuild ? enterpriseRoot : path.resolve(__dirname, "app", "_fallbacks", "enterprise"), // :39-41
    "@twsl": isEnterpriseBuild ? enterpriseRoot : path.resolve(__dirname, "app", "_fallbacks", "enterprise"),
    "@schemas": isEnterpriseBuild ? path.join(enterpriseRoot, "lib/schemas") : path.resolve(__dirname, "app", "_fallbacks", "enterprise/lib/schemas"), // :42-45
  },
},
define: {
  process.env.BIFROST_IS_ENTERPRISE: JSON.stringify(String(isEnterpriseBuild)), // :49
},
```

`IS_ENTERPRISE` is read from that define at `ui/lib/constants/config.ts:327` and gates pages, nav
items and queries throughout the UI. Currently `app/twsl/` is present, so it is `"true"`. When the
code later moves to another repository and is symlinked into `app/enterprise/`, `isEnterpriseBuild`
is true only when that symlink exists; without it the build resolves the fallbacks and produces the
OSS UI.

### `ui/vitest.config.ts:6,10-15`

Mirror the same root choice: include `app/twsl` in the existence check so the alias matches Vite.
Tests mock `@enterprise/lib/i18n/resources`
(`ui/lib/i18n/resources.test.ts:20-28`) and `@enterprise/lib/store/...`, so the alias must be
identical in Vite and Vitest.

### `ui/scripts/i18nCheck.mjs:30-35`

Add the injected locale root to `LOCALE_ROOTS`:

```js
const LOCALE_ROOTS = [
  path.join(UI_ROOT, "locales"),
  path.join(UI_ROOT, "app", "twsl", "locales"),
  path.join(UI_ROOT, "app", "enterprise", "locales"),
].filter((dir) => fs.existsSync(dir));
```

`walk()` at `ui/scripts/i18nCheck.mjs:265-284` also follows symlinked directories, so the same root
list works after the later move to `app/enterprise/`; a real `app/twsl/` folder is walked normally,
so twsl `.tsx` files are scanned for hardcoded strings without any extra handling.

### `ui/app/globals.css:5-12`

Add a Tailwind source for the injected path. Because `app/twsl/` is a real directory,
`@source "../app/**/*.tsx"` already covers it; the extra line makes the intent explicit and stays
correct if the folder is later moved back to a symlink:

```css
@source "./twsl/**/*.tsx";
```

### `Makefile:102-107`

`cleanup-enterprise` deletes `ui/app/enterprise` and runs as a prerequisite of `install-ui`,
`make dev` and `make build-ui`. It must **not** touch `ui/app/twsl/` — that is real source, not a
link. The only required change is to leave it alone; no recreation step is needed because the folder
is in the tree:

```make
# cleanup-enterprise keeps removing only the legacy ui/app/enterprise link.
# ui/app/twsl is a directory and must survive install-ui / build-ui.
```

When the code later moves to a separate repository and the alias switches to `app/enterprise/`, add
a `setup-twsl` step that recreates the symlink after `cleanup-enterprise` runs; until then, never add
`ui/app/twsl` to a `rm -rf` target.

---

## B3. Folder layout to inject

```
ui/app/twsl/                         # real directory in the OSS tree, no symlink
├── lib/
│   ├── index.ts                            # re-exports store, token utils, RBAC (mirror fallback)
│   ├── registrations/
│   │   ├── index.ts                        # side-effect import of every registration below
│   │   ├── userPicker.ts                   businessUnitPicker.ts
│   │   ├── modelLimitScopes.ts             entityGovernance.ts
│   │   ├── logs.ts                         dashboard.ts
│   │   ├── liveNotices.ts                  mcpClientAccessGrants.ts
│   ├── i18n/resources.ts                   # ENTERPRISE_NAMESPACES + enterpriseResources
│   ├── store/
│   │   ├── slices/index.ts                 # middleware, reducers, EnterpriseState, *Reducer
│   │   ├── apis/index.ts                   # side-effect injectEndpoints entry
│   │   ├── apis/<name>Api.ts               # scim, accessProfile, virtualKeyUsers, largePayload, edgeControl
│   │   └── utils/{baseQueryWithRefresh,tokenManager,viewAs}.ts
│   ├── types/{accessProfile,user,largePayload,...}.ts
│   └── contexts/rbacContext.tsx            # RbacProvider / useRbac / useRbacContext
├── components/                             # mirrors app/_fallbacks/enterprise/components/**
└── locales/<lang>/<ns>.json                # one file per supported language × twsl namespace
```

Every path under this root is reachable as `@enterprise/<path>` and as `@twsl/<path>`.

---

## B4. Replacing existing components via the fallback structure

There are two kinds of replacement:

1. **Direct-import slots.** OSS pages import components/hooks/types directly from `@enterprise/...`:
   `components/branding/poweredByBifrost`, `components/login/loginView`, `components/cluster/*`,
   `components/guardrails/*`, `components/finops/*`, `components/audit-logs/*`,
   `components/large-payload/largePayloadSettingsFragment`, `components/view-as/*`,
   `@enterprise/lib` (RBAC), `@enterprise/lib/store/apis/scimApi`, `@enterprise/lib/types/*`, etc.
   Provide the **same relative path with the same named/default exports and props** under
   `ui/app/twsl/`. No OSS import changes.
2. **Registry slots.** OSS code imports a getter and side-effect-imports a registration module;
   the implementation is registered rather than imported directly (§B5).

Rules:

- Keep `ui/app/_fallbacks/enterprise/**` exactly as-is. It is the OSS contract and the typecheck
  fixture. Do not edit a fallback to make twsl work; add the real module in the injected folder.
- Mirror the stub's export names and settled return shapes. The fallbacks deliberately return
  resolved values (`isLoading: false`, `refetch() {}`, `null` tokens) so OSS "loading"/"error"
  branches compile and never hang; real modules must keep those signatures.
- Enterprise-only types (`UserAccessProfile`, `User`, `LargePayloadConfig`,
  `RbacResource`/`RbacOperation`, …) must exist in the injected folder with the same names, because
  OSS files import them from `@enterprise/lib/types/*` and `@enterprise/lib`.
- `ui/components/entitySelectors/` rules still apply: an enterprise-only picker goes in the
  injected folder and is registered, never hand-rolled in OSS.

---

## B5. Runtime registries — how twsl fills them

OSS owns each typed seam with a safe default; twsl registers implementations at module load.

| Registry | Contract / register fn | OSS default | Side-effect import in OSS |
|---|---|---|---|
| `ui/lib/registries/userPicker.tsx:38,71` | `registerUserPicker`/`getUserPicker`, `registerUserSearchQuery`/`getUserSearchQuery` | `undefined` | `virtualKeySheet.tsx:91`, `virtualKeysTable.tsx:86`, `routingRuleSheet.tsx:55`, `formParts.tsx:30`, `mcpSessionsFilterSidebar.tsx:24`, `oauthGrantsFilterSidebar.tsx:25`, `pricingOverrideSheet.tsx:30` |
| `businessUnitPicker.tsx:33` | `registerBusinessUnitPicker`/`getBusinessUnitPicker` | `undefined` | `virtualKeySheet.tsx:93` |
| `modelLimitScopes.tsx:94` | `registerModelLimitScope`/`getModelLimitScopes`/`getModelLimitScope`/`getModelLimitScopeFilterOptions` | map with OSS defaults `global` `:149` and `virtual_key` `:157` | `modelLimitSheet.tsx:25`, `modelLimitsTable.tsx:42` |
| `entityGovernance.tsx:38` | `registerEntityGovernanceProbe`/`useEntityGovernanceProbe` (+ test reset `:43`) | `useNoProbe = () => ({isLoading:false})` `:30` | `customerSheet.tsx:21` |
| `logs.tsx:23,60,96` | `registerLogRoutingPanel`, `registerMetadataFilterGroup`, `registerReservedMetadataPrefix` | `undefined`/`[]` | `logDetailView.tsx:76`, `logsFilterSidebar.tsx:30` |
| `dashboard.tsx:33` | `registerOverviewChart` (replaces by id, sorts by `order`/id), `getOverviewCharts` | `[]` | **none** — see below |
| `liveNotices.tsx:39` | `registerLiveNoticeSource`, `useLiveNotices`, `countAttentionNotices` | `[]` | `notificationCenter.tsx:66` |
| `mcpClientAccessGrants.tsx:44` | `registerMCPClientAccessGrants`, `getMCPClientAccessGrants`, `useMCPClientAccessGrantCount` | `undefined`, `noCount()` | `mcpClientDetailsSheet.tsx:62` |

All of them require registration **once at module load, before the first render that reads the
registry**; several register React hooks that must be called unconditionally on every render.

**One gap to close:** `dashboard.tsx` has no consumer side-effect import
(`overviewTabView.tsx:17,146-152` only reads `getOverviewCharts()`). Add a single registration
entry point and import it from an always-loaded root module.

`ui/app/twsl/lib/registrations/index.ts`:

```ts
import "./userPicker";
import "./businessUnitPicker";
import "./modelLimitScopes";
import "./entityGovernance";
import "./logs";
import "./dashboard";
import "./liveNotices";
import "./mcpClientAccessGrants";
```

Add the OSS-side no-op `ui/app/_fallbacks/enterprise/lib/registrations/index.ts` (`export {};`) and
one import in `ui/lib/store/store.ts`, next to the existing enterprise API import at line 7:

```ts
import "@enterprise/lib/registrations/index"; // before first render; no-op in OSS builds
```

Each registration module then calls its `register*` function at module load, e.g.:

```ts
// ui/app/twsl/lib/registrations/userPicker.ts
import { registerUserPicker, registerUserSearchQuery } from "@/lib/registries/userPicker";
import { UserPicker } from "@twsl/components/entitySelectors/userPicker";
import { useSearchUsersQuery } from "@twsl/lib/store/apis/virtualKeyUsersApi";

registerUserPicker(UserPicker);
registerUserSearchQuery(useSearchUsersQuery);
```

`modelLimitScopes` is additive: OSS has already registered `global` and `virtual_key`, so twsl
only adds its own scopes (`user`, `access_profile`, …) with `PickerComponent`, `buildDeepLink`,
`readOnly`/`creatable`, `filterUnderScope`, and `ManagedByComponent` as needed.

---

## B6. Store and API injection

The OSS store is built once and deliberately leaves three seams open (`ui/lib/store/store.ts`):

```ts
import { middleware as enterpriseMiddleware, reducers as enterpriseReducers, type EnterpriseState }
  from "@enterprise/lib/store/slices";                                            // :5
import "@enterprise/lib/store/apis"; // self-injection into baseApi                // :7
// ...configureStore({ reducer: { ..., ...enterpriseReducers } })                  // :20
// ...concat(baseApi.middleware, ...enterpriseMiddleware)                          // :41
// export type RootState = ReturnType<typeof store.getState> & EnterpriseState;    // :50
```

`ui/app/twsl/lib/store/slices/index.ts` must export:

- `middleware: Middleware[]` — twsl middleware (refresh, view-as, audit),
- `reducers` — a reducer map spread into `configureStore`,
- `type EnterpriseState` — intersects `RootState`,
- plus the named reducers OSS re-exports (`scimReducer`, `userReducer`, `guardrailReducer`).

`ui/lib/store/slices/index.ts:14` re-exports `@enterprise/lib/store/slices`, so those names must be
present.

**RTK Query self-injection.** `ui/lib/store/apis/baseApi.ts:166-168` creates `baseApi` with
`endpoints: () => ({})` — it owns no endpoints. Every endpoint comes from `injectEndpoints`, and
`store.ts:7` is the single place that guarantees enterprise API modules load before any component
uses their hooks:

```ts
// ui/app/twsl/lib/store/apis/scimApi.ts
import { baseApi } from "@/lib/store/apis/baseApi";
export const scimApi = baseApi.injectEndpoints({
  endpoints: (builder) => ({
    getSCIMProviders: builder.query<SCIMProvidersResponse, void>({
      query: () => "/scim/providers",
      providesTags: ["ScimProviders"],
    }),
  }),
});
export const { useGetSCIMProvidersQuery } = scimApi;
```

`ui/app/twsl/lib/store/apis/index.ts` must import every such module for its side effect and
export the names OSS code imports directly (`scimApi`, `guardrailsApi`, `clusterApi`, `rbacApi`,
`auditLogsApi`, `apis`). Use the **central `tagTypes` array in `baseApi.ts:169-266`** — adding a new
tag means a one-line OSS seam there, otherwise `ui/hooks/useStoreSync.tsx:1,16-19` cannot invalidate
it from WebSocket `store_update` messages.

**Injected base-query utilities** (`baseApi.ts:5-7,79`):

- `createBaseQueryWithRefresh(baseQuery)` — wraps the query; the fallback is identity
  (`_fallbacks/.../baseQueryWithRefresh.ts:10-13`). twsl implements OAuth refresh here.
- `clearOAuthStorage()` — called only when `IS_ENTERPRISE` (`baseApi.ts:37-39`).
- `getViewAsUserId()` — sets `X-Bifrost-View-As` (`baseApi.ts:69-73`).
- `tokenManager` exports (`getAccessToken`, `getUserInfo`, `setOAuthTokens`, …) are re-exported
  through `@enterprise/lib/store` and consumed by `topbar.tsx:23-27` and
  `useNotificationSync.tsx:14,32,36`.

Note `baseApi.ts:91` handles 401 only for non-enterprise; the injected refresh query is responsible
for twsl's session lifecycle. `saved_not_applied` handling (`baseApi.ts:122-138`) is shared and must
keep working.

Finally, `ui/app/clientLayout.tsx:22,91,228-245` imports `RbacProvider` from
`@enterprise/lib/contexts/rbacContext` and gates the chrome on `useRbacContext()`, so the injected
folder must supply that provider (fallback at
`ui/app/_fallbacks/enterprise/lib/contexts/rbacContext.tsx:4-98` always allows).

---

## B7. Locales and i18n injection (this works the same way)

`ui/lib/i18n/resources.ts` is the seam; the injected folder supplies exactly two exports:

```ts
// ui/app/twsl/lib/i18n/resources.ts
export const ENTERPRISE_NAMESPACES = ["twsl", "twslAdmin"] as const; // keep `as const`
export const enterpriseResources = {
  en: {
    twsl: { /* nested keys, literal values */ },
    twslAdmin: { /* ... */ },
  },
} as const;
```

This matches the fallback at `ui/app/_fallbacks/enterprise/lib/i18n/resources.ts:1-6` exactly.
`resources.ts:1` imports them; `:11-21` appends the names to `NAMESPACES`; `:26-38` spreads
`enterpriseResources.en` **first**, then the eight OSS namespaces — so an enterprise catalog that
reuses an OSS namespace name is overwritten. **Use distinct namespace names.** `I18nNamespace`
(`:23`) and the typed i18next keys (`ui/lib/i18n/i18next.d.ts:3-18`, `resources: ArraysAsLeaves<
(typeof resources)["en"]>`) are derived from these objects, so every namespace needs both a name
and an `en` catalog, with `as const` preserved.

Non-English catalogs are loaded lazily by one glob (`resources.ts:43`):

```ts
import.meta.glob<Catalog>(["/locales/*/*.json", "@enterprise/locales/*/*.json", "!**/en/*.json"], { import: "default" })
```

Vite resolves alias paths in `import.meta.glob`, so with the `@twsl`/`@enterprise` alias pointing at
`ui/app/twsl`, this picks up `ui/app/twsl/locales/<lang>/<ns>.json`. Keys are root-absolute
(`/app/twsl/locales/de/twsl.json`); `resources.ts:47-51` keys the loader map by the last two path
segments (`lang/ns`), and `loadCatalog` (`:53-57`) throws for a missing pair, with `fallbackLng:
"en"` (`index.ts:77`) covering gaps at runtime.

**Required locale files.** `SUPPORTED_LOCALES` has 11 languages (`index.ts:9-21`): `en`, `zh-CN`,
`zh-TW`, `ja`, `ko`, `es`, `pt`, `fr`, `de`, `it`, `ru`. For **each** twsl namespace provide:

```
ui/app/twsl/locales/en/<ns>.json
ui/app/twsl/locales/{de,es,fr,it,ja,ko,pt,ru,zh-CN,zh-TW}/<ns>.json
```

`ui/scripts/i18nCheck.mjs:446-509` requires every `SUPPORTED_LANG` file when a locale root is
present; it checks flattened key parity with `en`, value types and array lengths, blank strings,
identical `{{placeholders}}` and `<Trans>` tags, plural forms per `Intl.PluralRules` (e.g. `ru` needs
`one/few/many/other`), and duplicate JSON keys. English-identical translations are not flagged by
default, but each file must exist. If you add a language, add it to `SUPPORTED_LOCALES`
(`index.ts:9-21`) and `DATE_LOCALES` (`dateLocale.ts:3-14`) and create the folder in both locale
roots.

**i18n rules for twsl components** (unchanged from AGENTS.md): every user-visible string goes
through `useTranslation("<ns>")` / `i18n.t(key, { ns })`, one sentence per key, interpolation instead
of concatenation, `<Trans>` for markup, lazy zod messages via `msg()`, and
`toLocaleString`/`dateFnsLocale(getLocale())` for dates. The literal scan reads `app/twsl/` as a
normal source directory (`i18nCheck.mjs:265-284`), so hardcoded strings in twsl `.tsx` will fail the
check.

---

## B8. Verification

With `ui/app/twsl/` in the tree, the aliases resolve there and the build is the injected edition:

```bash
cd ui
npm run typecheck          # tsconfig paths prefer app/twsl/*; validates injected code too
npm run i18n:check         # includes app/twsl/locales via LOCALE_ROOTS
npm run build-enterprise   # vite build + typecheck, no copy into transports
npm run build              # vite build + typecheck + copy-build into transports/bifrost-http/ui
npm run format:changed     # formats changed/untracked files, including ui/app/twsl/
npx vitest run lib/i18n/resources.test.ts lib/registries/*.test.ts
```

The `format:enterprise` script in `ui/package.json:19` currently targets `app/enterprise/`; either
point it at `app/twsl/` or use `format:changed` as above. The fallback tree is the OSS baseline: after
the code moves to a separate repository, a checkout without the `app/enterprise` symlink builds the
OSS UI from the fallbacks with these same commands. While `ui/app/twsl/` is committed, there is no
OSS-only frontend build from this checkout; removing the folder is not a build mode.

---

## B9. Frontend gotchas / checklist

- [ ] `ui/app/twsl/` is a real, committed directory injected in `ui/tsconfig.json`. Anything
      implemented there overrides the fallback OSS implementation at the same relative path. No
      build flag or opt-out exists while it is in the tree.
- [ ] `make dev` / `make build-ui` run `cleanup-enterprise` (`Makefile:102-107`) — that target must
      not delete `ui/app/twsl/`, or your source disappears on every build.
- [ ] Vite/Vitest decide the build from folder existence (`vite.config.mts:10-11`,
      `vitest.config.ts:6`); with `app/twsl/` present the injected root wins and `IS_ENTERPRISE` is
      true. Check it at runtime to confirm which build you have.
- [ ] Vitest has its own alias (`vitest.config.ts:6,10-15`); keep it in sync with Vite or mocked
      `@enterprise/*` tests break.
- [ ] `import.meta.glob("@enterprise/locales/*/*.json")` must resolve through the alias — verify
      with a real `vite build` after switching the route; glob keys use root-absolute paths.
- [ ] English is bundled; other languages are lazy chunks. Missing `<lang>/<ns>.json` loads as an
      error and falls back to English.
- [ ] Enterprise namespaces must not collide with OSS namespace names (OSS wins the merge).
- [ ] Keep `ENTERPRISE_NAMESPACES` and `enterpriseResources` `as const`; otherwise `I18nNamespace`
      and typed `t()` keys degrade to `string`.
- [ ] `dashboard` has no OSS side-effect import — the new registration index must cover it.
- [ ] Any new RTK tag must be added to the central `tagTypes` list in `baseApi.ts:169-266` for
      WebSocket invalidation to work.
- [ ] Do not run repo-wide `npm run format`; use `format:changed`, which covers both OSS edits and
      the real files under `ui/app/twsl/`. (`format:enterprise` still targets `app/enterprise/`.)
- [ ] CI (`.github/workflows/ui-i18n.yml:29-44`) checks out OSS only. Because `ui/app/twsl/` is now
      part of the tree, its locale catalogs are checked automatically once committed.
- [ ] Later phase: move the twsl code into a separate repository and use the `app/enterprise`
      symlink path directly. Keep the aliases unchanged; add a `setup-twsl` prerequisite to recreate
      the link after `cleanup-enterprise`, and a checkout without the symlink builds from fallbacks.
