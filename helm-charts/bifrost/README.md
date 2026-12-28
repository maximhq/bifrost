# Bifrost Helm Charts

[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/bifrost)](https://artifacthub.io/packages/helm/bifrost/bifrost)

Official Helm charts for deploying [Bifrost](https://github.com/maximhq/bifrost) - a high-performance AI gateway with unified interface for multiple providers.

**Latest Version:** 2.1.55

## Changelog

### Upcoming

- **Breaking:** the bundled PostgreSQL (`postgresql.enabled`) has no default password: `postgresql.auth.password` defaults to `""`, and a render with neither it nor `postgresql.auth.existingSecret` fails with a message naming both; the example placeholders (`REPLACE_ME_WITH_STRONG_PASSWORD`, `CHANGE_ME_SECURE_PASSWORD`) are refused too. An install created with the old default keeps that password in its database, so upgrade it with `helm upgrade <release> bifrost/bifrost --reuse-values --set postgresql.auth.password=bifrost_password`, then rotate it as "Upgrading / Bundled PostgreSQL password" describes (psql `\password`, then `--set-file`).
- The bundled PostgreSQL password the chart keeps in its own Secret (`postgresql.auth.password`) no longer appears in the gateway ConfigMap: the config store, logs store and bundled pgvector settings read it as `env.BIFROST_POSTGRES_PASSWORD`, which the gateway takes from that Secret, and a `checksum/secrets` pod annotation rolls the gateway when the password changes. The checksum follows only the chart's own Secret: after changing a Secret named in `postgresql.auth.existingSecret` in place (and the database password the same way), restart the Bifrost workload. The first upgrade rolls the gateway pods once.
- **Breaking:** the bundled Redis (`vectorStore.redis.enabled` with `vectorStore.redis.auth.enabled`) has no default password: `vectorStore.redis.auth.password` defaults to `""`, and a render with neither it nor the new `vectorStore.redis.auth.existingSecret` (with `vectorStore.redis.auth.passwordKey`) fails; the example placeholders are refused too. The gateway reads the password as `env.BIFROST_REDIS_PASSWORD` from the chart's Secret (or the existing one), so it no longer appears in the gateway ConfigMap, and the `checksum/secrets` pod annotation rolls the gateway when it changes. The checksum follows only the chart's own Secret: after changing a Secret named in `vectorStore.redis.auth.existingSecret` in place, restart both Redis and the Bifrost workload. A release created with the old default passes `vectorStore.redis.auth.password=redis_password` on the upgrade; the first upgrade rolls the gateway pods once.
- A new install refuses the published old defaults `postgresql.auth.password=bifrost_password` and `vectorStore.redis.auth.password=redis_password`; an upgrade still accepts them, with a NOTES warning to rotate. A release deployed by rendering (`helm template`, Argo CD, or any render-then-apply pipeline) counts as an install every time, so it must rotate an old published default password or move it to `existingSecret` before taking this chart version.
- `values.yaml` and this README state, next to `postgresql.external.password`, `storage.logsStore.postgres.password`, `vectorStore.pgvector.external.password` and `vectorStore.redis.external.password`, that an inline password is rendered into the gateway ConfigMap and that `existingSecret` keeps it in a Secret.
- `values-examples/mixed-backend.yaml` now points its PostgreSQL logs store at a database you run (`storage.logsStore.postgres`, password from an existing Secret) and deploys no bundled PostgreSQL, which `storage.mode: sqlite` never deployed.
- Added `bifrost.client.disableBifrostUserAgent` (`client.disable_bifrost_user_agent`) to stop sending the `bifrost/<version>` User-Agent on provider API calls and relay requests. Takes effect on restart.
- Deprecated `bifrost.plugins.governance.config.is_vk_mandatory`: the chart no longer renders it, since the governance plugin never read it. To require a virtual key or another credential on inference requests, use `bifrost.client.enforceAuthOnInference`.
- **Breaking:** `bifrost.circuitBreakerConfig.policies[].primary_key_ids` covers no key when it is empty or missing, so the policy never opens. Set `["*"]` for every key, which is what an empty list meant before.
- Removed `bifrost.governance.routingRules` and `bifrost.governance.complexityAnalyzerConfig` (`governance.routing_rules`, `governance.complexity_analyzer_config`): routing rules and the Complexity Router are replaced by model routers (`bifrost.modelRouters`, `model_routers`). `helm upgrade` fails while a values file sets either key, as the gateway refuses them in config.json. Rules an earlier release saved in the config store become model routers when the gateway starts. To move the rules in a values file, run `npx @maximhq/bifrost-migration-cli routers --values <values.yaml> --config-db <config store>`, which also removes `tier_boundaries` from the routers the file declares.
- `bifrost.modelRouters[]` (`model_routers`) now matches config.json: `mode` (`classifier`, the default, or `conditional`), target `provider_key_name` and `ttft_timeout_ms`, target `tier` for classifier routers only, and routing `chain` and `empty_target`. `keywords` takes only `simple_keywords`, `medium_keywords` and `complex_keywords`, and `tier_boundaries` is no longer accepted.
- Added `model_router_id` and `model_router_name` to the fields `bifrost.client.objectStorageTags` (`client.object_storage_tags`) can tag log objects with.
- The image pull Secret steps in this README and the Helm and Enterprise guides write the `.dockerconfigjson` themselves in a private `0600` file (the registry key read on stdin, never a command-line argument), check that it holds an `auth` for the registry, and create the Secret with `kubectl create secret generic --from-file=.dockerconfigjson=... --type=kubernetes.io/dockerconfigjson`. No `docker login` or credential helper is involved, so the Secret authenticates also where Docker keeps credentials in a helper. The in-cluster refresh CronJobs replace the Secret with `kubectl apply`, so it is never absent.

### 2.1.54

- Added `bifrost.scim.config.disableClaimMerge` (default `false`, every SSO provider), which renders into `scim_config.config.disableClaimMerge`. When `true`, the IdP's tokens are treated as complete: an attribute a token leaves out is removed instead of keeping its last known value, and a missing role attribute, in a token or a directory sync record, removes the role.
- Added `bifrost.scim.config.skipUsersWithoutRole` (default `false`, every SSO provider), which renders into `scim_config.config.skipUsersWithoutRole`. When `true`, directory sync does not create or restore a user no attribute mapping gives a role.
- Added `bifrost.client.mcpLastUserCredential` (`client.mcp_last_user_credential`): when enabled, keep refreshing a per-user OAuth MCP server's tool list with the most recent caller's sign-in while its admin credential needs re-authorization. Off by default; applies to servers that inherit it.
- Added `bifrost.mcp.clientConfigs[].lastUserCredential` (`last_user_credential`): `inherit`, `enabled` or `disabled` per server. The chart refuses `enabled` on an `authType` other than `per_user_oauth`.
- Added `bifrost.mcp.clientConfigs[].description` (`description`): a one-line summary of the server, shown to models in the code mode catalogue.
- Added `bifrost.auditLogs.connectors` (`audit_logs.connectors`) to stream audit events to Splunk HEC, Sumo Logic or Amazon Security Lake, one entry per type. Entries pass through with their config.json field names; secrets accept `env.VAR_NAME` references, and helm rejects two entries of the same type.
- Added `bifrost.auditLogs.retentionDays` (`audit_logs.retention_days`), `bifrost.auditLogs.includeReads` (`audit_logs.include_reads`), and `bifrost.auditLogs.hmacKeys` / `bifrost.auditLogs.activeKeyId` (`audit_logs.hmac_keys` / `audit_logs.active_key_id`) for signing-key rotation.
- `audit_logs` is now rendered when any audit setting is set; before, `omitIpAddresses` alone was dropped.

### 2.1.53

- Added `relay_configs` (`relay_configs`) to `bifrost.governance.virtualKeys[]`, `bifrost.governance.projects[]` and `bifrost.accessProfiles[]` to grant relays per route.
- Added `bifrost.relays[].routes[].id` (`relays[].routes[].id`) to pin a route ID that `relay_configs` can reference.
- Deprecated `relay_grants` on virtual keys, projects and access profiles in favour of `relay_configs`, which takes precedence when both are set.
- Added `raw_request_response_mode` (`all` or `errors_only`) to `bifrost.providers.<name>` and `bifrost.governance.providers[]` (`raw_request_response_mode`).
- Added `storage.logsStore.objectStorage.id` (`logs_store.object_storage.id`) and `storage.logsStore.objectStoragePeers` (`logs_store.object_storage_peers`) for read-only object stores of other regions. The chart refuses peers without `objectStorage.enabled` and an `id`.
- Added `bifrost.warp.virtualKeyId` (`warp.virtual_key_id`) for the virtual key Warp uses when the caller has no user identity.
- Added `bifrost.client.objectStorageTags` (`client.object_storage_tags`) to tag log objects in object storage per table, at most 10 per table.
- Added `bifrost.client.mcpOAuthClientName`, `mcpOAuthClientUri` and `mcpOAuthLogoUri` (`client.mcp_oauth_client_name`, `mcp_oauth_client_uri`, `mcp_oauth_logo_uri`) for the client details sent to upstream MCP authorization servers.
- Added `rbac.licenseCheck.create` (default `true`), which renders a ClusterRole and ClusterRoleBinding granting `get` on the `kube-system` namespace and OpenShift `clusterversions/version`. These are the chart's first cluster-scoped objects; set it to `false` if the account running `helm upgrade` cannot create them.

### 2.1.52

- Added `bifrost.scim.config.minSessionDuration` (default `30m`, every SSO provider), which renders into `scim_config.config.minSessionDuration`. It is the shortest time a sign-in stays trusted before Bifrost re-checks it with the IdP: whole days or h/m/s pairs (`30m`, `8h`, `1d`), between 5m and 7d. It applies with SCIM on or off.

### 2.1.51

- Added `vectorStore.type: pgvector` with `vectorStore.pgvector` (`external` connection, `existingSecret`/`passwordCommand`, pool settings), rendered into `vector_store.config` as a Postgres connection. With `external.enabled: false` it connects to the chart's PostgreSQL; the chart refuses it when there is neither.
- The bundled PostgreSQL image stays `postgres:16-alpine`, which has no pgvector. To use pgvector with it, set `postgresql.image.repository: pgvector/pgvector` and `postgresql.image.tag: "0.8.0-pg16"`. Switching an existing install needs a reindex first; follow the [pgvector migration steps](#migration-guide-for-existing-bundled-postgresql).
- Added `bifrost.mcp.clientConfigs[].clientCredentials.audience` (`client_credentials.audience`): the `audience` sent on the token request, for authorization servers such as Auth0 that pick the API from it (the API Identifier). Empty sends none.
- `bifrost.relays[].body_overrides` and `bifrost.relays[].routes[].body_overrides` no longer cap each dotted path segment at 128 characters, matching the gateway.

### 2.1.50

- Added `bifrost.relays[].body_overrides` and `bifrost.relays[].routes[].body_overrides` (`relays[].body_overrides`, `relays[].routes[].body_overrides`): JSON fields forced into every request body, whatever the caller sent. A route's value replaces the relay's for the same path.
- Added `bifrost.relays[].routes[].inherit_body_overrides` (`relays[].routes[].inherit_body_overrides`): `false` leaves the relay's `body_overrides` out of that route.
- Added `bifrost.relays[].routes[].job` (`relays[].routes[].job`): the route starts an upstream async job, such as AWS Textract's StartDocumentAnalysis, which Bifrost polls and charges once when it finishes instead of on every status check.
- Added `client_credentials` to `bifrost.mcp.clientConfigs[].authType`, with a `clientCredentials` block that renders into `client_credentials`: Bifrost requests one token with credentials registered at the server's authorization server.
- Added `aws_sigv4` to `bifrost.mcp.clientConfigs[].authType`, with an `awsSigV4` block (`region`, `service`, `roleArn`, `externalId`, `sessionName`) that renders into `aws_sigv4`: Bifrost signs requests with its own AWS identity, for Amazon Bedrock AgentCore Gateway and other IAM-protected servers.
- `aws_sigv4` is accepted for `http`, `sse` and `openapi` clients, and `client_credentials` for `http` and `sse`. The chart refuses both on `stdio`.

### 2.1.49

- Added `serviceMonitor` to create a Prometheus Operator ServiceMonitor that scrapes Bifrost's `/metrics`. Off by default.
- Added `serviceMonitor.basicAuth` and `serviceMonitor.authorization` for scraping when auth is enabled. `basicAuth` reuses your existing auth Secret.
- The chart now refuses `serviceMonitor.enabled: true` when telemetry metrics are turned off.
- The main Service now carries the `app.kubernetes.io/component: server` label, so the ServiceMonitor scrapes only that Service.
- Added `bifrost.mcp.clientConfigs[].serverTypeOnSlug` to turn code mode on or off for a client on its own `/mcp/<slug>` endpoint.
- Added `bifrost.client.mcpClientMetadataUrl` to host Bifrost's MCP Client ID Metadata Document elsewhere, for MCP servers that cannot reach Bifrost.
- Added `bifrost.modelRouters` to configure model routers, which classify requests as simple, medium or complex and send each tier to a chosen model. They run after routing rules. With config.json as the source of truth, `[]` removes stored routers.
- `bifrost.governance.complexityAnalyzerConfig.classifier` now accepts `llm`, which requires the `llm` block.
- Added Prometheus metrics for the embedded Redis: `vectorStore.redis.metrics.enabled` runs a `redis_exporter` sidecar on port 9121.
- Added `vectorStore.redis.metrics.serviceMonitor` to create a Prometheus Operator ServiceMonitor for the Redis exporter, with optional basic auth.
- Added `vectorStore.redis.master.extraEnv` and `envFrom` to pass environment variables such as `REDIS_ARGS` to the embedded Redis. They work with Redis auth enabled.
- Fixed the embedded Redis not saving its data to the persistent volume when Redis auth is enabled, which lost data whenever the pod was replaced. **Behavior change:** the Redis pod restarts once on upgrade.
- Added `bifrost.client.usageEstimationTokenizers` to choose the tokenizers that estimate usage for cancelled or timed-out streams.
- Added `bifrost.datasheetOverrides` for pricing and model-parameter overrides that survive datasheet syncs. With config.json as the source of truth, `[]` removes stored overrides.
- Baseten keys now accept a per-alias `deployment_url`.
- The semantic cache now accepts `byteplus` and `baseten` as providers.
- Added `bifrost.client.mcpOpenapiMaxSpecMb` (`client.mcp_openapi_max_spec_mb`) to raise or lower the size limit on an openapi MCP client's spec. 0 keeps the 32 MiB default.
- Added `bifrost.client.bifrostUrl` (`client.bifrost_url`), the gateway's public base URL including `server.basePath`. `/v1/mcp` needs it; it accepts env and vault references.
- Added `bifrost.client.bifrostMcpAllowWrites` (`client.bifrost_mcp_allow_writes`) to stop `/v1/mcp` serving configuration changes as tools. On by default.
- Added `bifrost.framework.pricing.openapiUrl` (`framework.pricing.openapi_url`) to point `/v1/mcp` at a local OpenAPI spec on air-gapped installs.

### 2.1.48

- Added `bifrost.mcp.clientConfigs[].oauthConfig.useClientMetadataDocument` (`use_client_metadata_document`): register with Bifrost's Client ID Metadata Document even when the authorization server does not advertise it.
- Added `bifrost.mcp.clientConfigs[].oauthConfig.resource` (`resource`): the OAuth resource indicator, discovered when omitted.
- Added `workloadIdentity.additionalTrustedIssuers` to every `bifrost.scim.config` provider (enterprise): issuers whose workload tokens can be mapped to service accounts.
- Added `storage.logsStore.captureClientIp` (`logs_store.capture_client_ip`): record the caller's IP on logs. Off by default.
- Added `bifrost.mcp.clientConfigs[].perUserDiscovery` (`per_user_discovery`): discover each caller's tools with their own credential. Needs a per-user `authType`.
- `sse`, `stdio` and `websocket` MCP clients now refuse per-user auth types at render time.
- `bifrost.governance.routingRules[].id` (`governance.routing_rules[].id`) is now optional: a rule without one is matched by `name`, `scope` and `scope_id`.

### 2.1.47

- Added `bifrost.server.basePath` (`server.base_path`) to serve Bifrost under a URL path prefix behind an ingress (e.g. `https://abc.com/bifrost`). The UI, redirects and OAuth callback URLs use the prefix. Requests are accepted with or without it, so the ingress can forward or strip it and probes stay on `/health`.
- Added `socks5` as a `bifrost.proxyConfig.type` (`proxy_config.type`): `url` is then a `socks5://` or `socks5h://` proxy URL; a bare `host:port` takes its scheme from the type. The values schema previously rejected it, so a SOCKS5 global proxy could only be set from the dashboard.
- `bifrost.client.oauth2ServerConfig.issuerUrl` (`client.oauth2_server_config.issuer_url`): a trailing slash is now ignored.
- Bumped `appVersion` from `2.3.1` to `2.4.0`.

### 2.1.46

- Removed GitHub App authentication from GitHub Copilot provider keys: Bifrost now ignores `github_copilot_key_config` (`app_id`, `installation_id`, `repository_id`, `private_key`, `github_domain`). **Migrate before upgrading:** put a fine-grained personal access token (`github_pat_…`, with the **Copilot Requests** account permission, from an account with an active Copilot plan or assigned Copilot seat) or a GitHub OAuth token (`ghu_…` / `gho_…`) in the key's `value`; a key that relied on the App fields no longer authenticates.
- Added `bifrost.mcp.maxProtocolVersion` (`mcp.max_protocol_version`), one of `auto`, `2026-07-28`, `2025-11-25` or `2025-06-18`: the newest MCP protocol version offered to MCP servers. `bifrost.mcp.clientConfigs[].maxProtocolVersion` (`mcp.client_configs[].max_protocol_version`) overrides it for one server. Upgrading a deployment that already has MCP servers caps them at `2025-06-18`, the version they used before; set `auto` to offer the newest version.
- `bifrost.mcp.clientConfigs[].tokenExchange` (`mcp.client_configs[].token_exchange`) without `clientId` is now refused unless `useIdpCredentials: true` or `profile: id_jag`. Such a config never worked: Bifrost's own config validation rejected what the chart rendered.
- Added `profile: id_jag` to `bifrost.mcp.clientConfigs[].tokenExchange` (`mcp.client_configs[].token_exchange.profile`) for Cross App Access to MCP servers (Enterprise): Bifrost gets an ID-JAG for the user from the identity provider and redeems it at the MCP server's authorization server. Set `audience` to that authorization server's issuer and `resourceClientId` (`resource_client_id`) to Bifrost's client there. `resourceTokenEndpoint` is discovered from the issuer when left empty. Add `resourceClientSecret` or `resourcePrivateKey` unless Bifrost is a public client.
- Added `bifrost.mcp.clientConfigs[].promptsToExpose` and `.resourcesToExpose` (`mcp.client_configs[].prompts_to_expose` / `resources_to_expose`): which of an MCP server's prompts and resources the MCP gateway serves, `["*"]` for all and `[]` for none. A new server serves everything when the field is omitted; on an existing server, omitting it keeps the stored list.
- Added `openapi` as a `bifrost.mcp.clientConfigs[].connectionType`, configured by `openapiConfig.spec`, `.specFile`, `.specUrl`, `.baseUrl`, `.securityCredentials`, `.includeDeprecated` and `.maxResponseBytes`. Renders into `mcp.client_configs[].openapi_config.spec` / `spec_file` / `spec_url` / `base_url` / `security_credentials` / `include_deprecated` / `max_response_bytes`. Bifrost builds an MCP server from an OpenAPI or Swagger document, with each API operation as a tool; operations the document marks deprecated are skipped unless `includeDeprecated: true`. `specFile` is read relative to `bifrost.appDir`, so mount it with `volumes`/`volumeMounts`. `authType` can only be `none`, `headers` or `per_user_headers`. The connection type existed in Bifrost but had no Helm path, so it could only be added from the dashboard.
- Added `storage.logsStore.objectStorage.format` and `.compression` (`logs_store.object_storage.format` / `compression`) to write offloaded log payloads as Parquet instead of JSON. `format` is `json` or `parquet`; `compression` is `none` or `gzip` for JSON, and `none`, `gzip`, `snappy` or `zstd` for Parquet. Parquet works on S3 and Azure; GCS stays JSON-only.
- Added `azure` as a `type` for `storage.logsStore.objectStorage` and `bifrost.auditLogs.objectStorage` (`logs_store.object_storage` / `audit_logs.object_storage`): `bucket` is the Azure Blob container, with either `endpoint` (Azure identity) or `connectionString`. For logs, `existingSecret` with `connectionStringKey` reads the connection string from a Kubernetes Secret.
- Added `storage.logsStore.matviewRefreshTempFileLimit` (`logs_store.config.matview_refresh_temp_file_limit`), for example `"10GB"`: Postgres `temp_file_limit` for materialized-view refreshes. The cap applies to each Postgres process, and parallel workers each get it, so keep cap × (workers + 1) well under free disk. It needs superuser or `GRANT SET ON PARAMETER temp_file_limit`.
- Added `postgresql.primary.extraArgs` (server settings such as `["-c", "max_connections=200"]`; changing them restarts the PostgreSQL pod), `postgresql.primary.persistence.annotations` and `postgresql.primary.persistence.volumeAttributesClassName` to the bundled PostgreSQL. Pod-spec only, no config.json change.
- Added `bifrost.relays` (top-level `relays`): raw HTTP relays to non-LLM APIs such as Tavily, Exa or AWS Textract, served at `/relay/{name}/...`. Bifrost adds the relay's credential, prices each counted call and charges it to the caller's budgets. Entries render as written. With `sourceOfTruth: config.json`, an explicit list (including `[]`) removes stored relays it doesn't name, and their grants with them; leave the key out to keep stored relays. A repeated name fails the render. Grants are checked for identified callers only: with `bifrost.client.enforceAuthOnInference: false`, a request that carries no credential is relayed without any grant check.
- Added `relay_grants: [{relay_name: ...}]` to `bifrost.governance.virtualKeys[]`, `bifrost.governance.projects[]` and `bifrost.accessProfiles[]` (`relay_grants`), the relays a caller can reach. Like the rest of the entry, the list in your values is the whole list whenever that key, project or profile syncs from config.json: when its entry changes, or on every start with `sourceOfTruth: config.json`. Leaving `relay_grants` out then means no grants, so list any grant made in the dashboard that should stay. A grant naming a relay that doesn't exist is skipped with a warning on a virtual key; a project or access profile naming one is skipped as a whole. A virtual key whose team, customer or user is governed by an access profile (Enterprise) takes its relays from that profile, and its own `relay_grants` are not applied; grant the relay on the profile.
- Added `podDisruptionBudget` (top-level value): `enabled: true` keeps at least `minAvailable` (default `1`) Bifrost pods running through node drains and cluster upgrades. Setting `maxUnavailable` replaces `minAvailable`, so `maxUnavailable: "100%"` lets every replica be evicted. Rendered only in cluster mode, and needs at least 2 replicas. No config.json change.
- Added `bifrost.scim.config.crossAppAccess` (`scim_config.config.crossAppAccess`, every identity provider; Enterprise): lets AI clients your identity provider admits sign in to Bifrost as the user, by exchanging the provider's ID-JAG for a Bifrost token. Takes `enabled`, `accessTokenTtl` (60-86400 seconds, default one day) and `provisionUsers`. It needs `bifrost.client.oauth2ServerConfig.issuerUrl`, the governance plugin, and an identity provider that issues ID-JAGs (such as Okta). Previously both the values schema and config.schema.json rejected it, so it could only be set from the dashboard.
- Added `bifrost.scim.config.tokenExchangeHosts` (`scim_config.config.tokenExchangeHosts`, Enterprise): the hosts, besides the identity provider's own, that an MCP server's token exchange may be sent to. Previously both the values schema and config.schema.json rejected it, so it could only be set from the dashboard.
- Added `bifrost.scim.config.accessProfileResolutionStrategy` (`scim_config.config.accessProfileResolutionStrategy`, Enterprise): `order` grants only the profiles of the first attribute rule a user matches; the default, `all`, grants every match. Previously both the values schema and config.schema.json rejected it, so it could only be set from the dashboard.
- Added `bifrost.scim.config.syncAllUsers` (`scim_config.config.syncAllUsers`, Okta, default `true`): which users Okta directory sync keeps. `true` keeps every user assigned to the Okta app except suspended and deactivated ones; `false` keeps active users only. Directory sync runs only when `apiToken` is set. Previously the values schema rejected it, so it could only be set from the dashboard.
- Added `bifrost.client.skipAccessProfileUserVirtualKeyCreation` and `.skipAccessProfileUserVirtualKeyDeletion` (`client.skip_access_profile_user_virtual_key_creation` / `skip_access_profile_user_virtual_key_deletion`, Enterprise): `true` stops giving users a virtual key with their first access profile, and keeps their virtual keys when their last profile is removed.
- Added `disable_content_logging` to `bifrost.governance.projects[]` (`governance.projects[].disable_content_logging`): turns request and response content logging on or off for a project's traffic, overriding the virtual key. Omit it to inherit.
- Added the `sagemaker` provider (Amazon SageMaker real-time endpoints) to `bifrost.providers` (`providers.sagemaker`). Set `sagemaker_key_config.region`; leave out `access_key` and `secret_key` to use the default AWS credentials (for example IRSA). Models are endpoint names.
- Added `use_speech_endpoints` and `use_voice_live_endpoints` to `azure_key_config` (`providers.azure.keys[].azure_key_config`): `true` sends speech and transcription to Azure AI Speech, and realtime sessions to Azure Voice Live. An alias can override either.
- Added `bifrost.providers.<name>.passthrough.allowed_routes` (`providers.<name>.passthrough.allowed_routes`): limits which HTTP passthrough routes reach a provider, by `path` (`*` and `/**` globs) and optional `methods`. An empty list forwards nothing.
- Added `bifrost.warp` (top-level `warp`): configures the dashboard's Warp assistant (model and provider, limits, embeddings, log search and topics). Warp also needs `bifrost.featureFlags.warp.enabled: true` and a vector store.
- Added `bifrost.disableOnboarding` (`disable_onboarding`): `true` hides the dashboard's setup checklist for every user. It is read from config.json on every start, so it holds on stateless deployments.

### 2.1.45

- Added `bifrost.plugins.datadog.config.llmobs_gateway_mode` (`llmobs_gateway_mode`), default `false`. Follows Datadog's proxy-service pattern for LLM Observability: a `bifrost.request` workflow span per request with the LLM span nested under it, so filtering on that name lists gateway requests rather than raw model calls, plus MCP tool spans so an agentic request shows the tools it ran. Changes the exported LLM Observability span shape, so it is opt-in.
- Added `bifrost.plugins.datadog.config.otel_llmobs_conversion` (`otel_llmobs_conversion`), one of `disabled` (default), `inherit` or `enabled`. Controls whether Datadog builds its own LLM Observability spans from Bifrost's APM trace. Datadog resolves this across the whole trace, so the default opt-out also suppresses conversion for upstream services sharing the trace; `inherit` leaves the decision to them. With `inherit` or `enabled` and LLM Observability still on, Bifrost leaves `gen_ai.*` off its own APM spans so nothing is counted twice. **Migrate before upgrading:** a config that still sets `dd_llmobs_enabled` through `custom_tags` is now refused, and the Datadog plugin will not load until that tag is replaced by this setting.
- Added `bifrost.governance.virtualKeys[].metadata` (`metadata`), custom key/value metadata copied onto every log entry the key produces, so logs and spend can be filtered by it. Up to 50 entries; keys may use letters, digits, `.`, `_` and `-`. The field existed in Bifrost but had no Helm path, so it could not be set from a declarative install.
- Removed `bifrost.agents[].tenant` and `bifrost.agents[].extension_uris` from registration configuration; Agent Gateway discovers supported extensions from the upstream agent card.
- Added `bifrost.client.a2aPrivateAllowlist` (`client.a2a_private_allowlist`) for private hosts, IPs, or CIDRs used by Agent Gateway card discovery, OAuth, and runtime connections. Link-local and cloud metadata destinations remain blocked. Per-agent `bifrost.agents[].credential_origins` permits additional HTTP(S) origins for all runtime requests and their credentials; the card origin is permitted automatically.
- Added `bifrost.client.skillsExternalClientUrl` (`client.skills_external_client_url`) for the public skills marketplace URL, including environment and vault references. When unset, marketplace serving is disabled; skill management and downloads remain available.
- Updated `bifrost.client.a2aExternalClientUrl` (`client.a2a_external_client_url`) to accept secret-reference objects and document that an unset URL disables all Agent Gateway protocol endpoints while management remains available.
- Added `nodeSelector`, `tolerations` and `affinity` to the chart-managed Redis (`vectorStore.redis.master.*`), Qdrant (`vectorStore.qdrant.*`) and Weaviate (`vectorStore.weaviate.*`) deployments, matching `postgresql.primary.*`. Lets these stateful pods be pinned to dedicated or non-spot nodes. Defaults are empty and render nothing. Pod-spec only, no config.json change. Closes #3440.
- Added `azure-key-vault` as a `storage.configStore.vaultStore.type` option (`storage.configStore.vaultStore.azure`: `vaultUrl`, `tenantId`, `clientId`, `clientSecret`). Renders into `config_store.vault_store.azure`. Omit `clientId`/`clientSecret` to use `DefaultAzureCredential` (workload identity, managed identity, or `AZURE_*` env vars) instead of a service principal.
- Added Kubernetes auth for the `hashicorp-vault` vault store backend: `storage.configStore.vaultStore.hashicorp.kubernetesRole`, `.kubernetesMountPath` (default `kubernetes`), `.kubernetesTokenPath` (default `/var/run/secrets/kubernetes.io/serviceaccount/token`). Renders into `config_store.vault_store.hashicorp.kubernetes_role` / `kubernetes_mount_path` / `kubernetes_token_path`, letting a pod authenticate with its own service account token instead of a static token or AppRole. Tokens issued via AppRole or Kubernetes auth are now renewed in the background.
- Added `auto_rotation_interval` and `next_rotation_at` to `bifrost.accessProfiles[]` (and to `access_profiles` in config.schema.json). Renders into `access_profiles[].auto_rotation_interval` / `next_rotation_at`, scheduling automatic rotation of a profile's managed virtual keys (`"30d"`, `"12h"`; 1h-365d). Previously the schema rejected the field, so it could only be set from the dashboard or API. Setting `next_rotation_at` requires an enabled (non-zero) `auto_rotation_interval`.
- Added `bifrost.loadBalancer.rerouteTarget`, `historyEnabled`, `historyRetentionDays` and `snapshotPersistIntervalSeconds`. They render into `load_balancer_config.reroute_target`, `history_enabled`, `history_retention_days` and `snapshot_persist_interval_seconds`; previously these settings had no Helm path.
- Removed `bifrost.loadBalancer.trackerConfig` and `bootstrap`, and the `enabled: true` the chart rendered into `load_balancer_config`. Bifrost ignores all three. `bifrost.loadBalancer.enabled` still decides whether `load_balancer_config` is rendered.
- `circuitBreakerConfig` policies: `default_cooldown` accepts any Go duration (e.g. `1m30s`) or integer nanoseconds, `condition.operator` is case-insensitive, setting both `header_value` and `header_contains` on a signal is rejected, and name, provider and model fields must be non-empty.
- Routing rules: targets and object fallbacks accept `key_id`, setting it together with `provider_key_name` is rejected as config load rejects it, a target key selector requires `provider`, rules accept `chain_rule`, and the example in `values.yaml` no longer uses invalid values (`model: ""`, bare `fallbacks: ["openai"]`).
- A provider key's `weight` is now optional, as documented; the chart already defaults it to 1.
- Documented `enabled` on provider keys (`bifrost.providers.<name>.keys[].enabled`, renders into `providers.<name>.keys[].enabled`; also added to config.schema.json). Set `false` to keep a key configured but skip it in key selection, the same as the UI's Enabled toggle. New keys default to `true`; omitting it on an existing key keeps the stored value. Bifrost now saves the value from config.json on restart, so a key whose field was previously unset can be disabled from values; previously the stored value won.
- Added `output_mode` to `bifrost.guardrails.rules[]`, rendered as `guardrails_config.guardrail_rules[].output_mode` (`enforce` default, or `monitor`). A monitor rule delivers the response untouched, evaluates it in the background, and records matches on the request's log without enforcing them; it requires `apply_to` `output` or `both`.
- Configurable request-body buffer pool limit via `bifrost.server.bodyBufferPoolLimitBytes`. Maps to `server.body_buffer_pool_limit_bytes` in config.json. Keep-alive connections free request-body buffers larger than this after each request instead of holding the largest body they ever read (default 4 MiB when unset; `0` means unlimited, the old behaviour).

### 2.1.44

- Added `bifrost.auditLogs.omitIpAddresses` (default `false`) to stop recording client IP addresses in audit logs while keeping the rest of the audit trail. IPs stored before the flag was turned on are hidden from the API, filter data, search and exports, and archive copies written after the change omit them, but they stay in the database and in archive objects already written. Renders into `audit_logs.omit_ip_addresses`.
- Added `excluded_attributes` to the OTEL, Datadog, Kafka, Pub/Sub, Splunk and BigQuery plugin configs (`bifrost.plugins.<connector>.config.excluded_attributes`, and `profiles[*].excluded_attributes` for OTEL). Names span attributes to leave out of exported traces, matched exactly (e.g. `gen_ai.request.tools`), for dropping large attributes that are not needed downstream. Unmatched names are ignored. On BigQuery these are **column names** (`tools`) rather than attribute names, because BigQuery writes typed columns; the column stays in the table schema and is left empty, and `trace_id` / `timestamp` are rejected. Renders into `excluded_attributes`.
- Added `bifrost.plugins.bigquery.config.export_raw_payloads` and `bifrost.plugins.otel.config.export_raw_payloads` (also `profiles[*].export_raw_payloads`), default `false`. Stores the raw provider request and response bodies. Requires the provider's `store_raw_request_response` and is suppressed by `disable_content_logging`. Previously the field existed in Bifrost but had no Helm path, so it could not be enabled from a declarative install. Renders into `export_raw_payloads`.
- Added `bifrost.agents[]` — declarative A2A agent registrations rendered into the config.json `agents` section. Each entry takes `name`, `agent_card_url`, and optionally `tenant`, `enabled`, `allow_by_default`, `forward_accepted_credential`, `forward_accepted_credential_overrides_auth`, `discovery_auth`, `runtime_auth`, `extension_uris`, and `virtual_key_ids`. Reconciled by name on startup: created if absent, updated when the declaration changes, and left alone otherwise (merge mode). When `bifrost.sourceOfTruth` is `config.json` and `agents` is present, stored registrations absent from the rendered list are removed; set `agents: []` to remove all stored registrations.
- Added `bifrost.client.a2aExternalClientUrl` (`a2a_external_client_url`) — Bifrost's public base URL for served agent cards and A2A push-notification callback URLs. Push notifications stay disabled while unset. Supports `env.` syntax.
- Added `bifrost.server.a2aGrpcBaseDomain` (`a2a_grpc_base_domain`) and `bifrost.server.a2aGrpcPort` (`a2a_grpc_port`) — enable the shared A2A gRPC listener; per-agent hostnames are advertised as `<agent-name>.<base-domain>:<port>`. gRPC stays disabled while either is unset.
- Added `bifrost.server.a2aAllowPrivatePushCallbacks` (`a2a_allow_private_push_callbacks`) — lets A2A push delivery reach loopback and private network callback targets. Off by default; intended only for controlled development and test environments.
- Added `storage.logsStore.clickhouse.maxQuerySize` (renders into `logs_store.config.max_query_size`), the ClickHouse `max_query_size` setting in bytes. Defaults to 16 MiB so team-scoped log reads with thousands of member and virtual key ids no longer fail against the 256 KiB server default.
- Added `bifrost.governance.complexityAnalyzerConfig.decision` (renders into `complexity_analyzer_config.decision`): a decision-model classifier for the complexity router. `provider` and `model` select the decision model (default `typesafe`/`jev-latest`). Supported providers are Typesafe (Jev), OpenAI (`gpt-6-luna`, also on a custom provider with `base_provider_type: openai`), OpenRouter (the decision models it serves, such as `~typesafe/jev-latest`), Cloudflare (Clef: `@cf/cloudflare/clef`, `@cf/cloudflare/clef-flash`), Perplexity (`pplx-decider-*`), and Ollama (locally pulled System One models: `nimble`, `tev1`, `clef`, `clef-flash`, `laya`). Laya and Nimble (by Bespoke) can also be served by a custom provider with `base_provider_type: typesafe`. Requests go through Bifrost's `/v1/decisions` to the selected provider's native decisions endpoint, using that provider's own credentials. `criteria` holds per-tier overrides of the shipped `definition`, `signals`, and `examples`, keyed by `SIMPLE`, `MEDIUM`, or `COMPLEX` (exact case). Any tier or field left out sends the shipped default; a definition is at most 500 characters, and each list at most 12 items of 300 characters.
- Added the `cloudflare` provider (Cloudflare Workers AI) to `bifrost.providers`. Every key needs `cloudflare_key_config.account_id` (supports `env.`); the base URL defaults to `https://api.cloudflare.com/client/v4`. It serves chat completions, Responses, embeddings, model listing, and Clef decisions (`@cf/cloudflare/clef`, `@cf/cloudflare/clef-flash`). 
- Added `bifrost.mcp.toolManagerConfig.maxInstructionsPerClient` and `.maxInstructionsTotal` (`max_instructions_per_client` / `max_instructions_total`) to bound forwarded MCP server instructions in bytes; 0 keeps the built-in defaults.
- Added `access_profile` to `bifrost.governance.customers[]`, `.teams[]`, and `.businessUnits[]` (renders into `governance.{customers,teams,business_units}[].access_profile`), the enterprise access profile the entity holds in place of its own budgets and rate limit.
- `bifrost.governance.roles[].dac` and `.entity_dac` now accept `business-unit-data` and `customer-data` (`governance.roles[].dac` / `entity_dac`).
- Documented `ttft_timeout_ms` on `bifrost.governance.routingRules[].targets[]` (`governance.routing_rules[].targets[].ttft_timeout_ms`) in the values schema.
- Added `bifrost.proxyConfig` (renders into the top-level `proxy_config`): the global outbound proxy from the dashboard's proxy settings page, including `enableForScim` (`enable_for_scim`), `enableForInference` and `enableForApi`; reconciled with the same config hash as the other sections.
- Added `bifrost.scim.config.attributeProjectMappings` (`{ attribute, value, project }`, every SSO provider) — renders into `scim_config.config.attributeProjectMappings`. Every matching rule adds the user to that project by name (projects are never auto-created); memberships a rule added are removed when it stops matching, while members added from the dashboard are kept.
- Added `bifrost.scim.config.bulkSyncInterval` (default `24h`, every SSO provider) — renders into `scim_config.config.bulkSyncInterval`. How often the directory reconcile deprovisions users the IdP no longer returns: whole days or h/m/s pairs (`12h`, `1h30m`, `7d`), between 1h and 30d. Inert when SCIM is enabled or the provider has no directory API access.
- Added `bifrost.mcp.toolManagerConfig.codeModeLimits` (`maxSourceBytes`, `maxSteps`, `maxMemoryBytes`, `maxLogBytes`, `maxToolCalls`, `maxValueBytes`, `maxNestingDepth`) to tune the limits on each code mode execution; an omitted or 0 field keeps the built-in default. Renders into `mcp.tool_manager_config.code_mode_limits`. Code mode no longer limits concurrent executions.
- Added a template-time guard: the chart now fails to render when `bifrost.client.mcpServerAuthMode` is `oauth` or `both` and `bifrost.client.oauth2ServerConfig.issuerUrl` (`client.oauth2_server_config.issuer_url`) is empty or unset, instead of letting the pod crash-loop on Bifrost's startup check. `env.VAR_NAME` references pass.
- Added `storage.logsStore.objectStorageExcludeRequestTypes` (renders into `logs_store.object_storage_exclude_request_types`): request types (e.g. `list_models`) whose logs stay in the logs database in full instead of being offloaded to object storage. Hidden logs are still offloaded.
- Added `ignore_provider_cost` to `bifrost.providers.<name>` and `bifrost.governance.providers[]` (`providers.<name>.ignore_provider_cost` / `governance.providers[].ignore_provider_cost`): ignore the provider-reported `usage.cost` and price the request from Bifrost's model pricing and pricing overrides.
- Added `storage.configStore.statementTimeout` / `.idleInTransactionSessionTimeout` and the same pair on `storage.logsStore` (`config_store.config.statement_timeout`, `idle_in_transaction_session_timeout`, and the `logs_store.config` equivalents). Server-side Postgres timeouts on every runtime pool connection, default `120s`; `"0"` keeps the server default.
- Added `bifrost.client.compat.forceReasoningOnlyModelsToResponses` (`client.compat.force_reasoning_only_models_to_responses`, default `true`): routes chat requests to the Responses API for models that cannot reason with tool calls, so reasoning is kept.
- Added `bifrost.client.deleteExpiredVirtualKeys` (`client.delete_expired_virtual_keys`, default `false`) and per-key `delete_after_expire` on `bifrost.governance.virtualKeys[]`: a daily job deletes virtual keys past `expires_at`; the per-key value overrides the client setting.
- Added `disable_content_logging` and `business_unit_id` to `bifrost.governance.virtualKeys[]` (`governance.virtual_keys[]`): a per-key content-logging override and the owning business unit (mutually exclusive with `team_id` / `customer_id`). Grant agents to a key from the agent side with `bifrost.agents[].virtual_key_ids`.
- Added `bifrost.client.oauth2ServerConfig.allowedRedirectUris` (`client.oauth2_server_config.allowed_redirect_uris`): exact remote OAuth client callback URIs to allow. Loopback and Cursor callbacks need no entry; other remote callbacks are denied by default.
- Added `bifrost.mcp.clientConfigs[].requirePublicTarget` (`mcp.client_configs[].require_public_target`): every connection to the MCP server must resolve to a public address. Once stored as true it is never cleared.
- Added `cache_tool_call_responses` to `bifrost.plugins.semanticCache.config` (`semantic_cache` plugin config): cache responses that carry tool calls. Off by default, since a replayed tool call runs in another caller's agent loop.
- `bifrost.governance.routingRules[].fallbacks` entries now accept an object `{ provider, model, provider_key_name }` that pins a provider key, alongside the `provider/model` string form (`governance.routing_rules[].fallbacks`).
- Added `displayName` to the generic OIDC `bifrost.scim.config` (`scim_config.config.displayName`): the login button label (`Sign in with <displayName>`), default `SSO`.
- Added `topologySpreadConstraints` (top-level value): pod topology spread constraints rendered into the Bifrost Deployment or StatefulSet pod spec, to spread replicas across nodes and zones. A constraint without a `labelSelector` defaults to the release's server pod labels, so only Bifrost's own replicas are counted.
- Added `extraContainers` (top-level value): regular sidecar containers appended to the Bifrost pod after the Bifrost container. Native sidecars (Kubernetes 1.29+) follow the Kubernetes convention, an `initContainers` entry with `restartPolicy: Always`, and the chart now refuses to render one on clusters older than 1.29 instead of leaving the pod blocked on an init container that never exits.

### 2.1.43
- Added `bifrost.plugins.telemetry.config.user_labels_enabled` (default `false`) — adds `user_id` and `user_name` labels to every `bifrost_*` metric. Off by default because these are unbounded: they multiply metric series by end-user count, on top of a `virtual_key_id` label that already reaches tens of thousands of values in large deployments, and Prometheus cannot drop a label after the fact. Datadog and Splunk emit these dimensions unconditionally, since a costly tag can be dropped server-side there.

### 2.1.42

- Added `bifrost.governance.roles[].access_profiles` for granting multiple access profiles to a role. The plural list takes precedence over the deprecated singular `access_profile`; an explicit empty list removes all profile grants.
- Added `bifrost.scim.trustedNetworks` — the private IP/CIDR allowlist the SSRF guard consults before the generic provider's outbound OIDC discovery calls (**Discover endpoints** / **Discover claims**), so a self-hosted IdP on `10.x`, `172.16-31.x`, or `192.168.x` is reachable from a declarative install instead of only from the dashboard. Each entry is `{ cidr, description }`: a bare IP is treated as a single host (`/32`, or `/128` for IPv6) and hostnames are rejected. Declaring the key makes Helm own the whole list - it replaces whatever is stored, and an explicit `trustedNetworks: []` clears dashboard-added ranges - while omitting it leaves them untouched. 
- Added `mcp.clientConfigs[].perUserHeaderKeys` — the header names each caller must individually supply under `authType: per_user_headers` (e.g. `["Authorization"]`).
- Added `bifrost.plugins.otel.config.overhead_breakdown_enabled` (default `false`) and `bifrost.plugins.telemetry.config.overhead_breakdown_enabled` - exports the per-component overhead histogram `bifrost_overhead_component_microseconds`, overhead latency split by the `overhead_component` label. 
- Fixed `bifrost.plugins.otel.config.export_overhead_spans` not rendering into `config.json`.
- Added `bifrost.accessProfiles[].virtual_mcps` and `bifrost.accessProfiles[].mcp_configs` (`{ mcp_client_id, tools_to_execute }`) — the current spelling of a profile's MCP grants. The values schema previously declared only the retired `mcp_tool_groups` / `mcp_servers` / `mcp_tool_overrides` keys under `additionalProperties: false`, so a chart using the keys Bifrost actually reads failed schema validation and MCP grants could not be managed declaratively at all. `tools_to_execute` is `["*"]` for every tool including future ones, `[]` for none, or a named list.
- Virtual MCPs are now assigned **by name**: `bifrost.accessProfiles[].virtual_mcps[]` and `bifrost.governance.projects[].virtual_mcps[]` take `{ virtual_mcp_name }`, matching how `mcp_configs` names its MCP client. Resolved on startup; a name matching no Virtual MCP is refused. `virtual_mcp_id` is still accepted as an alternative and wins when both are set.
- Deprecated `bifrost.accessProfiles[].mcp_tool_groups`, `.mcp_servers`, and `.mcp_tool_overrides`. They still render and Bifrost now folds them into `virtual_mcps` / `mcp_configs` at load time with a warning in the startup logs, instead of dropping them silently. `mcp_tool_groups` is ignored when `virtual_mcps` is present; `mcp_servers` becomes a `["*"]` allowlist except for clients `mcp_configs` already names.

### 2.1.41

- This version has been missed. Please refer to v2.1.42

### 2.1.40

- Added `bifrost.governance.roles[].entity_dac` — per-entity Data Access Control overrides keyed by resource name, each set to `own-data`, `team-data`, or `all-data`. Resources accepting an override today: `Logs`, `MCPLogs`, `AuditLogs`, `VirtualKeys`, `Users`, `Teams`, `Customers`, `BusinessUnits`, `RBAC`, `APIKeys`, `AccessProfiles`, `PromptRepository`, `RoutingRules`, `GuardrailsConfig`, `MCPGateway`, `VirtualMCPs`, `Projects` 

### 2.1.39

- Fixed disabling SCIM/SSO via Helm having no effect. `bifrost.scim.enabled: false` skipped the `scim_config` block entirely, so the section was absent from the rendered `config.json`, the runtime never reconciled it, and SCIM stayed enabled from the previous state. `bifrost.scim` no longer has a chart default (the block is commented out in `values.yaml`), and `scim_config` is now rendered whenever `bifrost.scim` is declared at all — so `enabled: false` emits `"scim_config": {"enabled": false}` and the disable propagates. Installs that never declare `bifrost.scim` emit nothing, leaving dashboard-configured SCIM untouched.
- Added `bifrost.client.compat.azureDeepseek` (default `false`) — converts Azure DeepSeek responses requests to chat completions so reasoning is preserved for coding harnesses. Renders into `client.compat.azure_deepseek`.
- Updated `bifrost.governance.complexityAnalyzerConfig` for semantic Complexity Router configuration: set an embedding provider and model, add reference phrases for Simple, Medium, and Complex, and choose `embedded` or `vector_store` phrase storage. Bifrost detects the embedding dimension during warmup. Legacy four-tier lists remain valid: Simple stays Simple, Code and Technical merge into Medium, and Reasoning merges into Complex. Legacy `tier_boundaries` remain accepted during upgrades but are optional and ignored by semantic routing. Renders into `governance.complexity_analyzer_config`.
- Added `vectorStore.type: chromem` plus a `vectorStore.chromem` block (`path`, `compress`) for the embedded in-process vector store used by semantic complexity routing. Renders into `vector_store.config`.
- Added `bifrost.governance.complexityAnalyzerConfig.session.enabled` for session-aware Complexity Router behavior. Identified sessions retain their highest observed tier across normally sequential turns for 24 hours of inactivity; overlapping requests for the same session are best-effort and resolve by last writer wins. Renders into `governance.complexity_analyzer_config.session.enabled`.
- Fixed `postgresql.external.passwordCommand` and `storage.logsStore.postgres.passwordCommand` being unusable: the mutual-exclusion rules in `values.schema.json` tested only for key *presence*, and `values.yaml` ships `password: ""` / `existingSecret: ""` as defaults, so any chart install that set `passwordCommand` failed validation with `'not' failed`. They now check the *value* instead — `password` and `existingSecret` must be empty when `passwordCommand` is set — so RDS IAM auth renders `password_command` into `config_store.config` / `logs_store.config` without needing `password: null` overrides.
- Added `bifrost.scim.config.attributeAccessProfileMappings` to every SCIM/SSO provider — attribute → access-profile grants (`attribute`/`value`/`accessProfile`, `*` and glob values supported). Every matching rule applies: the user holds the union of the matched profiles on top of whatever a role or the dashboard assigned, and Bifrost enforces the tightest limit across them. Renders into the provider's `attributeAccessProfileMappings`.
- Added `bifrost.scim.config.enableBulkSync` for the `entra` and `google` providers. Normally set by the SCIM verify step (turned off when the app registration lacks the Graph permissions / the service account lacks the Directory API scopes); declare it `false` to opt out of bulk user/group sync while keeping login-time claim sync.
- Added `bifrost.governance.projects` — projects declared in `config.json`: `access_rule`, `membership_mode`, `accounting_mode`, `split_policy`, `calendar_aligned`, plus `budgets`, `rate_limit`, `provider_configs` (with `model_budgets`), `mcp_configs`, and `virtual_mcps`. Members are still added from the dashboard or the API.
- Added `bifrost.mcp.clientConfigs[].allowByDefault` — when true the MCP server is available to every caller not explicitly assigned it, with all tools allowed; an explicit assignment still wins for that caller. Supersedes `allowOnAllVirtualKeys`, now deprecated and read only when `allowByDefault` is absent. The chart emits whichever key you declare, so the existing key keeps working untranslated.
- Added `bifrost.mcp.clientConfigs[].endpointSlug` — URL-safe, immutable slug serving the client at `/mcp/<slug>`. Derived from the client name when omitted; must be unique across MCP clients and Virtual MCPs.
- Added `bifrost.client.vkRotationCooldown` (default `0`) — grace period after a virtual key rotation during which the previous key value still authenticates. Go duration string (e.g. `"5m"`), max 30 days; `0` disables
- Added `databricks_key_config` (`workspace_url`, `api_format`, `client_id`/`client_secret` for OAuth M2M, `forward_gateway_tags`) to provider keys, with `bifrost.providers.databricks` examples in `values.yaml`.
- Added `allow_all_providers` to `bifrost.governance.projects[]` and `bifrost.accessProfiles[]` (default `false`) — grant access to every provider, including ones without a `provider_configs` entry and providers added later; listed providers keep their own model, key, budget, and rate-limit rules. Renders into each entry's `allow_all_providers`.

### 2.1.38

- Fixed `postgresql.external.passwordCommand` being unusable: the values schema excluded `password` / `existingSecret` by key *presence*, and `values.yaml` ships both with empty-string defaults, so any chart that set `passwordCommand` failed schema validation. The exclusion is now value-based — `password` and `existingSecret` must be empty (or omitted) when `passwordCommand` is set.


### 2.1.37

- Added `bifrost.guardrails.rules[].send_all_conversation_turns`. Set it to `false` to make `max_turns_to_send` select the current input plus that many preceding turns; `0` then sends only the current input. Omit the switch to retain legacy `0 = all history` behavior.
- Added `bifrost.plugins.splunk` — the Splunk HTTP Event Collector (HEC) observability connector (Enterprise): one flattened event per request to `events_index` plus the derived metric set to `metrics_index`, with TLS (`ca_cert` / `insecure_skip_verify`), a content toggle (`disable_content_logging`), request-header capture, and indexer acknowledgement (`indexer_ack`, `ack_poll_interval_ms`, `ack_timeout_ms`, `max_ack_attempts`). Renders into the `splunk` plugin config.
- Added `bifrost.plugins.otel.config.semaphore_size` and `inject_timeout` (plugin-level, both legacy and `profiles` wrapper shapes, default `10000` / `5`) — cap on concurrent in-flight trace injects and the timeout for a single inject call, so a hung collector can't hold its concurrency slot indefinitely. Renders into `semaphore_size` / `inject_timeout`. `bifrost.plugins.logging.config` accepts the same two keys (`inject_timeout` as a duration string, e.g. `"5s"`), passed through as-is.
- Added `postgresql.primary.nodeSelector`, `postgresql.primary.tolerations`, and `postgresql.primary.affinity` to the hosted PostgreSQL deployment. Previously only the Bifrost pod itself could be steered (top-level `nodeSelector`/`tolerations`/`affinity`), so on clusters that mix long-lived services with ephemeral autoscaled workloads the hosted database could not be kept off nodes that scale in — and draining the single-replica Postgres takes the gateway down with it. All three default to empty, so rendering is unchanged unless set.
- Added `storage.logsStore.postgres` to point the logs store at a **separate external PostgreSQL** (different host and/or database) than the config store, instead of forcing both onto the shared top-level `postgresql` connection. Only applies when the logs store resolves to postgres; `enabled: false` (default) preserves existing behavior. Fields mirror `postgresql.external` (`host`, `port`, `user`, `password`, `passwordCommand`, `database`, `sslMode`, `connMaxLifetime`, `existingSecret`, `passwordKey`); with `existingSecret` the password is injected as `BIFROST_LOGS_POSTGRES_PASSWORD`. Renders into `logs_store.config`.

### 2.1.36

- Added `bifrost.scim.config.claimsSyncMode` (`both` default, or `scim`) to every SCIM/SSO provider — selects, when SCIM is enabled, whether IdP login/refresh claims still drive role/team/business-unit/profile sync and JIT user creation (`both`) or SCIM is the sole source of truth (`scim`). Renders into the provider's `claimsSyncMode`.
- Made `bifrost.scim.config.apiToken` optional for the Okta provider — removed it from the Okta config `required` set (it was contradicting the docs, which describe the API token as optional and only needed for 24-hour background user/group reconciliation). SCIM validation now requires only `issuerUrl`, `clientId`, and `clientSecret`.

### 2.1.35

- Added `bifrost.plugins.otel.config.traces_enabled` (and `profiles[*].traces_enabled`, default `true`) — set `false` for a metrics-only profile where no traces are sent and `collector_url` is not required. Renders into `traces_enabled`.
- Added `bifrost.plugins.otel.config.trace_headers` and `metrics_headers` (and their `profiles[*]` forms) — extra headers sent only to the trace or metrics endpoint, overlaid on the shared `headers` (same key wins), e.g. a Databricks table name required only on metrics. Render into `trace_headers` / `metrics_headers`.
- Added top-level `bifrost.setupToken` — the operator-provisioned bootstrap secret required to create the first admin account when none exists (supports `env.`/`vault.` prefixes and the `BIFROST_SETUP_TOKEN` env var). Renders into `setup_token`.
- Added `bifrost.server.pluginDownloadPrivateAllowlist` (array of hostnames/IPs/CIDRs) to let custom plugin (`.so`) downloads reach trusted internal hosts that resolve to private/loopback/link-local/CGNAT addresses, blocked by default to prevent SSRF. Renders into `server.plugin_download_private_allowlist`.
- Added `http2_ping_interval_in_seconds` (0–3600, `0` disables) to provider `network_config` — sends a client-initiated HTTP/2 keepalive PING after that many idle seconds; only applies when `enforce_http2` is set. Renders into `network_config.http2_ping_interval_in_seconds`.
- Added inline `oauthConfig` to `bifrost.mcp.clientConfigs[]` (`clientId`, `clientSecret`, `authorizeUrl`, `tokenUrl`, `registrationUrl`, `scopes`; all optional) for `authType` `oauth`/`per_user_oauth`, so OAuth can be declared inline instead of pre-creating a config — missing URLs and client IDs are discovered/registered during admin verification. Renders into `oauth_config`. (`oauthConfigId` is now Bifrost-managed and is no longer emitted.)
- Added `tokenExchange` to `bifrost.mcp.clientConfigs[]` (`audience`, `useIdpCredentials`, `clientId`, `clientSecret`, `authorizationServerUrl`, `scopes`) for the new `token_exchange` auth type (Enterprise builds), exchanging each caller's IDP token for a short-lived token scoped to the server's audience. Renders into `token_exchange`.
- Added `needsSessionStickiness` to `bifrost.mcp.clientConfigs[]` (HTTP servers only) to choose one persistent connection reused across callers (`true`) or a fresh connection per call (`false`, default). Renders into `needs_session_stickiness`.
- Documented `endpoints` on the `bedrock` and `bedrock_mantle` key examples (AWS PrivateLink interface VPC endpoint hosts: `runtime`, `control_plane`, `mantle`, `agent_runtime`, `s3`). Passes through into `bedrock_key_config.endpoints` / `bedrock_mantle_key_config.endpoints`.
- Extended `bifrost.governance.budgets[]` with quarterly resets (`reset_duration: "1Q"`) and `reset_config.quarter_start_month` (1–12, sets the fiscal Q1 month). Passes through into `budgets[].reset_config`.
- Added `target` (`llm` default, or `mcp`) to `bifrost.governance` guardrail rules to select the rule's execution target. Passes through into the rule's `target`.

### 2.1.34

- Added `bifrost.scim.config.roleResolutionStrategy` (`highestPermissionCount` default, or `order`) to pick a single role when a user matches multiple `attributeRoleMappings` — most-permissioned role vs first match in the list. Passes through into `scim_config.config.roleResolutionStrategy`.

### 2.1.33

- Fixed Helm schema validation failure for multi-profile OTEL configs (`bifrost.plugins.otel.config.profiles`), introduced by the `export_timeout` default in 2.1.32.

### 2.1.32

- Extended `bifrost.accessProfiles[].provider_configs[]` with `blacklisted_models` (denylist that wins over `allowed_models`; `["*"]` blocks every model, while an empty or omitted list blocks none), `weight` (load-balancer seed weight; `null` opts out), and `model_budgets[]` (per-model budget groups; each entry requires `model_name` and may carry optional `budgets[]` and a `rate_limit`). These pass through into `access_profiles[].provider_configs[]`.
- Added `bifrost.scim.config.additionalScopes` (Okta) — an array of extra OAuth scopes requested on top of the base `openid/profile/email/offline_access` set, for Custom Authorization Servers where claims like `groups` are gated behind a scope Bifrost does not request by default. Passes through into `scim_config.config.additionalScopes`.
- Added `bifrost.framework.pricing.liveModelsSyncInterval` (default `3600` seconds, minimum `60`, `0` disables) to control how often each provider's list-models response is re-fetched in the background. Renders into `framework.pricing.live_models_sync_interval`.
- Added `storage.configStore.connMaxIdleTime` and `storage.logsStore.connMaxIdleTime` (Go duration, e.g. `5m`) to cap how long an idle PostgreSQL connection is kept before closing, so bursts above `maxIdleConns` stop churning physical connections. Each renders into its store's `conn_max_idle_time`.
- Added `storage.logsStore.matviewRefreshTimeout` (Go duration, min 30s, max 30m; unset derives 5× the refresh interval, at least 5m) to bound a single materialized-view refresh pass. Renders into `logs_store.matview_refresh_timeout`.
- Added `bifrost.plugins.otel.config.export_timeout` (seconds, 1–60, default 5) to bound a single trace export — the only timeout on gRPC exports. Renders into the OTEL plugin config's `export_timeout` (also wired the field through `_helpers.tpl`), and is omitted from the generated config when unset (or `0`).
- Added `postgresql.external.passwordCommand.cache_ttl` (Go duration, default 60s) to control how long a resolved password is reused across new physical connections instead of re-running the command per connection. Passes through into `password_command.cache_ttl`.

### 2.1.31

- Added `bifrost.guardrails.rules[].stream_replay_event_interval_ms` to configure the delay between buffered events after block-capable output guardrails allow a streaming response; `0` keeps immediate delivery.

### 2.1.30

- Added `bifrost.client.retainContentInObjectStorage` (default off, commented out) to keep full request/response content in object storage when content logging is disabled — via the global `disableContentLogging` setting or the `x-bf-disable-content-logging` header — instead of dropping it. The content is hidden: the database row stays metadata-only and the UI/API never fetch the payload back, so it is only readable with direct access to the bucket. Requires `storage.logsStore.objectStorage.enabled: true`; without it the content is dropped as before. Renders into `client.retain_content_in_object_storage`.
- Added top-level `bifrost.webhooks[]` endpoint declarations (name/url/events plus per-endpoint delivery tuning like `include_response`, `max_retries`, retry backoff, timeouts, and `max_concurrent_deliveries`), reconciled by name at startup. Renders directly into the top-level `webhooks` array. Also added `bifrost.client.webhookConfig.deliveryHistoryRetentionDays` (global delivery-history retention), rendering into `client.webhook_config.delivery_history_retention_days`.
- Added `bifrost.loadBalancer.appendFallbacksToPinned` (default off) to append healthy providers eligible for a request's model as fallbacks behind a pinned provider. Renders into `load_balancer_config.append_fallbacks_to_pinned`.
- Added audit-log object-storage archival tuning `bifrost.auditLogs.archiveInterval` (default `24h`), `archiveGracePeriod` (default `15m`), and `archiveMaxObjectBytes` (default 128MiB), rendering into `audit_logs.archive_interval` / `archive_grace_period` / `archive_max_object_bytes`.
- Added `keep_alive_timeout_in_seconds` to provider `network_config` (default 30) to drop idle pooled connections before the upstream closes them. Renders into `network_config.keep_alive_timeout_in_seconds`.
- Added `use_anthropic_endpoints` to provider keys (deepseek/fireworks/vllm/sgl) and to per-alias configs, routing chat completions and responses through Anthropic-compatible endpoints. Passes through into each key / alias as `use_anthropic_endpoints`.
- Added SCIM auth-proxy / identity-aware-proxy support via `bifrost.scim.config.authProxy` (shared across all SCIM providers), for deployments fronted by a Zero Trust / ZTNA proxy — Cloudflare Access, a generic OIDC proxy, or AWS ALB. Carries `enabled`, `provider`, `mode` (`login_only`/`full`), the JWKS fields (`issuerUrl`/`jwksUrl`/`audience`/`allowedAudiences`/`headerName`), and the AWS ALB fields (`expectedSigner`/`region`/`publicKeyBaseUrl`), plus `userIdClaim`. Renders into `scim_config.config.authProxy`. (Also synced the field into the source-of-truth `transports/config.schema.json` so the generated config validates at startup.)

### 2.1.29

- Added `bifrost.scim.config.provisioningToken` and `claimScimAttributes` to the Okta, Entra, SailPoint, and generic OIDC SCIM providers, so inbound SCIM provisioning can be seeded declaratively instead of via the dashboard. Both render into `scim_config.config`. Generate a token with `openssl rand -base64 32 | tr '+/' '-_' | tr -d '='` (supports `env.` prefix).
- Added `request_headers` to the OTEL plugin config (`bifrost.plugins.otel.config.request_headers` and `profiles[*].request_headers`) to capture request headers as span attributes. Renders into `request_headers`.
- Added `bifrost.client.dualCredentialConflictBehavior` to control what happens when an inference request presents both an IDP access token and a virtual key (`x-bf-vk`). Accepts `"error"` (reject with 400), `"prefer_vk"` (drop IDP token, use VK), or `"prefer_idp"` (default, IDP token wins). Renders into `client.dual_credential_conflict_behavior`.

### 2.1.28

- Restored `runAsUser: 1000` defaults in `podSecurityContext` and `securityContext` (dropped in 2.1.27). Images before v1.6.4 use a non-numeric `USER appuser`, so kubelet could not verify `runAsNonRoot: true` and pods failed with CreateContainerConfigError. OpenShift (restricted-v2) users unset the pins with explicit nulls: `podSecurityContext.runAsUser: null`, `podSecurityContext.fsGroup: null`, `securityContext.runAsUser: null`.
- Added `project_id` to `bifrost.providers.bedrock.keys[*].bedrock_key_config` (renders into `bedrock_key_config.project_id`) and `bifrost.providers.bedrock_mantle.keys[*].bedrock_mantle_key_config` (renders into `bedrock_mantle_key_config.project_id`) for AWS project scoping via the OpenAI-Project / anthropic-workspace-id headers.
- Updated the per-alias `project_id` description: it is now a shared cross-provider override (Vertex GCP project; Bedrock/Bedrock Mantle AWS project header).

### 2.1.27

> **Known issue - use 2.1.28 instead.** This version dropped `runAsUser: 1000`
> from the default security contexts. With any image before v1.6.4 (including
> the chart's default), kubelet cannot verify `runAsNonRoot: true` against the
> image's non-numeric `USER appuser` and pods fail with
> `CreateContainerConfigError: container has runAsNonRoot and image has
> non-numeric user (appuser)`. If you must stay on 2.1.27, set
> `podSecurityContext.runAsUser: 1000` and `securityContext.runAsUser: 1000`
> in your values, or use image v1.6.4+. On OpenShift (restricted-v2), 2.1.27
> works as-is since the SCC injects a numeric UID; pair it with image v1.6.4+
> and `podSecurityContext.fsGroup: null` (see the OpenShift section under
> Installation).

- Added `bifrost.auditLogs.objectStorage` for archiving audit events to S3/GCS. Supports `type` (s3/gcs), `bucket`, `prefix`, `compress`, and full S3 credential fields (`region`, `endpoint`, `accessKeyId`, `secretAccessKey`, `sessionToken`, `roleArn`, `forcePathStyle`) and GCS fields (`projectId`, `credentialsJson`). Renders into `audit_logs.object_storage`.
- Added `bifrost.schemaUrl` to override the generated `config.json` `$schema` location for isolated deployments. It accepts HTTP(S), `file://`, or filesystem paths. When set, it is also exported as `BIFROST_SCHEMA_URL` in the pod; when empty (default), the env var is not injected and the public schema URL is used.
- Added `force_single_region` to `bifrost.providers.vertex.keys[*].vertex_key_config`. When `true`, skips automatic promotion of multi-region-only models to a multi-region endpoint. Enable for provisioned throughput. Renders into `vertex_key_config.force_single_region`.
- Added `calendar_aligned` to `bifrost.accessProfiles[*]` (top-level on each profile). Snaps all budget and rate-limit reset windows to calendar boundaries for the profile. Passes through directly into `access_profiles[*].calendar_aligned`.
- Added `calendar_aligned` to `bifrost.accessProfiles[*].budgets[*]` and `bifrost.accessProfiles[*].provider_configs[*].budgets[*]`. Schema previously blocked this field via `additionalProperties: false`; now parity with `governance.budgets[*].calendar_aligned`.
- Added `calendar_aligned` rendering for `bifrost.governance.virtualKeys[*].calendar_aligned`. Was in schema but not rendered into config. Now emits `virtual_keys[*].calendar_aligned` in the generated config.
- Documented `calendar_aligned` in the `bifrost.governance.budgets[*]` example. Was already schema-supported; now shown in the `values.yaml` commented example.
- Added `bifrost.alerting` for declarative alert channels and rules. Supports `history_retention_days`, `webhook_network` (`allow_http`, `allow_private_network`), `channels[]` (slack, microsoft_teams, pagerduty, webhook), and `rules[]` (CEL-expression-based, governance-scope-aware). Renders into `alerting`.
- `postgresql.external.port` now accepts a string in addition to an integer, enabling env-variable substitution via `env.VAR_NAME` references when mounting port from a Kubernetes secret. Renders into `postgres_config.port`.
- `bifrost.mcp.toolGroups[*].id` — optional integer DB ID for an existing MCP tool group. When set, the reconciler updates the group by ID instead of matching by name. Renders into `mcp.tool_groups[*].id`.
- Added `bifrost.mcp.virtualMcps` for declarative Virtual MCPs: named bundles of tools from one or more MCP clients, served at `/mcp/<endpointSlug>` and attachable to virtual keys. Supports `id`, `name`, `endpointSlug`, `description`, `enabled`, `tools[]` (`mcpClientId`/`mcpClientName`, `toolNames`), and `virtualKeyIds`. Renders into `mcp.virtual_mcps`. This is the canonical key; `bifrost.mcp.toolGroups` (rendering `mcp.tool_groups`) is deprecated and kept for backward compatibility.

### 2.1.26

- Added `bifrost.client.mcpServerAuthMode` (`headers` | `both` | `oauth`) and `bifrost.client.oauth2ServerConfig` (`issuerUrl`, `authCodeTtl`, `accessTokenTtl`, `disableVkIdentity`) to control how `/mcp` authenticates inbound MCP clients. Renders into `client.mcp_server_auth_mode` and `client.oauth2_server_config`. `authCodeTtl` is capped at 900 seconds.
- Added ClickHouse as a `storage.logsStore.type` option. Set `type: clickhouse` and a `storage.logsStore.clickhouse` block (`host` required; optional `port`, `database`, `username`, `password`, `protocol`, `secure`, `dialTimeout`, `cluster`). Renders into `logs_store` with `type: clickhouse`.
- Added the `bedrock_mantle` provider with `bedrock_mantle_key_config` (`region` required; optional `access_key`, `secret_key`, `session_token`, `role_arn`, `external_id`, `session_name`). Added the key-config schema and mutual-exclusion validation in `values.schema.json`.
- Added `toolExecutionTimeout` to `bifrost.mcp.clientConfigs[]` as a per-server override of the global `toolManagerConfig.toolExecutionTimeout`. Accepts a Go duration string (e.g. `"30s"`) or a bare integer treated as seconds. Renders into `mcp.client_configs[].tool_execution_timeout`.
- Added `expires_at` to `bifrost.governance.virtualKeys[]`. Optional RFC3339 timestamp; requests using the virtual key are rejected once it passes. Omit for a key that never expires.

### 2.1.25

- Added `bifrost.circuitBreakerConfig`. Renders into `circuit_breaker_config` in the generated config JSON.
- Extended `bifrost.loadBalancer` with four new behavioural flags: `directionSelectionEnabled`, `routeSelectionEnabled`, `rerouteFailedDirections`, and `pruneFailedFallbacks`. All are optional booleans; omitting a flag preserves the server default rather than forcing a value. Renders into the corresponding config.json fields inside `load_balancer_config`.
- Added `evaluation_mode` to guardrail rules. Accepts `bundled` (default, evaluate all turns together) or `per_turn` (evaluate each turn independently). Set under `bifrost.guardrails.rules[].evaluation_mode`.
- Added `group_traces_by_session` to the OTEL and Datadog plugin configs. When `true`, requests sharing the same `x-bf-session-id` header are grouped into a single trace. An inbound W3C `traceparent` always takes priority. Defaults to `false`.
- Added `storage.configStore.vaultStore` to `values.yaml` with full commented-out examples for all three backends: `aws-secrets-manager`, `gcp-secret-manager`, and `hashicorp-vault`. Set `accessMode: read_and_write` to automatically store plaintext config fields as vault secrets; `read_only` (default) only resolves existing `vault.<path>` references.
- `dns_names` in cluster discovery config now accepts `env.VAR_NAME` references in addition to literal hostnames, consistent with how other secret-bearing fields work across the chart.

### 2.1.24

- `allow_private_network` (provider `networkConfig`) is now rendered by `_helpers.tpl`; it was in the schema but never wired in, so it had no effect.
- `bifrost.envLabel` (max 10 chars) → `env_label`; shows an environment label in the management UI sidebar.
- Datadog plugin: separate `agent_host`/`agent_port` and `dogstatsd_host`/`dogstatsd_port` as an alternative to the combined `*_addr` (defaults `8126`/`8125`).
- `passwordCommand` for the PostgreSQL store (config + logs): runs a command that prints the password on stdout.
- Async log `writer` tuning block (`maxBatchSize`, `batchInterval`, `maxBatchBytes`, `writeQueueCapacity`, `deferredUsageConcurrency`) for SQLite and PostgreSQL.
- Deployment update strategy via top-level `strategy` (Deployment only); empty `{}` keeps the Kubernetes default.
- `bifrost.client.allowDirectKeys` and `bifrost.client.mcpExternalClientUrl`; previously unmapped in `_helpers.tpl` and silently dropped, now render.
- `blacklisted_models` alongside `allowed_models` in provider config.
- `bifrost.skillsRegistry` (`enabled` + `skills[]`) rendered verbatim into `skills_registry`.

### 2.1.23

- Introduced `bifrost.governance.complexityAnalyzerConfig` for complexity router boundaries/keywords; renders into `governance.complexity_analyzer_config`.
- `pluginSpanFilter` (`mode`/`plugins`) is now supported in OTEL config (single- and multi-profile), with a shared `$defs` definition reused across OTEL, Datadog, and BigQuery connectors.
- Brought `plugin_span_filter` support to the Datadog plugin config.
- New `bigquery` plugin defintion: `project_id`, `dataset_id`, `table_id`, `location`, `service_account_key`, `create_table_if_not_exists`, `flush_interval_seconds`, `buffer_size`, `custom_labels`, `disable_content_logging`, `request_headers`, `plugin_span_filter`.
- Extended Datadog plugin with `ml_app`, `dogstatsd_addr`, `enable_metrics`, `enable_llm_obs`, `agentless`, `api_key` (required when agentless), and `site`. Credentials support `env.VAR_NAME`.
- `key_ids` is now accepted in nested provider config inside virtual providers. Use `["*"]` for all keys; empty/omitted denies all (v2 default).
- New `kafka` plugin definition: requires `brokers` + `topic`; optional SASL, TLS, `compression`, `batch_size`, `flush_interval_ms`, `auto_create_topic`, `disable_content_logging`, `plugin_span_filter`.
- New `pubsub` plugin definition: requires `project_id` + `topic_id`; optional `service_account_key` (or ADC), `auto_create_topic`, `disable_content_logging`, `plugin_span_filter`.
- Introduced `bifrost.framework.pricing.mcpLibraryUrl` and `mcpLibrarySyncInterval` for configuring a custom MCP server catalog.
- `ingress` now accepts a named map where each key produces a separate `Ingress` named `<release>-<key>`. Legacy `ingress.enabled` shape is unchanged.
- Configurable HTTP server read buffer size via `bifrost.server.readBufferSize` (controls header-reading buffer; default 65536 bytes). Maps to `server.read_buffer_size` in config.json.

### 2.1.22

- Added `bifrost.governance.roles` array to `values.yaml`, `values.schema.json`, and `_helpers.tpl`. Each role requires a `name` and accepts optional `description`, `dac` (`own-data` | `team-data` | `all-data`, default `all-data`), `access_profile`, and `permissions[]` (`resource` + `operation`).
- `bifrost.plugins.otel.config` now accepts either the existing single-profile shape or a new `profiles` wrapper (`otelProfilesConfig`) with an array of profiles. Each profile is independently enabled/disabled. A shared `plugin_span_filter` can be set at the top level in either shape.
- Added `disable_content_logging` to OTEL config (both single-profile and per-profile). When `true`, message content (input/output messages, embeddings, tool definitions, tool call arguments/results) is dropped from exported spans — only metadata (model, tokens, latency) is sent to the collector.
- Added `otelPluginSpanFilter` (`mode`: `include`/`exclude`, `plugins` array) to the OTEL config schema, available in both single-profile and multi-profile shapes.
- Added `calendar_aligned` to `bifrost.governance.modelConfigs[]`. 
- Added `model_config_id` and `customer_id` as budget owner fields in `governance.budgets[]`, alongside the existing `virtual_key_id`, `provider_config_id`, and `team_id`.
- Extended `attributeTeamMappings` and `attributeBusinessUnitMappings` in SCIM auth config with optional `attributeType` (`user` | `group`) and `attributeValue` fields to enable SCIM-driven team/business-unit provisioning.
- Added OAuth MCP client config example to `values.yaml` showing `authType: oauth` with `oauthConfigId`.
- Added `bifrost.sourceOfTruth` (`split` | `config.json`, optional). When set to `"config.json"`, sections explicitly present in the file become authoritative on startup — database-only rows for those sections are pruned. Omitting the field preserves the default `"split"` merge behavior.
- Added `allow_private_network` to `networkConfig` in `values.schema.json`. When `true`, allows connections to RFC 1918 private IPs (10.x, 172.16.x, 192.168.x) — useful for providers on a k8s pod network, LAN, or private VPC.

### 2.1.21

- Add `per_user_oauth`/`per_user_headers` to `authType` enum in mcpClientConfig
- Added `scope` and `scope_id` fields to `bifrost.governance.modelConfigs[]` items in `values.yaml` and `values.schema.json`. `scope` accepts `"global"` (default, applies to all traffic) or `"virtual_key"` (applies to a specific virtual key); `scope_id` is required when `scope` is `"virtual_key"` and must reference a virtual key `id`. The `_helpers.tpl` already passes `modelConfigs` through as-is so no template change was needed.

### 2.1.20

- Added `tlsConfig` to `bifrost.mcp.clientConfigs[]` for HTTP and SSE MCP connection types:
  - `insecureSkipVerify` — disable TLS certificate verification (development/testing only; takes priority over `caCertPem`).
  - `caCertPem` — PEM-encoded CA certificate for MCP servers that use a self-signed or private CA. Accepts a literal PEM string or an `env.VAR_NAME` reference (e.g. `"env.MY_MCP_CA_CERT"`).
  - Chart maps `tlsConfig.insecureSkipVerify` → `tls_config.insecure_skip_verify` and `tlsConfig.caCertPem` → `tls_config.ca_cert_pem` in the generated config JSON.
- Added `authServerType` to the Okta SCIM config in `values.schema.json` and `config.schema.json`. Accepts `"org"` (Org Authorization Server) or `"custom"` (Custom Authorization Server); auto-detected from the issuer URL when omitted. Previously the field was documented but rejected by `additionalProperties: false` in both schemas.
- Added `attributeRoleMappings`, `attributeTeamMappings`, and `attributeBusinessUnitMappings` to the Okta provider branch in `config.schema.json`, aligning the transport runtime schema with the Helm chart schema which already included them.

### 2.1.19

- Added `bifrost.modelCatalog.modelParametersUrl` to `values.yaml`, `values.schema.json`, and `_helpers.tpl`, allowing operators to override the URL Bifrost uses to fetch model parameter definitions.
- Added `existingSecret` support for hosted PostgreSQL (`postgresql.enabled: true`). Set `postgresql.auth.existingSecret` and `postgresql.auth.passwordKey` to reference a Kubernetes secret (e.g. from Vault Secrets Operator) instead of a plaintext password in values. Both the postgres pod and the bifrost pod will read the password from the secret; the chart-managed secret is not created when `existingSecret` is set.
- Added `postgresql.primary.podSecurityContext` and `postgresql.primary.containerSecurityContext` to allow configuring pod- and container-level security contexts on the hosted PostgreSQL deployment. Defaults to `podSecurityContext: { fsGroup: 999 }` (preserving prior behaviour) and `containerSecurityContext: {}` (no container security context). Required for clusters enforcing strict Kyverno/OPA policies (e.g. `runAsNonRoot`, `allowPrivilegeEscalation: false`, `capabilities.drop: [ALL]`, `seccompProfile`).
- Added `bifrost.featureFlags` map to `values.yaml` and `_helpers.tpl`. Renders into `feature_flags.flags` in the generated config JSON. Each entry accepts a literal boolean or `"env.NAME"` string.
- Fixed Deployment not exposing the cluster gRPC container port; fixed `service.yaml` missing the gRPC service port. Both now match StatefulSet/headless service behaviour.
- Fixed Weaviate PVC rendering when `vectorStore.weaviate.persistence.enabled=false`; PVC is now gated on persistence being enabled.
- Fixed Redis probes passing password via `-a` flag in process args; switched to `REDISCLI_AUTH` env var.
- Fixed nondeterministic env var order for `providerSecrets` and `weaviate.env` map iterations; keys are now sorted with `sortAlpha`.
- Corrected guardrail `timeout` examples in `values.yaml`: provider default is `30s`, rule default is `60s`.

### 2.1.18

- Added `bifrost.framework.pricing.modelParametersUrl` to `values.yaml`, `values.schema.json`, and `_helpers.tpl`, allowing operators to override the URL Bifrost uses to fetch model parameter definitions.

### 2.1.17

- Added `max_turns_to_send` to guardrail rules. The integer caps how many historical conversation turns are sent to the guardrail provider on apply; the latest message is always included on top, and `0` (default) sends all turns. Wired into `values.schema.json`, `config.schema.json`, and `templates/_helpers.tpl` so it renders into `guardrails_config.guardrail_rules[].max_turns_to_send`.
- Extended SCIM/SSO support so attribute mappings work for every supported provider, not just Keycloak:
  - Added `attributeRoleMappings`, `attributeTeamMappings`, and `attributeBusinessUnitMappings` to `bifrost.scim.config` for the Okta and Entra (Azure AD) provider branches. Previously these fields were rejected by `additionalProperties: false` even though the enterprise runtime renders them into `config.json`.
  - Tightened the existing Keycloak mapping items from the placeholder `{type: object}` to a strict shape (`attribute`, `value`, plus `role`/`team`/`business_unit`, `additionalProperties: false`) so typos surface at `helm template` time. The same strict item shape is applied to Okta, Entra, Zitadel, and Google.
  - Added two more SCIM providers to the schema enum and provided full config blocks for them: `zitadel` (`domain`, `clientId`, optional `clientSecret`/`projectId`/`audience`, plus service-account fields for Management API access) and `google` (Google Workspace OIDC with `domain`, `clientId`, `credentialMode`, service-account sources, and `adminEmail` for domain-wide delegation).
  - Added matching `helm template`-time validation in `_helpers.tpl` for Zitadel (requires `domain`, `clientId`) and Google Workspace (requires `domain`, `clientId`).
  - Documented every new field as commented examples under `bifrost.scim.config` in `values.yaml`.

### 2.1.16

- Widened `bifrost.mcp.toolManagerConfig.toolExecutionTimeout` in `values.schema.json` from `integer` to `["integer", "string"]` so a Go duration string like `"30s"` or `"2m"` is accepted alongside the legacy bare integer. Updated the description to clarify "integer = seconds, string = Go duration" and recommend the string form, and changed the default from `30` to `"30s"`.
- Updated the `values.yaml` example to use `toolExecutionTimeout: "30s"` instead of `toolExecutionTimeout: 30`, matching the new recommended form.
- Paired with the upstream runtime fix (PR #3432) that reinterprets bare integers on this field as seconds rather than nanoseconds, and includes `mcp.tool_manager_config` in the client config hash so file-level changes survive the hash-based reconciliation pipeline on restart.

### 2.1.15

- Added `storage.logsStore.matviewRefreshInterval` to `values.yaml` and `values.schema.json`, letting operators control how often PostgreSQL materialized views are refreshed in the logs store (e.g. `"30s"`, `"5m"`, `"1h"`; minimum `5s`).
- Wired `matviewRefreshInterval` through `_helpers.tpl` so it renders into the generated PostgreSQL `logs_store.matview_refresh_interval` field when set, and is omitted when not.
- Bumped `appVersion` from `1.5.0-prerelease7` to `1.5.0` (first chart release pinned to the stable `1.5.0` app image).

### 2.1.14

- Removed the obsolete `bifrost.client.allowDirectKeys` assertion from `validate-helm-config-fields.sh`. The field was deleted from the chart schema and codebase in a prior release, so the test was rendering an invalid values file and helm was rejecting it via `additionalProperties: false`.
- Hardened `render_config()` in `validate-helm-config-fields.sh` so a failing `helm template` actually surfaces its stderr instead of being swallowed by the script's `set -e` (the previous post-hoc `$?` check was unreachable).

### 2.1.13

- Surfaced `bifrost.client.enforceAuthOnInference` in `values.yaml` as a commented default with usage notes. The field was already wired in `_helpers.tpl` to render to `client.enforce_auth_on_inference` and declared in `values.schema.json`; this change makes the knob discoverable without altering default rendered config.
- Marked `bifrost.client.enforceGovernanceHeader` as deprecated in `values.yaml` (use `enforceAuthOnInference` instead). Schema description was already deprecated in 2.1.11.

### 2.1.12

- Added Helm support for `storage.logsStore.objectStorageExcludeFields` and render path to `logs_store.object_storage_exclude_fields` in generated config.

### 2.1.11

- Added `description` and `default` fields to numerous properties that previously had neither, including `initialPoolSize`, `disableDbPingsInHealth`, `logRetentionDays`, `asyncJobResultTTL`, `mcpAgentDepth`, `mcpToolExecutionTimeout`, `hideDeletedVirtualKeysInFilters`, `mcpDisableAutoToolInject`, and MCP `toolManagerConfig` fields
- Added `additionalProperties: false` to multiple objects (`bifrost.config`, `bifrost.pricing`, `proxyConfig`, `concurrencyConfig`, `providerConfig`, `credentialsSecret`, and auth provider configs) to reject unknown keys at validation time
- Added three new `bifrost.client` fields:
  - `allowPerRequestContentStorageOverride` — controls whether per-request headers can override content logging behavior
  - `allowPerRequestRawOverride` — controls whether per-request headers can override raw provider request/response passthrough
  - `mcpExternalBaseUrl` — public base URL for OAuth callbacks and discovery metadata behind a reverse proxy, supporting both string and env-var object forms
- Added two new `bifrost.cluster.discovery` fields:
  - `bindPort` — port to bind for cluster communication
  - `dialTimeout` — timeout for discovery dial operations as a Go duration string
- Changed `allowedOrigins` items from `oneOf` to `anyOf` and removed the redundant `not: { const: "*" }` constraint on the URI branch
- Tightened the env-var pattern to require a valid identifier start character (`[A-Za-z_]`) for proxyConfig.url
- Expanded `toolSyncInterval` to accept either a Go duration string (with a stricter regex) or a legacy integer (nanoseconds) for backward compatibility.
- Marked `enforceGovernanceHeader` as deprecated in its description
- Added `mdnsService` description for local network discovery

### 2.1.10

- Added `bifrost.cluster.grpc` block for the cluster gRPC counter-sync transport (enterprise):
  - New values: `bifrost.cluster.grpc.port` (default `10102`) and `bifrost.cluster.grpc.dialTimeoutSeconds` (default `5`).
  - Rendered into `cluster_config.grpc` (`port`, `dial_timeout_seconds`) by `templates/_helpers.tpl`.
  - StatefulSet exposes the port as a named `grpc` container port; `service-headless` exposes it as a named service port so peers can dial each other.
  - Both port additions are guarded by `if .Values.bifrost.cluster.grpc` so values overrides that omit the block render cleanly.

### 2.1.9

- Added Kubernetes pod-discovery RBAC templates for cluster discovery:
  - Added `templates/rbac.yaml` to render a namespaced `Role`/`RoleBinding` for pod `get/list/watch`.
  - Added `rbac.podDiscovery.enabled` to `values.yaml` and `values.schema.json` for controlled enablement (defaults to `true`).
  - RBAC resources render only when `rbac.podDiscovery.enabled`, `bifrost.cluster.enabled`, and `bifrost.cluster.discovery.enabled` are true, with discovery `type: kubernetes`.

### 2.1.8

- Added provider key backward compatibility in Helm rendering:
  - If `bifrost.providers.<provider>.keys[].id` is omitted and `name` is present, Helm now auto-populates `id = name`.
  - This preserves legacy values files that only defined key names while still supporting `governance.virtualKeys[].provider_configs[].key_ids`.

### 2.1.7

- Added semantic cache Helm layers and examples:
  - Added Redis deployment template for semantic cache.
  - Extended Helm values/schema coverage for semantic cache and client-config examples.
- Added enterprise/governance Helm support:
  - Added governance `business_units` support in Helm schema/template rendering.
  - Added deferred virtual-key/provider-config budget ordering handling in Helm rendering.
- Added MCP tool-groups support in Helm:
  - Added `mcp.tool_groups` config support with governance bindings.
  - Added camelCase alias compatibility for related Helm config fields.

### 2.1.6

- Includes unreleased `2.1.5` changes
- Built-in plugin versioning for DB-backed deployments:
  - Added `version` field support for built-in plugins.
  - Added default `version: 1` for built-in plugins in `values.yaml` (`telemetry`, `logging`, `governance`, `maxim`, `semanticCache`, `otel`, `datadog`).
  - Updated `_helpers.tpl` to include plugin `version` in rendered config when set (cast as integer).
- Updated StatefulSet PVC template labels to be immutable-safe:
  - `spec.volumeClaimTemplates.metadata.labels` now uses stable selector labels (without chart/app version labels).
- Governance schema and validation updates:
  - Added `governance.budgets[].virtual_key_id` support.
  - Removed stale `budget_id` references from virtual keys and provider configs in templates/tests.
  - `validate-helm-config-fields.sh` assertions were updated accordingly.
- Query/schema compatibility updates:
  - Tightened `query` validation in `values.schema.json` and `config.schema.json` to valid RuleGroupType shape (`null` or `{ combinator, rules }`).
- Config/input alias support updates:
  - Added support for `env.*` references in proxy/TLS fields (`ca_cert_pem`, `url`, `username`, `password`).
  - Added `provider_key_name` alias for routing targets and pricing overrides (resolved to `key_id` at config load time).
- MCP config improvements:
  - Added Go duration string support for `mcp.toolSyncInterval` (legacy numeric nanoseconds still supported).
  - Added hash-based MCP client config reconciliation for DB-backed config store updates.
- Upgrade impact:
  - Existing SQLite StatefulSets created from older chart templates may require a one-time StatefulSet recreation during upgrade because `spec.volumeClaimTemplates` is immutable in Kubernetes.
- Migration notes (only if upgrade fails with StatefulSet immutable-field error):
  1. Identify StatefulSet name and namespace for your Helm release.
  2. Delete only the StatefulSet while preserving dependents:
     - `kubectl delete statefulset <statefulset-name> -n <namespace> --cascade=orphan`
  3. Run Helm upgrade:
     - `helm upgrade <release-name> bifrost/bifrost -n <namespace> -f <values-file> --set image.tag=<tag>`
  4. If needed, re-apply/recreate the StatefulSet from the upgraded chart manifests.
  5. Verify PVCs are preserved and pods become healthy:
     - `kubectl get pvc -n <namespace>`
     - `kubectl get pods -n <namespace>`

### 2.1.5 (not released separately)

- Merged into `2.1.6` release notes above.

### 2.1.4

- Added stricter cluster discovery validation in Helm templates:
  - Require `bifrost.cluster.discovery.serviceName` when `bifrost.cluster.discovery.type` is `consul`, `etcd`, or `udp`.
  - For `udp` discovery, require both:
    - `bifrost.cluster.discovery.udpBroadcastPort`
    - `bifrost.cluster.discovery.allowedAddressSpace`
- Added/updated template fail-fast errors so invalid discovery config is rejected at render time instead of failing later at runtime.

### 2.1.3

- For `bifrost.cluster.discovery.type` set to `consul`, `etcd`, or `udp`, set `bifrost.cluster.discovery.serviceName` explicitly during upgrade.

### v2.1.2

- Removed `encryption_key` requirement — field is now optional; Bifrost will operate without encryption when omitted

### v2.1.1

- Made `bifrost.governance.virtualKeys[].value` optional — template no longer fails when the field is omitted, allowing the backend to auto-generate the virtual key value
- When `value` is absent, the rendered `config.json` omits the field entirely (consistent with other optional VK fields)

### v2.1.0-prerelease2 (prerelease)

- Synced helm `values.schema.json` with transport `config.schema.json` — fixed virtual key and budget drift:
  - Removed `required: [mcp_client_id]` constraint on `virtualKeys[].mcp_configs[]` items — canonical schema accepts either `mcp_client_id` (DB form) or `mcp_client_name` (config-file form, resolved to ID at startup)
  - Added `mcp_client_name` as an allowed property on `virtualKeys[].mcp_configs[]` items
  - Added `calendar_aligned` (boolean) on `virtualKeys[]` — field now lives on the virtual key, applies uniformly to all budgets under it
  - Removed stale `budget_id` from `virtualKeys[]` — `TableVirtualKey` has no `BudgetID`; budgets link via foreign key from the budget table
  - Removed stale `calendar_aligned` from `budgets[]` — moved to virtual key level

### v2.0.17

- Added object storage support (S3/GCS) for offloading log payloads from the database
- Added `storage.logsStore.objectStorage` configuration with S3 and GCS backend support
- Added object storage credential injection from Kubernetes secrets (`existingSecret`)
- Added `object_storage` schema to `config.schema.json` under `logs_store`
- Updated deployment and stateful templates with object storage secret env vars

### v2.0.16

- Fixed disabled custom plugins being completely removed from rendered config.json instead of being kept with `enabled: false`

### v2.0.15

- Synced helm schema with transport `config.schema.json` — added missing properties:
  - `client.mcpDisableAutoToolInject` — disable automatic MCP tool injection
  - `governance.budgets[].calendar_aligned` — snap budget resets to calendar boundaries
  - `governance.pricingOverrides` — scoped pricing overrides for the model catalog
  - `mcp.clientConfigs[].allowedExtraHeaders` — header allowlist per MCP client
  - `mcp.clientConfigs[].allowOnAllVirtualKeys` — make MCP server accessible to all virtual keys
  - `mcp.toolManagerConfig.disableAutoToolInject` — disable auto tool injection at manager level
  - `networkConfig.beta_header_overrides` — override Anthropic beta header support per provider
  - `websocket` — full WebSocket gateway tuning (connections, pool, transcript buffer)
- Fixed SSE `connectionString` not being rendered in `_helpers.tpl` for MCP clients
- Added template rendering for all new properties in `_helpers.tpl`

### v2.0.14

- Added `placement` and `order` fields to custom plugin schema and template rendering
- Added plugin property completeness check to `validate-helm-schema.sh`
- Added custom plugin placement/order rendering tests to `validate-helm-templates.sh`
- Added `PluginConfig` struct validation to `validate-go-config-fields.sh`

### v2.0.13

- Added missing client config properties: `asyncJobResultTTL`, `requiredHeaders`, `loggingHeaders`, `allowedHeaders`, `mcpAgentDepth`, `mcpToolExecutionTimeout`, `mcpCodeModeBindingLevel`, `mcpToolSyncInterval`, `hideDeletedVirtualKeysInFilters`
- Added MCP new fields: top-level `toolSyncInterval`, per-client `clientId`, `isCodeModeClient`, `toolSyncInterval`, `isPingAvailable`, `toolPricing`, and `codeModeBindingLevel` in tool manager config
- Added governance `modelConfigs` and `providers` top-level properties
- Added cluster `region` property
- Added guardrail provider `timeout` field (was missing from schema and template rendering)
- Fixed `isPingAvailable` rendering bug in `_helpers.tpl` (was using wrong key name)
- Added `is_ping_available` and `tool_pricing` to `config.schema.json` MCP client config
- Added new CI script `validate-go-config-fields.sh` for Go struct-to-schema drift detection
- Expanded all 3 existing CI validation scripts with Gap 1-8 property coverage

### v2.0.12

- Fixed health probe paths to use `/health` instead of `/metrics`

### v2.0.11

- Bumped appVersion to 1.4.11

### v2.0.10

- Added missing plugin config properties from Go implementations:
  - governance: `required_headers`, `is_enterprise`
  - logging: `disable_content_logging`, `logging_headers`
  - otel: `headers`, `tls_ca_cert`, `insecure`
  - telemetry: `custom_labels`

### v2.0.9

- Bumped appVersion to 1.4.8

### v2.0.8

- Added comprehensive config field coverage for all `config.schema.json` fields
- Added Pinecone vector store support (external only) with secret injection
- Added governance routing rules template support
- Added OTEL metrics fields (metrics_enabled, metrics_endpoint, metrics_push_interval)
- Added advanced Redis connection pool fields (pool_size, timeouts, idle conns, etc.)
- Added Weaviate timeout and className fields
- Expanded values.yaml with commented examples for all provider types (Azure, Vertex, Bedrock), network config, concurrency, proxy config, and governance entities
- Added helm config field validation CI test (246 assertions covering all config.schema.json fields)

### v2.0.7

- Previous release

### v2.0.6

- Fixes MCP client config template to convert camelCase Helm values to snake_case config format

### v2.0.5

- Fixes config field validation parity

### v2.0.2

- Added Qdrant vector store support with deployment, service, and PVC templates
- Added headless service template for StatefulSet DNS resolution
- Fixed gitignore pattern that was excluding template files from version control

### v2.0.1

- Added missing StatefulSet template for SQLite with persistence mode
- Added headless service for StatefulSet DNS resolution
- v2.0.0 documented StatefulSet support but the template was not included - this release fixes that

### v2.0.0 (Breaking Change)

#### StatefulSet for SQLite with Persistence

This release fixes the multi-attach volume error when running multiple replicas with SQLite storage mode.

#### What Changed

- When using `storage.mode: sqlite` with `storage.persistence.enabled: true`, Bifrost now deploys as a **StatefulSet** instead of a Deployment
- Each pod gets its own dedicated PersistentVolumeClaim (e.g., `data-bifrost-0`, `data-bifrost-1`, `data-bifrost-2`)
- A headless service is created for StatefulSet DNS resolution
- HorizontalPodAutoscaler now correctly references StatefulSet or Deployment based on storage configuration

#### Who Is Affected

- Users running SQLite mode with persistence enabled and multiple replicas
- Users upgrading existing SQLite deployments need to migrate (see below)

#### Who Is NOT Affected

- Users running PostgreSQL mode (`storage.mode: postgres`) - no changes, still uses Deployment
- Users running SQLite without persistence (`storage.persistence.enabled: false`)
- Users running SQLite with an existing PVC claim (`storage.persistence.existingClaim`)

#### Migration Guide for Existing SQLite Deployments

Since Kubernetes doesn't allow in-place conversion from Deployment to StatefulSet, you need to:

1. Back up your data (if needed)
2. Uninstall the existing release: `helm uninstall bifrost`
3. Delete the old PVC: `kubectl delete pvc bifrost-data`
4. Install with the new chart version: `helm install bifrost bifrost/bifrost --set image.tag=<latest-image>`

**Note:** For production high-availability setups, we recommend using PostgreSQL mode which scales horizontally without these concerns.

### v1.7.0

- Previous stable release with Deployment-based architecture for all storage modes

## Quick Start

```bash
# Add the Bifrost Helm repository
helm repo add bifrost https://maximhq.github.io/bifrost/helm-charts

# Update your local Helm chart repository cache
helm repo update

# Install Bifrost with default configuration (SQLite storage)
helm install bifrost bifrost/bifrost --set image.tag=v1.4.3
```

## Prerequisites

- Kubernetes 1.23+
- Helm 3.2.0+
- PV provisioner support in the underlying infrastructure (for persistent storage)

## Installation

### From Helm Repository (Recommended)

```bash
# Add repository
helm repo add bifrost https://maximhq.github.io/bifrost/helm-charts
helm repo update

# Install with default values
helm install bifrost bifrost/bifrost --set image.tag=v1.4.3

# Or install with custom values
helm install bifrost bifrost/bifrost -f my-values.yaml
```

### From Source

```bash
# Clone the repository
git clone https://github.com/maximhq/bifrost.git
cd bifrost/helm-charts

# Install from local chart
helm install bifrost ./bifrost --set image.tag=v1.5.2
```

### Interactive Installation

Use the included installation script for guided setup:

```bash
cd bifrost/helm-charts/bifrost
./scripts/install.sh
```

### OpenShift (restricted-v2 SCC)

The default install pins `runAsUser: 1000` (pod and container level) and
`podSecurityContext.fsGroup: 1000`. The UID pin is required on vanilla
Kubernetes: images before v1.6.4 declare a non-numeric `USER appuser`, so
kubelet cannot verify `runAsNonRoot: true` without an explicit numeric UID and
rejects the container with:

```text
container has runAsNonRoot and image has non-numeric user (appuser), cannot verify user is non-root
```

OpenShift's `restricted-v2` SCC enforces `MustRunAsRange` / `MustRunAs`
against the namespace's allocated UID/GID ranges and rejects those pinned
values at admission:

```text
fsGroup: Invalid value: []int64{1000}: 1000 is not an allowed group
```

To deploy on OpenShift, clear all three pins so the SCC can assign an
in-range UID/GID:

```yaml
podSecurityContext:
  # Helm merges maps, so `{}` does NOT clear these - you must use null.
  runAsUser: null
  fsGroup: null
  runAsNonRoot: true

securityContext:
  runAsUser: null
```

Or equivalently on the command line:

```bash
helm install bifrost bifrost/bifrost \
  --set image.tag=v1.6.4 \
  --set podSecurityContext.runAsUser=null \
  --set podSecurityContext.fsGroup=null \
  --set securityContext.runAsUser=null
```

Use image v1.6.4 or later on OpenShift. The SCC injects an arbitrary in-range
UID at admission (so `runAsNonRoot` verification always passes there), but
only v1.6.4+ images make the data directory group-0-owned and group-writable
at build time; earlier images assume UID 1000 owns `/app/data` and fail to
write `config.db` under an arbitrary UID.

The Bifrost image supports arbitrary UIDs with group 0: the data directory is
owned by group 0 and group-writable at build time, so the restricted-v2 UID
(with GID 0) can write `config.db` and `logs.db` — no custom SCC or `anyuid` is
needed.

> **Behavior change:** the entrypoint's ownership repair now runs only as root
> (uid 0). A non-root container that re-groups the data directory (for example
> Docker Compose `user: "1000:2000"`) will no longer have its ownership silently
> rewritten. Mount a volume already writable by the container's GID, or set
> `BIFROST_SKIP_WRITE_CHECK=1` to boot read-only against external stores (e.g.
> Postgres) even when `APP_DIR` is not writable.

## Configuration

### Image Configuration

| Parameter          | Description                    | Default                     |
| ------------------ | ------------------------------ | --------------------------- |
| `image.repository` | Container image repository     | `docker.io/maximhq/bifrost` |
| `image.tag`        | Container image tag (required) | `""`                        |
| `image.pullPolicy` | Image pull policy              | `IfNotPresent`              |

> **Important:** You must specify the `image.tag`. See available tags at [Docker Hub](https://hub.docker.com/r/maximhq/bifrost/tags).

### Enterprise Private Registry

For enterprise customers with private container registries, simply override the `image.repository` with your full registry URL:

```yaml
# Google Artifact Registry
image:
  repository: us-west1-docker.pkg.dev/bifrost-enterprise/your-org/bifrost
  tag: v1.5.0

# AWS ECR
image:
  repository: 123456789.dkr.ecr.us-east-1.amazonaws.com/bifrost
  tag: v1.5.0

# Azure Container Registry
image:
  repository: yourregistry.azurecr.io/bifrost
  tag: v1.5.0

# Self-hosted registry
image:
  repository: registry.yourcompany.com/ai/bifrost
  tag: v1.5.0
```

If your private registry requires authentication, configure `imagePullSecrets`:

```yaml
image:
  repository: us-west1-docker.pkg.dev/bifrost-enterprise/your-org/bifrost
  tag: v1.5.0

imagePullSecrets:
  - name: my-registry-secret
```

Create the secret beforehand. The key is read from `key.json` on standard input, so it never appears in a command line or the shell history; the `.dockerconfigjson` is written to a private directory that is removed when the step ends, also when it fails:

```bash
# Writes the pull Secret's .dockerconfigjson in a private directory: the
# key goes to base64 on stdin, so it reaches no command line, and no docker
# login or credential helper is involved. The directory is removed on exit.
(
  set -euo pipefail
  umask 077
  workdir="$(mktemp -d)" || exit 1
  [ -d "$workdir" ] || exit 1
  trap 'rm -rf "$workdir"' EXIT
  server='us-west1-docker.pkg.dev'
  auth="$( { printf '%s:' '_json_key'; cat key.json; } | base64 | tr -d '\n' )"
  printf '{"auths":{"%s":{"auth":"%s"}}}\n' "$server" "$auth" >"$workdir/config.json"
  # The auth must hold more than the user name, or the key was empty.
  [ "$auth" != "$(printf '%s:' '_json_key' | base64 | tr -d '\n')" ] \
    || { echo "no registry key was read for $server" >&2; exit 1; }
  grep -q "\"$server\":{\"auth\":\"[^\"]" "$workdir/config.json" \
    || { echo "the pull Secret file holds no auth for $server" >&2; exit 1; }
  kubectl create secret generic my-registry-secret \
    --from-file=.dockerconfigjson="$workdir/config.json" \
    --type=kubernetes.io/dockerconfigjson
)
```

### Storage Configuration

Bifrost supports two storage backends (SQLite and PostgreSQL) that can be configured independently for config and logs stores.

| Parameter                                      | Description                                                             | Default                    |
| ---------------------------------------------- | ----------------------------------------------------------------------- | -------------------------- |
| `storage.mode`                                 | Default storage backend (fallback when per-store type not set)          | `sqlite`                   |
| `storage.persistence.enabled`                  | Enable persistent storage for SQLite                                    | `true`                     |
| `storage.persistence.size`                     | Storage size                                                            | `10Gi`                     |
| `storage.configStore.enabled`                  | Enable configuration store                                              | `true`                     |
| `storage.configStore.type`                     | Config store backend: `sqlite`, `postgres`, or `""`                     | `""` (uses `storage.mode`) |
| `storage.logsStore.enabled`                    | Enable logs store                                                       | `true`                     |
| `storage.logsStore.type`                       | Logs store backend: `sqlite`, `postgres`, or `""`                       | `""` (uses `storage.mode`) |
| `storage.logsStore.postgres.password` | Password of the separate logs-store PostgreSQL. An inline password is rendered into the gateway ConfigMap; `existingSecret` keeps it in a Secret. | `""` |
| `storage.logsStore.postgres.enabled`           | Point the logs store at a separate external PostgreSQL than the config store (only applies when the logs store is postgres). When `false`, a postgres logs store shares the top-level `postgresql` connection. | `false` |
| `storage.logsStore.objectStorageExcludeFields` | Payload DB fields to keep in DB instead of offloading to object storage | `[]`                       |
| `storage.logsStore.objectStorageExcludeRequestTypes` | Request types whose logs stay in the DB and are not offloaded (e.g. `list_models`). Hidden logs are still offloaded | `[]` |
| `storage.logsStore.objectStorage.type` | Payload object storage backend: `s3`, `gcs`, or `azure` | Unset |
| `storage.logsStore.objectStorage.bucket` | Bucket name, or Azure Blob container name | Unset |
| `storage.logsStore.objectStorage.endpoint` | S3-compatible endpoint, or Azure Blob service URL for DefaultAzureCredential | Unset |
| `storage.logsStore.objectStorage.connectionString` | Azure Storage connection string or `env.VAR_NAME` reference; mutually exclusive with `endpoint` and `existingSecret` | Unset |
| `storage.logsStore.objectStorage.existingSecret` | Existing Kubernetes Secret containing object storage credentials | Unset |
| `storage.logsStore.objectStorage.connectionStringKey` | Azure connection-string key in `existingSecret` | `connection-string` |
| `storage.logsStore.objectStorage.format` | Payload encoding: `json` or `parquet` (S3/Azure only) | `json` |
| `storage.logsStore.objectStorage.compression` | JSON: `none`/`gzip`; Parquet: `none`/`gzip`/`snappy`/`zstd`; overrides legacy `compress` | JSON: `none` (`gzip` when `compress: true`); Parquet: `snappy` |

#### Azure Blob payload storage

Use `bucket` for the existing container and choose exactly one authentication mode. For workload identity or another DefaultAzureCredential source, set the Blob service URL:

```yaml
storage:
  logsStore:
    objectStorage:
      enabled: true
      type: azure
      bucket: bifrost-logs
      endpoint: https://mystorageaccount.blob.core.windows.net
```

Configure the pod's identity separately (for example, Azure workload identity through service-account annotations and pod labels). Object storage does not reuse Azure inference-provider credentials.

Alternatively, omit `endpoint` and supply `connectionString`, an `env.VAR_NAME` reference, or a Kubernetes Secret:

```yaml
storage:
  logsStore:
    objectStorage:
      enabled: true
      type: azure
      bucket: bifrost-logs
      existingSecret: bifrost-azure-storage
      connectionStringKey: connection-string
      format: parquet
      compression: snappy
```

The secret's `connection-string` key is injected as `BIFROST_OBJECT_STORAGE_CONNECTION_STRING` in both Deployment and StatefulSet workloads. Azure `bucket`, `endpoint`, and `connectionString` also accept structured SecretVar objects, such as `{ref: env.AZURE_BLOB_ENDPOINT, type: env}`.

For enterprise audit configuration, `bifrost.auditLogs.objectStorage` uses the same `type`, `bucket`, `endpoint`, and `connectionString` mapping into `audit_logs.object_storage`. Supply audit secret environment variables through `bifrost.providerSecrets` (with `existingSecret`, `key`, and `envVar`) and reference them as `connectionString: env.AZURE_AUDIT_STORAGE_CONNECTION_STRING`. Audit archival retains its JSONL and legacy `compress` configuration; log payload `format` and `compression` do not apply there.

**Credential storage:** Literal `connectionString` values, including structured objects containing a plaintext `value`, are copied into the generated ConfigMap for both logs and audit storage. Anyone able to read that ConfigMap can read the credential. Prefer Azure identity, `existingSecret` for logs, or environment/vault references; use `bifrost.providerSecrets` for audit environment references as shown above.


#### Mixed Backend Example

You can use different backends for config and logs stores:

```yaml
storage:
  mode: sqlite # Default fallback
  configStore:
    enabled: true
    type: sqlite # Config in SQLite (fast, local)
  logsStore:
    enabled: true
    type: postgres # Logs in PostgreSQL (scalable, queryable)

postgresql:
  enabled: true
  auth:
    password: "<a strong password>"  # required: the chart ships no default
  # ... PostgreSQL configuration for logs store
```

#### Separate PostgreSQL for Logs

When both stores use PostgreSQL, they share the single top-level `postgresql`
connection by default. To send high-volume logs to a **different** external
PostgreSQL (a separate host and/or database) while the config store keeps using
the shared `postgresql` block, set `storage.logsStore.postgres`. Its fields mirror
`postgresql.external`; when `existingSecret` is set the password is injected as
`BIFROST_LOGS_POSTGRES_PASSWORD`.

```yaml
storage:
  mode: postgres
  configStore:
    enabled: true
    type: postgres # Config -> shared postgresql block below
  logsStore:
    enabled: true
    type: postgres # Logs -> separate postgres below
    postgres:
      enabled: true
      host: logs-db.example.com
      port: 5432
      user: bifrost
      database: bifrost_logs
      sslMode: require
      existingSecret: bifrost-logs-postgres # key: password
      # passwordKey: password

postgresql:
  external:
    enabled: true # Config store's database
    host: config-db.example.com
    port: 5432
    user: bifrost
    database: bifrost
    sslMode: require
    existingSecret: bifrost-config-postgres
```

See `values-examples/separate-logs-postgres.yaml` for a complete example.

### PostgreSQL Configuration

| Parameter                            | Description                                                                                                                                                                                                                                      | Default            |
| ------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ------------------ |
| `postgresql.enabled`                 | Deploy PostgreSQL as part of this chart                                                                                                                                                                                                          | `false`            |
| `postgresql.auth.username`           | Database username                                                                                                                                                                                                                                | `bifrost`          |
| `postgresql.auth.password`           | Database password, required with `postgresql.enabled` unless `existingSecret` is set (the render fails without one; ignored when `existingSecret` is set)                                                                                       | `""`               |
| `postgresql.auth.database`           | Database name                                                                                                                                                                                                                                    | `bifrost`          |
| `postgresql.auth.existingSecret`     | Name of an existing Kubernetes secret containing the password. When set, the chart does not create its own secret — both the postgres pod and the bifrost pod read from this secret. Useful with secret managers such as Vault Secrets Operator. | `""`               |
| `postgresql.auth.passwordKey`        | Key inside `existingSecret` that holds the password                                                                                                                                                                                              | `password`         |
| `postgresql.external.enabled`        | Use external PostgreSQL (e.g. RDS) instead of deploying a pod                                                                                                                                                                                    | `false`            |
| `postgresql.external.host`           | External PostgreSQL host                                                                                                                                                                                                                         | `""`               |
| `postgresql.external.password` | Password of the external PostgreSQL. An inline password is rendered into the gateway ConfigMap; `existingSecret` keeps it in a Secret. | `""` |
| `postgresql.external.existingSecret` | Name of an existing Kubernetes secret containing the password for the external instance                                                                                                                                                          | `""`               |
| `postgresql.external.passwordKey`    | Key inside the external `existingSecret` that holds the password                                                                                                                                                                                 | `password`         |

#### Tuning Bundled PostgreSQL

Pass PostgreSQL server settings through `postgresql.primary.extraArgs`. These
arguments go to the image entrypoint; with the default PostgreSQL image, `-c`
sets a server parameter. Choose limits for your database resources and the total
connection pools across all gateway replicas, including rolling-update surge.
Changing these arguments restarts the single bundled PostgreSQL pod, which uses
`Recreate` and temporarily interrupts database availability.

```yaml
storage:
  mode: postgres
postgresql:
  enabled: true
  auth:
    password: "<a strong password>"  # required: the chart ships no default
  primary:
    extraArgs:
      - "-c"
      - "max_connections=200"
      - "-c"
      - "shared_buffers=256MB"
```

Optional `postgresql.primary.persistence.annotations` (a map of string values)
and `postgresql.primary.persistence.volumeAttributesClassName` (a class name)
configure storage-controller integrations on the existing PVC. They do not
change its name or the workload's claim reference. The defaults `{}` and `""`
omit these fields. A VolumeAttributesClass must already exist, and both the
cluster and CSI driver must support volume modification. Consult your driver's
requirements before choosing a class or performance annotations; changing PVC
metadata alone does not guarantee a backend volume modification succeeded.
These options apply only to bundled PostgreSQL with persistence enabled.

#### Using an Existing Secret for Hosted PostgreSQL

If you manage secrets externally (e.g. with Vault Secrets Operator, External Secrets Operator, or Sealed Secrets), point `existingSecret` at the synced Kubernetes secret instead of providing a plaintext password:

```yaml
storage:
  mode: postgres

postgresql:
  enabled: true
  auth:
    username: bifrost
    database: bifrost
    existingSecret: vault-postgres-secret # VSO-synced secret name
    passwordKey: password # key inside the secret
```

The chart will skip creating its own secret. Both the postgres pod (`POSTGRES_PASSWORD`) and the bifrost pod (`BIFROST_POSTGRES_PASSWORD`) will mount the password directly from your secret.

For external PostgreSQL (e.g. RDS), use `postgresql.external.existingSecret` instead:

```yaml
postgresql:
  external:
    enabled: true
    host: my-db.us-east-1.rds.amazonaws.com
    user: bifrost
    database: bifrost
    existingSecret: vault-rds-secret
    passwordKey: password
    sslMode: require
```

### Vector Store Configuration (Semantic Caching)

Bifrost supports multiple vector stores for semantic caching:

| Parameter             | Description                                              | Default |
| --------------------- | -------------------------------------------------------- | ------- |
| `vectorStore.enabled` | Enable vector store                                      | `false` |
| `vectorStore.type`    | Vector store type: `none`, `weaviate`, `redis`, `qdrant`, `pinecone`, `chromem`, or `pgvector` | `none`  |

#### Weaviate

```yaml
vectorStore:
  enabled: true
  type: weaviate
  weaviate:
    enabled: true # Deploy Weaviate
    # Or use external:
    # external:
    #   enabled: true
    #   host: "weaviate.example.com"
```

#### Redis

```yaml
vectorStore:
  enabled: true
  type: redis
  redis:
    enabled: true # Deploy Redis
    # Or use external:
    # external:
    #   enabled: true
    #   host: "redis.example.com"
    # master:
    #   extraEnv: [] # Extra EnvVar entries for the Redis container, e.g. REDIS_ARGS
    #   envFrom: [] # secretRef / configMapRef sources for the Redis container
    metrics:
      enabled: false # redis_exporter sidecar + `metrics` Service port (9121) + prometheus.io annotations
      # serviceMonitor:
      #   enabled: false # Prometheus Operator ServiceMonitor
```

| Parameter | Description | Default |
| --------- | ----------- | ------- |
| `vectorStore.redis.auth.enabled` | Require a password on the bundled Redis | `true` |
| `vectorStore.redis.auth.password` | Password of the bundled Redis. No default: with auth enabled the render fails unless this or `vectorStore.redis.auth.existingSecret` is set. The old default `redis_password` and the example placeholders are refused on a new install; an upgrade of a release created with `redis_password` still accepts it. The gateway reads the password from the chart's Secret (`BIFROST_REDIS_PASSWORD`), never from its ConfigMap. | `""` |
| `vectorStore.redis.auth.existingSecret` | Existing Kubernetes Secret holding the bundled Redis password; the chart then creates no Secret of its own. Redis and Bifrost read it when their pods start, so after changing that Secret in place restart both (`kubectl rollout restart deployment/<release>-redis-master` and the Bifrost workload) | `""` |
| `vectorStore.redis.auth.passwordKey` | Key inside `existingSecret` that holds the password | `password` |
| `vectorStore.redis.external.password` | Password of an external Redis. An inline password is rendered into the gateway ConfigMap; `existingSecret` keeps it in a Secret. | `""` |

#### Qdrant

```yaml
vectorStore:
  enabled: true
  type: qdrant
  qdrant:
    enabled: true # Deploy Qdrant
    # Or use external:
    # external:
    #   enabled: true
    #   host: "qdrant.example.com"
```

#### pgvector

pgvector keeps vectors in a PostgreSQL database, so a deployment that already runs Postgres needs no other service. It opens a connection pool of its own, which adds `vectorStore.pgvector.maxOpenConns` (default 50) to each pod's connections. The database needs the [pgvector](https://github.com/pgvector/pgvector) extension, version 0.8.0 or later. Bifrost runs `CREATE EXTENSION vector` at startup when its database user is allowed to. Otherwise it refuses to start and prints the command an administrator has to run.

| Parameter | Description | Default |
| --------- | ----------- | ------- |
| `vectorStore.pgvector.external.password` | Password of an external pgvector database. An inline password is rendered into the gateway ConfigMap; `existingSecret` keeps it in a Secret. | `""` |

By default pgvector connects to the chart's PostgreSQL, the database the config store uses: `postgresql.external` when it is enabled, otherwise the bundled one when `storage.mode` is `postgres` and `postgresql.enabled` is true. The chart refuses to render pgvector with neither. On a fresh install with the bundled database, switch it to the pgvector image as well (see **Bundled PostgreSQL** below):

```yaml
storage:
  mode: postgres
postgresql:
  enabled: true
  auth:
    password: "<a strong password>"  # required: the chart ships no default
  image:
    repository: pgvector/pgvector
    tag: "0.8.0-pg16"
vectorStore:
  enabled: true
  type: pgvector
```

With your own PostgreSQL, set `postgresql.external` (`enabled: true`, `host`, `database`, `user` and a password) in place of the `postgresql` block above; the database needs the extension, as described under **External PostgreSQL** below.

To keep vectors in a separate database, enable `vectorStore.pgvector.external`. The password can come from `password`, `existingSecret` (with `passwordKey`), or `passwordCommand`:

```yaml
vectorStore:
  enabled: true
  type: pgvector
  pgvector:
    external:
      enabled: true
      host: "vectors.example.com"
      port: 5432
      user: "bifrost"
      database: "vectors"
      sslMode: require
      existingSecret: "bifrost-pgvector"
    maxOpenConns: 20
```

**External PostgreSQL** (RDS, Cloud SQL, Azure Database for PostgreSQL, Supabase, and others): these make the extension available, but it still has to be created in the database, and older engine minor versions only offer 0.7. Before enabling pgvector, check the version on offer:

```sql
SELECT default_version, installed_version FROM pg_available_extensions WHERE name = 'vector';
```

`default_version` must be 0.8.0 or later; if it is not, upgrade the engine's minor version. Then:

- If `installed_version` is empty and Bifrost's database user may not create extensions, have an administrator run `CREATE EXTENSION vector;` in that database before Bifrost starts.
- If `installed_version` is set but below 0.8.0, Bifrost does not upgrade it and refuses to start. Have an administrator run `ALTER EXTENSION vector UPDATE;` in that database once `default_version` is 0.8.0 or later.

**Bundled PostgreSQL** (`postgresql.enabled: true`): the default `postgres:16-alpine` image does **not** include pgvector, and the chart keeps it as the default so existing installs are untouched. On a **new** install, opt in by switching the image:

```yaml
postgresql:
  enabled: true
  auth:
    password: "<a strong password>"  # required: the chart ships no default
  image:
    repository: pgvector/pgvector
    tag: "0.8.0-pg16"
```

> **Warning: switching an existing bundled install.** `pgvector/pgvector` is Debian-based (glibc). `postgres:16-alpine` uses musl, and the two sort text differently. Indexes built under one can return wrong results or let duplicates past unique constraints under the other, often without any error, so every index has to be rebuilt before Bifrost uses the database again. If you would rather not do this by hand, leave the bundled database alone and use an external PostgreSQL that has pgvector.

#### Migration Guide for Existing Bundled PostgreSQL

Switch the image with `kubectl`, not `helm upgrade`: an upgrade restores `replicaCount` and would start Bifrost again before the reindex. Keep the same major version (`pg16`). If any step fails, stop there and leave Bifrost stopped until it is fixed.

1. If a GitOps controller (Argo CD, Flux) manages the release, suspend its sync until step 6 is done and its source values carry the new image.
2. Stop Bifrost, and any other client of the database, and wait until no Bifrost pod is left. Find the deployment names with `kubectl get deploy -n <namespace> -l app.kubernetes.io/instance=<release>`; the PostgreSQL one ends in `-postgresql`.
   - `kubectl scale deployment <bifrost-deployment> -n <namespace> --replicas=0`
   - `kubectl get pods -n <namespace> -l app.kubernetes.io/instance=<release>,app.kubernetes.io/component=server` (repeat until it lists no pods; an error is not an empty list)
3. Back up the database. Go on only if the file ends with `-- PostgreSQL database dump complete`:
   - `kubectl exec -n <namespace> deploy/<postgresql-deployment> -- pg_dump -U <username> -d <database> > bifrost-backup.sql`
4. Switch the image and wait for the rollout:
   - `kubectl set image deployment/<postgresql-deployment> -n <namespace> postgresql=pgvector/pgvector:0.8.0-pg16`
   - `kubectl rollout status deployment/<postgresql-deployment> -n <namespace>`
5. Rebuild every index. Without a name, `REINDEX DATABASE` (PostgreSQL 16+) rebuilds the database `-d` connects to. Go on only if it prints `REINDEX`:
   - `kubectl exec -n <namespace> deploy/<postgresql-deployment> -- psql -U <username> -d <database> -v ON_ERROR_STOP=1 -c 'REINDEX DATABASE;'`
6. Record the image in the release, pinned to the chart version it already runs (`<chart-version>` is the part after `bifrost-` in the `CHART` column of `helm list -n <namespace>`), so the upgrade changes nothing else. Check that `postgresql.image` in the release now shows `pgvector/pgvector` and `0.8.0-pg16`, then start Bifrost again:
   - `helm upgrade <release> bifrost/bifrost -n <namespace> --version <chart-version> --reuse-values --set postgresql.image.repository=pgvector/pgvector --set postgresql.image.tag=0.8.0-pg16`
   - `helm get values <release> -n <namespace> --all -o json | jq '.postgresql.image'`
   - `kubectl scale deployment <bifrost-deployment> -n <namespace> --replicas=<replicas>` (`replicaCount`, or `autoscaling.minReplicas` when autoscaling is on; an HPA does not scale up from zero)

`<username>` and `<database>` are `postgresql.auth.username` and `postgresql.auth.database` (both `bifrost` by default).

**Note:** The two images run PostgreSQL under different user IDs (70 on alpine, 999 on Debian). The image entrypoint takes ownership of the data directory when it starts as root, which is the chart default. If you set `postgresql.primary.containerSecurityContext.runAsUser`, fix ownership of the volume before switching.

### Bifrost Application Configuration

| Parameter               | Description                       | Default   |
| ----------------------- | --------------------------------- | --------- |
| `bifrost.port`          | Application port                  | `8080`    |
| `bifrost.host`          | Bind address                      | `0.0.0.0` |
| `bifrost.logLevel`      | Log level                         | `info`    |
| `bifrost.logStyle`      | Log format: `json` or `text`      | `json`    |
| `bifrost.encryptionKey` | Encryption key for sensitive data | `""`      |

### Provider Configuration

Configure AI provider API keys:

> **Note:** `keys[].weight` is optional in Helm values. If omitted, the chart renders it as `1`.
>
> **Note:** `keys[].enabled` is optional. New keys default to `true`, and omitting it on an existing key keeps its stored value (for example a UI toggle). Set it to `false` to keep a key configured but skip it during key selection (the **Enabled** toggle in the UI).

```yaml
bifrost:
  providers:
    openai:
      keys:
        - value: "sk-..."
          weight: 1
    anthropic:
      keys:
        - value: "sk-ant-..."
          weight: 1
```

### Plugins Configuration

| Plugin         | Parameter                               | Description                      |
| -------------- | --------------------------------------- | -------------------------------- |
| Telemetry      | `bifrost.plugins.telemetry.enabled`     | Enable metrics collection        |
| Logging        | `bifrost.plugins.logging.enabled`       | Enable request logging           |
| Governance     | `bifrost.plugins.governance.enabled`    | Enable budget management         |
| Semantic Cache | `bifrost.plugins.semanticCache.enabled` | Enable semantic caching          |
| OTEL           | `bifrost.plugins.otel.enabled`          | Enable OpenTelemetry integration |
| Maxim          | `bifrost.plugins.maxim.enabled`         | Enable Maxim observability       |
| Datadog        | `bifrost.plugins.datadog.enabled`       | Enable Datadog APM integration   |
| Custom         | `bifrost.plugins.custom`                | Array of custom/dynamic plugins  |

#### Custom Plugins

You can add custom/dynamic plugins using the `bifrost.plugins.custom` array:

```yaml
bifrost:
  plugins:
    custom:
      - name: "my-custom-plugin"
        enabled: true
        path: "/plugins/my-plugin.so"
        version: 1
        placement: "pre_builtin" # or "post_builtin" (default)
        order: 0 # execution order within placement group
        config:
          key: value
```

### Client Configuration

| Parameter                                     | Description                                 | Default |
| --------------------------------------------- | ------------------------------------------- | ------- |
| `bifrost.client.disableDbPingsInHealth`       | Disable DB pings in health check            | `false` |
| `bifrost.client.dumpErrorsInConsoleLogs`      | Dump full error details to server console   | `false` |
| `bifrost.client.disableBifrostUserAgent`      | Stop sending the Bifrost User-Agent         | `false` |
| `bifrost.client.headerFilterConfig.allowlist` | Headers allowed to forward to LLM providers | `[]`    |
| `bifrost.client.headerFilterConfig.denylist`  | Headers blocked from forwarding             | `[]`    |

### MCP Configuration

| Parameter                                                  | Description                                                                                                                                                                                                    | Default  |
| ---------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------- |
| `bifrost.mcp.enabled`                                      | Enable MCP (Model Context Protocol)                                                                                                                                                                            | `false`  |
| `bifrost.mcp.clientConfigs`                                | Array of MCP client configurations                                                                                                                                                                             | `[]`     |
| `bifrost.mcp.toolManagerConfig.toolExecutionTimeout`       | Tool execution timeout. Integer = seconds, string = Go duration (e.g. `"30s"`, `"2m"`). Prefer the string form.                                                                                                | `"30s"`  |
| `bifrost.mcp.toolManagerConfig.maxAgentDepth`              | Maximum agent depth                                                                                                                                                                                            | `10`     |
| `bifrost.mcp.toolManagerConfig.codeModeBindingLevel`       | Code mode binding level (`server` or `tool`)                                                                                                                                                                   | `server` |
| `bifrost.mcp.toolManagerConfig.disableAutoToolInject`      | Disable automatic MCP tool injection                                                                                                                                                                           | `false`  |
| `bifrost.mcp.toolManagerConfig.oauthPrivateAllowlist`      | **[Upcoming]** Hosts, IPs, or CIDRs the MCP OAuth chain may reach on loopback or private addresses, for MCP servers added by an authenticated admin or declared in config. Link-local and metadata are always refused. | `[]`     |
| `bifrost.mcp.toolSyncInterval`                             | Global MCP tool sync interval. Prefer a Go duration string (for example, `10m`); legacy numeric nanoseconds are still supported for backward compatibility, but string format is recommended.                  | `10m`    |
| `bifrost.mcp.maxProtocolVersion`                           | **[Upcoming]** Newest MCP protocol version Bifrost offers MCP servers: `auto` (newest supported), `2026-07-28`, `2025-11-25`, or `2025-06-18`. Unset keeps the stored value. Renders into `mcp.max_protocol_version`. | unset    |
| `bifrost.mcp.clientConfigs[].maxProtocolVersion`           | **[Upcoming]** Per-server override of `bifrost.mcp.maxProtocolVersion` (same values). Omit to use the global setting. Renders into `max_protocol_version`.                                                       | unset    |
| `bifrost.mcp.clientConfigs[].tlsConfig.insecureSkipVerify` | **[Upcoming]** Disable TLS certificate verification for HTTP/SSE MCP connections. Takes priority over `caCertPem`. For development/testing only — not recommended for production.                              | `false`  |
| `bifrost.mcp.clientConfigs[].tlsConfig.caCertPem`          | **[Upcoming]** PEM-encoded CA certificate to trust for HTTP/SSE MCP server connections. Accepts a literal PEM string or an `env.VAR_NAME` reference. Use when the MCP server uses a self-signed or private CA. | `""`     |

#### MCP Migration Guide (`client.mcp*` -> `mcp.*`)

Prefer MCP settings under `bifrost.mcp` going forward. Older `bifrost.client.mcp*`
keys are retained for backward compatibility, but new configs should migrate to the
`mcp.toolManagerConfig` and `mcp.toolSyncInterval` fields.

| Old key                                   | New key                                               |
| ----------------------------------------- | ----------------------------------------------------- |
| `bifrost.client.mcpAgentDepth`            | `bifrost.mcp.toolManagerConfig.maxAgentDepth`         |
| `bifrost.client.mcpToolExecutionTimeout`  | `bifrost.mcp.toolManagerConfig.toolExecutionTimeout`  |
| `bifrost.client.mcpCodeModeBindingLevel`  | `bifrost.mcp.toolManagerConfig.codeModeBindingLevel`  |
| `bifrost.client.mcpDisableAutoToolInject` | `bifrost.mcp.toolManagerConfig.disableAutoToolInject` |
| `bifrost.client.mcpToolSyncInterval`      | `bifrost.mcp.toolSyncInterval`                        |

### Ingress Configuration

```yaml
ingress:
  enabled: true
  className: "nginx"
  annotations:
    cert-manager.io/cluster-issuer: "letsencrypt-prod"
  hosts:
    - host: bifrost.example.com
      paths:
        - path: /
          pathType: Prefix
  tls:
    - secretName: bifrost-tls
      hosts:
        - bifrost.example.com
```

### Auto-scaling Configuration

```yaml
autoscaling:
  enabled: true
  minReplicas: 2
  maxReplicas: 10
  targetCPUUtilizationPercentage: 80
  targetMemoryUtilizationPercentage: 80
```

### Referencing Secrets in MCP Headers

`bifrost.mcp.clientConfigs[].headers` is a free-form `map<string, string>`
whose values can contain auth tokens. The chart does not wrap this map with
a bespoke `secretRef` — a per-header dict would explode the values surface.
Instead, use the standard pattern:

1. Write `env.MY_HEADER_VAR` as the header value in `values.yaml`:
   ```yaml
   bifrost:
     mcp:
       clientConfigs:
         - name: "my-mcp"
           connectionType: "http"
           headers:
             Authorization: "env.MY_MCP_AUTH"
   ```
2. Inject the env var into the pod via the chart's top-level `envFrom:` or
   `env:` pass-through — e.g., in `values.yaml`:
   ```yaml
   envFrom:
     - secretRef:
         name: my-mcp-auth-secret
   # OR:
   env:
     - name: MY_MCP_AUTH
       valueFrom:
         secretKeyRef:
           name: my-mcp-auth-secret
           key: authorization
   ```

For `bifrost.mcp.clientConfigs[].connectionString` itself, prefer the
chart-native `secretRef` (`name` + `connectionStringKey`) instead — the
chart will inject `BIFROST_MCP_<NAME>_CONNECTION_STRING` and rewrite the
config automatically.

## Example Configurations

The chart includes pre-configured examples in `values-examples/`:

| Configuration            | Description                                             |
| ------------------------ | ------------------------------------------------------- |
| `sqlite-only.yaml`       | Simple setup with SQLite (local development)            |
| `postgres-only.yaml`     | PostgreSQL for config and logs                          |
| `mixed-backend.yaml`     | SQLite for config + an external PostgreSQL for logs (password from a Secret) |
| `separate-logs-postgres.yaml` | Config and logs on separate PostgreSQL databases   |
| `postgres-weaviate.yaml` | PostgreSQL + Weaviate for semantic caching              |
| `postgres-redis.yaml`    | PostgreSQL + Redis for semantic caching                 |
| `postgres-qdrant.yaml`   | PostgreSQL + Qdrant for semantic caching                |
| `sqlite-weaviate.yaml`   | SQLite + Weaviate                                       |
| `sqlite-redis.yaml`      | SQLite + Redis                                          |
| `sqlite-qdrant.yaml`     | SQLite + Qdrant                                         |
| `external-postgres.yaml` | Using external PostgreSQL                               |
| `production-ha.yaml`     | Production high-availability setup                      |

### Using Example Configurations

The examples that deploy the bundled PostgreSQL carry a password placeholder that the chart refuses, so give the password from a private file (it stays off the command line). Each block writes a generated password to a new file from `mktemp` (readable only by you) and removes it when the block ends; the chart keeps the password in its Secret (`bifrost-postgresql`).

```bash
# From Helm repository
(
  set -eu
  pwfile="$(mktemp)"
  trap 'rm -f "$pwfile"' EXIT
  openssl rand -base64 32 | tr -d '\n' > "$pwfile"
  helm install bifrost bifrost/bifrost \
    -f https://raw.githubusercontent.com/maximhq/bifrost/main/helm-charts/bifrost/values-examples/postgres-only.yaml \
    --set-file postgresql.auth.password="$pwfile" \
    --set image.tag=v1.5.2
)

# From local source
(
  set -eu
  pwfile="$(mktemp)"
  trap 'rm -f "$pwfile"' EXIT
  openssl rand -base64 32 | tr -d '\n' > "$pwfile"
  helm install bifrost ./bifrost -f ./bifrost/values-examples/postgres-only.yaml \
    --set-file postgresql.auth.password="$pwfile" \
    --set image.tag=v1.5.2
)
```

## Production Deployment

For production deployments, we recommend:

1. **Use PostgreSQL** for reliable data persistence
2. **Enable semantic caching** with Weaviate, Redis, or Qdrant
3. **Configure auto-scaling** for handling variable load
4. **Set up Ingress** with TLS termination
5. **Use external secrets** for sensitive data

### Example Production Setup

```yaml
# production-values.yaml
replicaCount: 3

autoscaling:
  enabled: true
  minReplicas: 3
  maxReplicas: 10

storage:
  mode: postgres

postgresql:
  enabled: true
  auth:
    password: "SECURE_PASSWORD_HERE"
  primary:
    persistence:
      size: 50Gi

vectorStore:
  enabled: true
  type: weaviate
  weaviate:
    enabled: true
    persistence:
      size: 50Gi

ingress:
  enabled: true
  className: "nginx"
  annotations:
    cert-manager.io/cluster-issuer: "letsencrypt-prod"
  hosts:
    - host: bifrost.yourdomain.com
      paths:
        - path: /
          pathType: Prefix
  tls:
    - secretName: bifrost-tls
      hosts:
        - bifrost.yourdomain.com

bifrost:
  client:
    initialPoolSize: 1000
    allowedOrigins:
      - "https://yourdomain.com"
  plugins:
    semanticCache:
      enabled: true
    telemetry:
      enabled: true
    logging:
      enabled: true
```

## Upgrading

```bash
# Update repository
helm repo update

# Upgrade release
helm upgrade bifrost bifrost/bifrost --set image.tag=v1.5.2

# Or with custom values
helm upgrade bifrost bifrost/bifrost -f my-values.yaml
```

### Bundled PostgreSQL password

From chart 2.1.55 the bundled PostgreSQL (`postgresql.enabled: true`) has no default password, and the render fails until `postgresql.auth.password` or `postgresql.auth.existingSecret` is set; the example placeholders are refused too. A release installed with the old default `bifrost_password` keeps that password in its database volume, so pass it on the upgrade:

```bash
helm upgrade bifrost bifrost/bifrost --reuse-values --set postgresql.auth.password=bifrost_password
```

That password is published in this chart, so rotate it. The new password stays off every command line: psql asks for it, and Helm reads it from a file only you can read.

```bash
# 1. Change it in the database. In psql, type \password bifrost and enter the
#    new password twice at the prompts; then \q.
kubectl exec -it deploy/bifrost-postgresql -- psql -U bifrost -d bifrost

# 2. Give the chart the same value from a new private file (mktemp creates it
#    readable only by you), removed when the block ends. The prompt works in
#    bash and zsh and keeps leading and trailing spaces.
(
  set -eu
  pwfile="$(mktemp)"
  trap 'rm -f "$pwfile"' EXIT
  printf 'New PostgreSQL password: '; IFS= read -rs pw; echo
  printf '%s' "$pw" > "$pwfile"
  helm upgrade bifrost bifrost/bifrost --reuse-values --set-file postgresql.auth.password="$pwfile"
)
```

Between step 1 and step 2 the chart's Secret still holds the old password, so Bifrost cannot open new database connections (connections already open keep working); run step 2 right after step 1. To keep the password out of Helm values entirely, create a Kubernetes Secret from the file instead, inside the same kind of block (`kubectl create secret generic bifrost-pg --from-file=password="$pwfile"` in place of the `helm upgrade` line), then upgrade with `--set postgresql.auth.existingSecret=bifrost-pg`.

## Uninstalling

```bash
# Uninstall release
helm uninstall bifrost

# If you want to delete persistent volumes
kubectl delete pvc -l app.kubernetes.io/name=bifrost
```

## Accessing Bifrost

After installation, access Bifrost using one of these methods:

### Port Forwarding (Development)

```bash
kubectl port-forward svc/bifrost 8080:8080
# Then visit http://localhost:8080
```

### LoadBalancer

```yaml
service:
  type: LoadBalancer
```

### Ingress

Configure the `ingress` section as shown above.

## Monitoring

Bifrost exposes Prometheus metrics at `/metrics`:

```bash
# Get metrics
curl http://localhost:8080/metrics
```

### Prometheus Operator (ServiceMonitor)

If you run the Prometheus Operator (e.g. via [kube-prometheus-stack](https://github.com/prometheus-community/helm-charts/tree/main/charts/kube-prometheus-stack)), enable the bundled `ServiceMonitor` so Prometheus scrapes the `/metrics` endpoint automatically:

```yaml
serviceMonitor:
  enabled: true
  # Must match your Prometheus instance's serviceMonitorSelector.
  additionalLabels:
    release: kube-prometheus-stack
  interval: 30s
  scrapeTimeout: 10s
  path: /metrics
  # Optionally drop high-cardinality series:
  # metricRelabelings:
  #   - sourceLabels: [__name__]
  #     regex: "go_gc_.*"
  #     action: drop
```

The `ServiceMonitor` targets the service's `http` port. The `monitoring.coreos.com/v1` CRDs must be installed in the cluster for the rendered manifest to apply — rendering does not require them, so `helm template` and offline GitOps tooling (Argo CD, Flux) work without cluster access. Leave `serviceMonitor.enabled: false` (the default) if you use OpenTelemetry push-based metrics or a Prometheus scrape-annotation setup instead.

#### Scraping with authentication enabled

Bifrost's auth middleware is global. When auth is on (`bifrost.authConfig.isEnabled` or `bifrost.governance.authConfig.isEnabled`), `/metrics` requires credentials too, as it is not one of the routes that stay open without auth (such as `/health`). **An unauthenticated scrape gets a `401` and the target silently sits at `up=0`**: the Prometheus UI shows a target, no error is logged by the chart, and no Bifrost metrics are ever stored.

Enable `serviceMonitor.basicAuth` so the scrape authenticates with the admin credentials:

```yaml
bifrost:
  authConfig:
    isEnabled: true
    # Prometheus reads scrape credentials from a Secret, so the admin credentials
    # must live in one — inline adminUsername/adminPassword cannot be used for scraping.
    existingSecret: bifrost-secrets
    usernameKey: admin-username
    passwordKey: admin-password

serviceMonitor:
  enabled: true
  basicAuth:
    enabled: true
    # In the release namespace these fields default to the active authConfig above,
    # so rotating the admin password rotates the scrape credentials with it.
```

The Secret must exist in the `ServiceMonitor`'s namespace. Auth-config Secret inheritance is available only when the `ServiceMonitor` uses the Helm release namespace; if you set `serviceMonitor.namespace` to another namespace, set `serviceMonitor.basicAuth.existingSecret` explicitly to a Secret there. If `basicAuth.enabled` is true and no Secret can be resolved, the render fails rather than producing a `ServiceMonitor` that would quietly scrape 401s.

Prometheus picks up a changed Secret on its next scrape, but Bifrost reads the admin credentials as environment variables when the pod starts. After rotating the Secret, restart the pods (`kubectl rollout restart`); until they restart, scrapes send the new password and get `401`.

The render also fails if `bifrost.plugins.telemetry.config.metrics_enabled` is `false`: `/metrics` then returns `404`, so the target would sit at `up=0` all the same.

To authenticate with a bearer token instead, use `serviceMonitor.authorization` (mutually exclusive with `basicAuth`), with `credentials` pointing at the Secret that holds the token; the render fails without them. Bifrost accepts a session token or a base64-encoded `username:password` as the bearer token. Session tokens expire, so a static Secret holding one needs rotating, or scrapes start returning `401`; `basicAuth` has no such expiry.

**What the scrape credentials can do.** Bifrost has no metrics-only credential: the basic-auth admin credentials, a base64 `username:password` bearer token and a session token all pass the same auth check as the dashboard and the management API. Whoever holds the scrape credentials therefore has admin access to Bifrost, not just to `/metrics`. Treat them that way:

- The Prometheus Operator copies the referenced credentials into the configuration it generates for Prometheus, so they also live in the Prometheus namespace. Restrict who can read Secrets there and in the `ServiceMonitor`'s namespace.
- With the default `http` scheme the credentials cross the pod network in plain text on every scrape. Use `scheme: https` with `tlsConfig` when Bifrost serves TLS, or a service mesh that encrypts pod-to-pod traffic.

**Leaving `/metrics` unauthenticated instead.** Adding `/metrics` to `bifrost.client.whitelistedRoutes` skips scrape auth, but it opens the endpoint to every client that can reach Bifrost, not only Prometheus. The chart's default ingress routes every path (`path: /`, `pathType: Prefix`), so `/metrics` (and `/<prefix>/metrics` with `bifrost.server.basePath`) becomes reachable from outside the cluster. The metrics carry customer, team, user and virtual key names and IDs as labels, so this discloses tenant and key information. Only whitelist `/metrics` if the ingress does not expose it (a path rule or controller deny for `/metrics`) and a NetworkPolicy limits in-cluster access to Prometheus.

For OpenTelemetry integration:

```yaml
bifrost:
  plugins:
    otel:
      enabled: true
      config:
        service_name: "bifrost"
        collector_url: "http://otel-collector:4317"
        trace_type: "genai_extension"
        protocol: "grpc"
```

## Troubleshooting

### Check Pod Status

```bash
kubectl get pods -l app.kubernetes.io/name=bifrost
kubectl describe pod <pod-name>
```

### View Logs

```bash
kubectl logs -l app.kubernetes.io/name=bifrost -f
```

### Check Configuration

```bash
# View generated configmap
kubectl get configmap bifrost -o yaml

# View generated secrets
kubectl get secret bifrost -o yaml
```

### Common Issues

**Pod stuck in Pending state:**

- Check if PersistentVolume is available: `kubectl get pv`
- Check storage class: `kubectl get storageclass`

**Pod CrashLoopBackOff:**

- Check logs: `kubectl logs <pod-name>`
- Verify environment variables and secrets

**Cannot connect to PostgreSQL:**

- Ensure PostgreSQL pod is running
- Check connection string in configmap/secrets
- Verify network policies allow connectivity

## Resources

- [Bifrost Documentation](https://docs.getbifrost.ai)
- [GitHub Repository](https://github.com/maximhq/bifrost)
- [Docker Hub](https://hub.docker.com/r/maximhq/bifrost)
- [Discord Community](https://discord.gg/exN5KAydbU)

## License

This project is licensed under the Apache 2.0 License - see the [LICENSE](../LICENSE) file for details.

Built with ❤️ by [Maxim](https://github.com/maximhq)
