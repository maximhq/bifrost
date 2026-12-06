# Changelog

## 0.1.0

- CLIProxyAPI v0/v8 management adapter served from Bifrost governance data: virtual keys as credentials, allowed models, budget-derived quota probes and explicit unsupported reset responses. Registered as a compiled-in edition plugin with edition-owned routes.
- Header-signal circuit breaker plugin with per-model policies, key-level sub-circuits, AND/OR signal conditions and cooldown control. Seed policies come from the `circuit-breaker` plugin entry in `config.json`; an edition admin API manages the stored document.
