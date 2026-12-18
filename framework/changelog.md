- feat: on_client_disconnect provider setting stored in a new on_client_disconnect_json column (migration add_on_client_disconnect_json_column)
- feat: regional processing uplift multipliers (regional_processing_uplift_multiplier_us / _eu) in pricing, datasheet sync and overrides (migration add_regional_processing_uplift_columns); cost and batch pricing apply them for the request's region
- feat: deferred service tier rates in pricing, datasheet sync and overrides (migration add_deferred_tier_pricing_columns)
- feat: OpenAI background responses settle through job accounting, with server tool usage priced at settlement
- feat: Vertex keys persist use_native_structured_output (migration add_vertex_use_native_structured_output_column)
- feat: MCP OAuth flows store a return_url, checked against a client-config allowlist (migration add_mcp_oauth_return_url_columns)
- feat: per-user OAuth MCP discovery can fall back to the last signed-in user's credential (migration add_mcp_last_user_credential_columns)
  <Warning>
  `configstore.ConfigStore` adds `GetLastSignedInOauthUserTokens`, `SetOauthStandInToken` and `GetOauthStandInTokensByMCPClientIDs`, and `GetGovernanceConfig`, `GetVirtualKeyProviderConfigs` and `GetVirtualKeyMCPConfigs` take an optional `tx ...*gorm.DB`. Custom implementations and mocks must be updated.
  </Warning>
- feat: budgets and rate limits accept a "never" reset duration (ResetDurationNever), skipped by every reset path
  <Warning>
  During a rolling upgrade, older nodes log parse errors for a `"never"` row while still enforcing it. Upgrade every node before using `"never"`.
  </Warning>
- feat: LogSafeguards records safeguards_sent and safeguard_results_received
- feat: model and cost histogram results carry canonical_model_names, read from canonical_model_name in the existing raw and mv_logs_hourly queries
- feat: configstore.LockRowsInIDOrder locks rows in id byte order so concurrent writers cannot deadlock
- fix: histograms bucket in the request's timezone (WithBucketLocation); day and longer buckets start at local midnight and weeks start on Monday
  <Warning>
  Weekly buckets start on Monday for every zone, UTC included (they started on Thursday). Histogram routes reject a zone that does not load, and `Local`, with 400.
  </Warning>
- fix: content-hidden log rows keep a trimmed error (SanitizeHiddenError, message capped at 2 KB)
- fix: the matview refresh timeout cap is 4h instead of 30m
- fix: the governance usage dump locks changed rows in id order before updating, avoiding Postgres deadlocks with the startup config sync
- fix: TableBudget and TableRateLimit AdoptCalendarAlignment leave an already-ended window to the reset sweep
- fix: the stream accumulator keeps each choice separate for chat and text streams with n>1, and carries the processing region
- chore: upgraded core to v1.21.0
