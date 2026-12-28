- fix: Redis/Valkey semantic cache entries now expire natively at their `expires_at` deadline, so entries that are never read again no longer accumulate; existing hashes need the one-time expiry repair described in the Redis docs
- fix: vectorstore - Qdrant, Weaviate and Redis/Valkey index only filterable fields in annotated schemas; legacy schemas and existing indexes are unchanged
- fix: vectorstore - Redis/Valkey searches read payload-only fields with HMGET, so engines whose FT.SEARCH RETURN covers only indexed fields (Amazon MemoryDB) still return semantic-cache responses
- fix: vectorstore - a lost Redis/Valkey semantic-cache index is recreated on the next search
- fix: vectorstore - valkey-search compatibility: DeleteNamespace without FT.DROPINDEX DD, FT.INFO dimensions, concurrent FT.CREATE, and scan-fallback matching of hex-encoded TAG filters
- fix: vectorstore - Redis/Valkey DeleteAll no longer reports success with matching entries left behind (index still building, more matches than MAXSEARCHRESULTS, or a cluster), and DeleteNamespace works on clusters without FT.DROPINDEX DD
- feat: logstore - `MetadataUsageNotCharged` (`usage_not_charged`) metadata key, listed in the metadata filter
- fix: logstore - metadata filter values `true` and `false` match both JSON booleans and strings on SQLite, Postgres and ClickHouse
- feat: `add_safeguard_threshold_columns` migration adds nullable `safeguards_classifier_threshold` and `safeguards_reviewer_threshold` to `config_client`; reversible, no lock table touched
- feat: logstore - `LogSafeguards.Scores` records each review stage's score per tool call
  <Warning>
  The `LogSafeguards.Await` callback now takes a `schemas.SafeguardReport`.
  </Warning>
- feat: configstore - agent upstream auth stores AWS SigV4 settings
- fix: partial usage on failed or cancelled requests is priced with the attempt's resolved alias
  <Warning>
  `CalculateCostForUsage` and `CalculateCostBreakdownForUsage` on `datasheet.Store` and `ModelCatalog` take a `schemas.RoutingInfo` in place of `provider, model`. Pass `schemas.RoutingInfo{Provider: provider, Model: model}`.
  </Warning>
- fix: oauth2 - a repeated per-user OAuth start returns the pending attempt unchanged
  <Warning>
  `configstore.ConfigStore` gains `RecordOAuthFlowDestination`. Out-of-tree stores and mocks must implement it.
  </Warning>
- fix: modelcatalog - Typesafe versions from the datasheet are added to the live model list
- chore: upgraded core to v1.22.0, moved to Go 1.27.5 and upgraded pgx to 5.14
  <Warning>
  With pgx 5.14, `sslmode=verify-ca` with no root certificate also checks the host name. Set `PGSSLROOTCERT` to keep CA-only checking.
  </Warning>
