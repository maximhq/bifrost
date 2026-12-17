## ✨ Features

- **Code Mode Server Catalogue** - With code mode on, the model is told which code mode servers it can reach and how to call them. listToolFiles lists each server with its description, or its tool count and first tool names. Calling a code mode server as a direct tool returns guidance instead of ending the request. MCP clients get a new optional one-line `description` (up to 200 characters) in the UI, API and config.json.
- **Relays Follow the Global Header Filter** - The relay gateway now applies `client.header_filter_config` to caller headers. Allowlists and denylists work as on inference routes. Request-describing headers (content-type, accept, user-agent, range and similar) always pass, and credentials and `x-bf-*` headers are always dropped. With no filter set, relays forward headers as before.
- **Canonical Model Names on Histograms** - `/api/logs/histogram/models` and `/api/logs/histogram/cost` return `canonical_model_names`, a map from each model key to the `model_name` set on the alias it resolved through. Clients can label provider-specific IDs, such as Bedrock model IDs, without their own mapping.

## 🐞 Fixed

- **Vertex Passthrough Usage** - Passthrough calls to Vertex meta and openai publisher Responses paths (Muse, GPT-6) logged zero tokens and zero cost. They now record tokens, cache reads and writes, reasoning tokens and cost.
- **Thinking Block Binding** - `reasoning.block_binding` is now honored on `/v1/responses`, `/v1/chat/completions`, the Go SDK and Bedrock Converse. Bifrost no longer retries with drop_block when the thinking type takes no binding.
- **Anthropic Raw Stream Capture** - Raw response capture kept dropping the `message_delta` frame on non-Anthropic routes.
- **/bedrock Safeguards and Guardrails** - InvokeModel routes now forward Claude Code auto-mode safeguards and return `stop_details` and `safeguard_results` in unary and streamed responses. Guardrail blocks report `end_turn` as AWS does, instead of `refusal`.
- **Bedrock Private Endpoint Warning** - A Bedrock endpoint that resolves to a private IP, such as a VPC interface endpoint with private DNS, is blocked unless `network_config.allow_private_network` is on. Bifrost now logs a clear warning instead of only returning 502s. (thanks [@Zeming-Yuan](https://github.com/Zeming-Yuan)!)
- **Converse Stream Latency Metric** - The `converse-stream` metadata event now carries the required `metrics.latencyMs`.
- **MCP Extra Headers Under a Global Allowlist** - Headers that an MCP client lists in `allowed_extra_headers` are now forwarded when a global header allowlist matches them. One client allowing `*` no longer hides other clients' named headers.
- **Required Headers Preserved on Config Save** - `PUT /api/config` without `required_headers` no longer clears the list and turns off the inference header check. An explicit `null` or `[]` still clears it.
- **Logging Write Queue Memory** - Large requests could exhaust memory with a Postgres logs store. Rows are now serialized when queued, the queue is capped by `max_batch_bytes`, and inserts are split by size.
- **Repeated Passthrough Request Headers** - Passthrough requests forward every value of a header the client repeats instead of only the first (thanks [@Zzzisey](https://github.com/Zzzisey)!)

## 🗄️ Database Migrations

- **add_mcp_client_description_column** - Adds a nullable `description` column to `config_mcp_clients`. Existing rows get an empty default (no description). Reversible: rollback drops the column. Safe for rolling deploys.

## 🐙 Closed GitHub Issues

- [#10649](https://github.com/maximhq/bifrost/issues/10649) - v2.6.0 blocks Bedrock through a VPC endpoint (private DNS) by default, and the release notes don't list it as a breaking change
