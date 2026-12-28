- feat: breaking: usage is counted per limit window; a budget and a rate limit with the same period reset together, and a changed period ends its overrides
  <Warning>
  Affects every deployment that has budgets, rate limits or model limits. Before upgrading, check caps that share a period, and set an override again after changing the period of its budget.
  </Warning>
- feat: a request whose access settles on a resolved virtual key is marked so providers can limit the storage locations its caller names to the ones a key allows
- feat: the Codex passthrough model list is filtered to the caller's allowed models
- feat: virtual keys are read from the `xi-api-key` header for ElevenLabs clients
- fix: updating the budget of a config.json virtual key no longer fails with `invalid reset duration format` (thanks [@High-PO](https://github.com/High-PO)!)
- fix: a team's cached virtual keys follow its new customer
- fix: calendar-aligned rate limits stay enforced on the last day of the period [@pratyagarwal](https://github.com/pratyagarwal)
- chore: upgraded Go to 1.27.4, core to v1.16.0 and framework to v1.13.0
