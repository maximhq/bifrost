# twsl

The thin edition layer over the OSS Bifrost server.

- `cmd/bifrost-http` is the composition root: it builds the OSS server and
  registers edition behaviour through the exported seams.
- `config` loads `twsl.json` next to `config.json` (override with `TWSL_CONFIG`):
  edition-only settings, decoded per section. They are never added to OSS
  `lib.Config` or `transports/config.schema.json`.
- `boot` holds the load-time registrations (plugin factories, route
  registrars), the Go counterpart of `ui/app/twsl/lib/registrations/*`.

Pure plugins live in the sibling [`twsl-plugins`](../twsl-plugins) module. A
feature that needs the edition server, a private route, a table, a migration
or auth wiring lives here. `plugins/cliproxyapi` is one such feature: it serves
CLIProxyAPI management routes from governance state: `boot.New` registers its
plugin factory and `boot.Edition.RegisterRoutes` installs its endpoints.
`plugins/circuitbreaker` watches provider response headers and reroutes a
provider/model pair to its fallback while its circuit is open. Its seed
policies come from the `circuit_breaker` section of `twsl.json`; the admin API
then owns the document in the edition's config-store table.

Rules:

- No OSS module imports this module.
- OSS edits are seams only: a hook with a no-op default and a test proving OSS
  behaviour is unchanged.
- Do not set `BifrostContextKeyIsEnterprise` unless the edition replaces the
  OSS governance, prompts and auth stack; it disables those OSS plugins.
