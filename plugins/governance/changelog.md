[feat]: expose signed BumpBudgetUsageBy and BumpRateLimitUsageBy on GovernanceStore, flooring usage at zero, so spend can be carried between keys (#8320) [@jimseiwert](https://github.com/jimseiwert)
[feat]: GovernanceStore.VirtualKeyLimitIDs reports the budgets and rate limits a virtual key answers to for a provider and model (own, team, customer, provider-config and per-model limits), so a spend move follows the limits each key is charged to (#8320) [@jimseiwert](https://github.com/jimseiwert)
- feat: a request whose access settles on a resolved virtual key is marked so providers can limit the storage locations its caller names to the ones a key allows
- feat: the Codex passthrough model list is filtered to the caller's allowed models
- feat: virtual keys are read from the `xi-api-key` header for ElevenLabs clients
- fix: updating the budget of a config.json virtual key no longer fails with `invalid reset duration format` (thanks [@High-PO](https://github.com/High-PO)!)
- fix: a team's cached virtual keys follow its new customer
- fix: calendar-aligned rate limits stay enforced on the last day of the period [@pratyagarwal](https://github.com/pratyagarwal)
- chore: upgraded Go to 1.27.4, core to v1.16.0 and framework to v1.13.0
