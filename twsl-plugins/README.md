# twsl-plugins

Pure plugins for the twsl edition: code that could run on an **unmodified**
Bifrost.

A plugin belongs here when it:

- depends only on `core/schemas` (and framework interfaces), never on
  `transports/`;
- implements a plugin hook interface (`LLMPlugin`, `MCPPlugin`, `A2APlugin`,
  `RelayPlugin`, `HTTPTransportPlugin`, `ObservabilityPlugin`);
- needs no OSS edit, no route and no edition server.

Anything that needs the edition server, a private route, a config-store table,
a migration, auth wiring or a handler belongs in the sibling
[`twsl`](../twsl) module instead.

No OSS module imports this module. The edition composition root
(`twsl/cmd/bifrost-http`) imports it and registers each plugin's factory on the
OSS server through the plugin factory seam.
