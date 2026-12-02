## ✨ Features

- **Responses API Models on Vertex** - OpenAI models served by Vertex's openai publisher (GPT-6 and later) now work on the Responses API: create, stream, retrieve, delete and compact. Hosted tools Vertex does not run are reported instead of silently dropped
- **Governance List Sorting** - Virtual key, team and customer lists sort by budget used, budget spent, budget limit, rate limit usage and token or request limits. Team and customer lists also sort by name and counts. The tables have matching sort headers and menus
- **Model Rankings by Model** - Model rankings and the model histogram can group by model across providers with `model_group_by=model`, with a toggle on the Model Rankings tab
- **Virtual Key Value Redaction** - New `redact_values` query param on virtual key list and get masks each key's value to its first and last 4 characters
- **Warp Virtual Key** - Warp can hold a virtual key of its own (`virtual_key_id`) for callers with no user identity, such as the local admin when inference auth is enforced. The key's providers, models, budgets and rate limits apply to those calls
- **MCP OAuth Client Identity** - The client name, client URL and logo URL Bifrost presents to upstream MCP authorization servers are now editable, in its Client ID Metadata Document and in dynamic client registration

## 🐞 Fixed

- **Preserved Thinking Binding Errors** - A thinking block refused as "bound to a different conversation" is now retried once with `thinking.block_binding: drop_block` on Anthropic and Bedrock, so the turn answers instead of failing on every request
- **Upstream Keep-Alive Reuse on SSE Streams** - Anthropic and OpenAI streaming connections return to the keep-alive pool after the stream ends instead of being closed (thanks [@gordon-to](https://github.com/gordon-to)!)
- **MCP Param Headers** - `x-mcp-header` params are mirrored into `Mcp-Param-*` headers on MCP 2026-07-28 tool calls, including ephemeral connections and discovery-cached tools (thanks [@aloneangel45](https://github.com/aloneangel45)!)
- **MCP Client Credentials Audience** - `client_credentials` token requests can send an `audience`, which Auth0 requires
- **Gemini Interrupted Responses** - Trailing unsigned or orphaned reasoning items are trimmed and pending function responses are flushed when resuming an interrupted Gemini or Vertex Gemini response
- **Gemini Streamed Tool Arguments** - Function call arguments on Gemini Responses streams go out in one delta, and item ids stay short
- **Gemini Deferred Tools** - Deferred tools are withheld on Gemini generateContent until a client tool search loads them
- **Vertex Gemini Recursive Tool Schemas** - Recursive tool schemas are bounded before they reach Vertex Gemini
- **Anthropic Responses Item IDs** - Item ids are bounded to 64 characters so Anthropic history replays on OpenAI
- **Saved Agent Cards** - Refetching a saved agent's card uses its stored credentials instead of the masked placeholders
- **Custom User Agent Mappings** - Mappings reload on every node after a change, and their logos show for dashboard viewers who cannot read the mappings
- **Root Span Error Type on SDK Routes** - Requests refused on SDK routes now record the error type on the root span
- **Governance Refusal Error Type** - The credential-required refusal declares `policy_access_denied` instead of reading as a provider key rejection
- **Complexity Routing Side Requests** - Claude Code side requests (titles, compaction, suggestions) are classified without changing the agent's complexity tier state
- **Table Cell Tooltips** - Tooltips on governance table cells let clicks through to the row

## 🗄️ Database Migrations

- **add_warp_virtual_key_id_column** - Adds a nullable `virtual_key_id` column to the Warp config table. Reversible: rolls back cleanly by dropping the added column.
- **add_client_config_mcp_oauth_client_identity_columns** - Adds `mcp_oauth_client_name`, `mcp_oauth_client_uri` and `mcp_oauth_logo_uri` to `config_client`. Reversible: rolls back cleanly by dropping the three added columns.
