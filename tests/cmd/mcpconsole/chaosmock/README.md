# chaosmock

A fleet of controllable MCP servers for finding out how an MCP client handles a
server that changes underneath it.

Each virtual server speaks the protocol for real, so an ordinary client connects
without knowing it is a mock. Each also exposes an HTTP control API that mutates
its tools, credentials and failure behaviour while that client stays connected.
The counters every server keeps are the point: they record what was actually
asked of it, which is the ground truth to compare against whatever the client
reports about itself.

## Why the protocol is hand-rolled

The mock implements JSON-RPC and the MCP methods itself rather than wrapping an
MCP server library. That is deliberate. Its job is to violate the protocol on
demand: malformed bodies, bare HTTP statuses where a JSON-RPC error belongs,
truncated responses, invalidated sessions, a version the client never asked for.
A library that guarantees well-formed output cannot produce any of those.

The cost of that freedom is that compatibility has to be proven rather than
assumed, which is what `compat_test.go` does: it points a real `mcp-go` client,
the same library and version the system under test uses, at the mock and checks
that a healthy server is accepted normally.

## Running it

```sh
GOWORK=off go build -o ./tmp/mcpchaos ./cmd/mcpchaos
./tmp/mcpchaos -servers alpha,beta -tools echo_tool,add_tool
```

```
mcpchaos listening on http://127.0.0.1:8400
  fleet control  http://127.0.0.1:8400/control
  alpha        mcp http://127.0.0.1:8400/s/alpha/mcp   control .../control/alpha
```

Paths are derivable from a server's name, so a driver can compute a URL without
asking the fleet: `/s/<name>/mcp` for streamable HTTP, `/s/<name>/sse` for the
legacy transport, `/control/<name>/...` to mutate.

`-seed <file.json>` builds a fleet in one step, for scenarios that need more
than names:

```json
{"servers": {"alpha": {"tools": [{"name": "echo_tool"}], "routes": [{"path": "/catalog.json", "json": {"servers": []}}]}}}
```

Every seed field takes what the matching control verb takes, and a seed that
verb would refuse fails at startup:

| Seed field | Same as |
|---|---|
| `tools`, `views` | `tools/set`; `views` maps an identity to its `tools/overlay` list |
| `prompts`, `prompt_views` | `prompts/set`; `prompt_views` maps an identity to its `prompts/overlay` list |
| `resources`, `resource_views` | `resources/set`; `resource_views` maps an identity to its `resources/overlay` list |
| `resource_templates`, `template_views` | `templates/set` (or `resources/set`); `template_views` maps an identity to its `templates/overlay` list |
| `auth` | `auth` |
| `faults`, `identity_faults` | `faults`; `identity_faults` maps an identity to its `faults/identity` set |
| `instructions`, `identity_instructions` | `instructions`; `identity_instructions` maps an identity to its own text |
| `routes` | `routes/set` |
| `llm_models` | `llm/models` |

Each server's seed is kept, so `POST /control {"reset":"<name>"}` puts it back
exactly as booted (servers from `-servers` are seeded with the `-tools` list).

## Transports

All three speak the protocol for real, and they are not interchangeable. The
differences below are the point: a client that handles one correctly can still
mishandle another.

| Transport | Endpoint | What is distinct about it |
|---|---|---|
| Streamable HTTP | `/s/<name>/mcp` | Response returns in the reply to the POST. A `GET` on the same path opens the standalone listening stream, which only a client that opted in ever does. |
| Legacy HTTP+SSE | `/s/<name>/sse` | Response arrives **out-of-band** on a stream opened separately; the POST is only acknowledged with 202. The stream is also the session, so it exists before `initialize` rather than being created by it. |
| STDIO | subprocess | Spawned by the system under test, so it runs in its own process. Served by a thin bridge (see below). |

The SSE split is what makes a dropped connection mean something different
there. Under streamable HTTP a drop fails the request in flight; under SSE it
**strands** it, because the POST already succeeded and the answer has nowhere
to land. `sse_test.go` pins that a client gives up on its own deadline rather
than being told.

### Protocol versions

Each server speaks a list of MCP protocol versions, set with the `versions` verb. A fresh server
speaks 2025-06-18, 2025-03-26 and 2024-11-05, the session-era revisions it always has, so a
scenario that never sets versions keeps the handshakes and session counts it had.

| The list includes | The server |
|---|---|
| only session-era revisions | answers `server/discover` with method-not-found, so a current client falls back to `initialize`, and negotiates there: the requested version when listed, else the newest listed |
| 2025-11-25 | also negotiates the last `initialize` revision |
| 2026-07-28 | answers `server/discover` with the list, and serves sessionless requests: no `Mcp-Session-Id`, the version required in both the `MCP-Protocol-Version` header and `_meta`, `Mcp-Method` and `Mcp-Name` checked against the body (`-32020` and 400 on a mismatch), an unlisted version refused with `-32022`, 400 and the supported list, and `subscriptions/listen` held open for `list_changed` |

`init_fail` and `bad_version` apply to `server/discover` as they do to `initialize`: the first
fails the handshake, the second advertises that one version instead of the list. Requests the
STDIO bridge forwards never take the sessionless path: stdio has no headers to check, and the
bridge answers one message at a time, so it cannot hold a `subscriptions/listen` stream open
(it relays the session's GET stream instead, see below).

### The STDIO bridge

A STDIO server cannot share memory with the fleet, since the process under
test spawns it. Rather than reimplement the state there, and end up with two
tool sets and two sets of counters to keep in step, the child is deliberately
thin: it reads newline-delimited JSON-RPC from stdin, forwards each message to
the fleet over HTTP, and writes the reply to stdout. Once the fleet issues a
session, the child also holds that session's GET stream open and writes what
the server pushes on it (`notify/tools-changed` among them) to stdout between
replies, as a real STDIO server would. Every control verb keeps
working unchanged, and what is actually under test on this transport
(subprocess lifecycle, pipe framing, respawn after death) is exercised for
real.

```sh
mcpchaos -stdio -fleet http://127.0.0.1:8400 -server alpha
```

The child registers its process id with the fleet at startup, before any
protocol traffic, so `POST /control/<s>/stdio/kill` can kill it. That is the
one fault this transport has that cannot be simulated, and the registration
clears on kill so a later respawn is distinguishable from one that never
happened.

It registers its environment too, but only the variables named `CHAOS_*`. The
child inherits the whole environment of the process that spawned it,
credentials included, and the control API has no authentication, so nothing
else leaves the process. A tool with `reply_env` answers with one of those
values, which is how a scenario checks what environment the system under test
spawned its subprocess with.

An injected HTTP status has no equivalent on a pipe, so the bridge reports it
as a JSON-RPC error: a client should see a failed call, not a dead server. A
fleet that becomes unreachable does end the process, which is the closest
analogue to an upstream dying.

## Control API

Every mutating verb answers with the server's state after the change, so a
scenario step is self-documenting in a transcript. Unknown verbs and unknown
JSON fields are rejected with 400: a typo that silently did nothing would look
exactly like the system under test behaving correctly.

The control API and the SDK client routes answer 403 to any request carrying
an `Origin` header. Browsers send one on every cross-origin request and every
POST, and nothing that drives the mock does, so a web page open during a run
cannot register a process for `stdio/kill` or reconfigure the fleet. Verbs that
change a server take POST only (405 otherwise), so a link or an image cannot
trigger one either.

| Verb | Body | Effect |
|---|---|---|
| `GET /control` | | every server's state, plus fleet connection stats, and the TLS listener's `tls_url` and `tls_cert_pem` when one is open |
| `POST /control` | `{"add":"name"}` / `{"remove":"name"}` | add (empty) or remove a server |
| `POST /control` | `{"reset":"name"}` | rebuild a seeded server from its seed; 404 for an unseeded one |
| `GET /control/<s>` | | that server's state |
| `POST /control/<s>/tools/add` | `{"tool":{...}}` | add or replace a tool |
| `POST /control/<s>/tools/remove` | `{"name":"..."}` | remove a tool |
| `POST /control/<s>/tools/set` | `{"tools":[...]}` | replace the whole set |
| `POST /control/<s>/tools/rename` | `{"from":"...","to":"..."}` | rename, preserving schema and description |
| `POST /control/<s>/tools/describe` | `{"name":"...","text":"..."}` | change only the description |
| `POST /control/<s>/tools/schema` | `{"name":"...","schema":{...}}` | change only the input schema |
| `POST /control/<s>/tools/overlay` | `{"identity":"...","tools":[...]}` / `{"identity":"...","clear":true}` | give one identity its own tool list, or return it to the base list |
| `POST /control/<s>/prompts/overlay` | `{"identity":"...","prompts":[...]}` / `{"identity":"...","clear":true}` | give one identity its own prompt list, or return it to the base list |
| `POST /control/<s>/resources/overlay` | `{"identity":"...","resources":[...]}` / `{"identity":"...","clear":true}` | give one identity its own resource list, or return it to the base list |
| `POST /control/<s>/templates/set` | `{"templates":[...]}` | replace the base resource template list |
| `POST /control/<s>/templates/overlay` | `{"identity":"...","templates":[...]}` / `{"identity":"...","clear":true}` | give one identity its own template list, or return it to the base list |
| `POST /control/<s>/instructions` | `{"text":"..."}` / `{"clear":true}` | set or remove the instructions served in the initialize result |
| `POST /control/<s>/prompts/set` | `{"prompts":[{"name":"greet","arguments":[{"name":"name","required":true}],"text":"Hello, {name}","completions":{"name":["Ada"]}}]}` | replace the prompts served by `prompts/list`, `prompts/get` and `completion/complete`; the server advertises prompts and completions only while it has some, and the state's `reads` lists each `prompts/get`, `resources/read` and `completion/complete` it answered |
| `POST /control/<s>/resources/set` | `{"resources":[{"uri":"file:///x","text":"..."}],"templates":[{"uriTemplate":"file:///docs/{name}","text":"doc {uri}"}]}` | replace the resources and templates served by `resources/list`, `resources/templates/list` and `resources/read`; the server advertises resources only while it has some |
| `POST /control/<s>/versions` | `{"versions":["2026-07-28","2025-11-25","2025-06-18"]}` | the protocol versions the server speaks (see Protocol versions); the state lists them newest first as `protocol_versions` |
| `POST /control/<s>/instructions` | `{"identity":"...","text":"..."}` / `{"identity":"...","clear":true}` | set or remove one identity's own instructions |
| `POST /control/<s>/faults` | `{"faults":{...}}` | set the fault state |
| `POST /control/<s>/faults/identity` | `{"identity":"...","faults":{...}}` / `{"identity":"...","clear":true}` | give one identity its own fault set, or return it to the server-wide one |
| `POST /control/<s>/faults/clear` | | return every caller to healthy, and drop queued OAuth failures |
| `POST /control/<s>/gates/set` | `{"gate":{"name","method","identity","endpoint","timeout"}}` | add a closed gate, replacing and releasing one with the same name |
| `POST /control/<s>/gates/open` | `{"name":"..."}` / `{}` | open one gate, or every closed gate |
| `POST /control/<s>/gates/clear` | `{"name":"..."}` / `{}` | remove one gate, or every gate, releasing what it holds |
| `POST /control/<s>/auth` | `{"auth":{...}}` | set auth requirements |
| `POST /control/<s>/auth/grant` | `{"token":"...","identity":"..."}` | add a bearer token |
| `POST /control/<s>/auth/revoke` | `{"token":"..."}` | revoke one token, leaving others working |
| `POST /control/<s>/sessions/kill` | | invalidate sessions without touching the transport |
| `POST /control/<s>/streams/drop` | | close listening streams without killing sessions |
| `POST /control/<s>/notify/tools-changed` | | push `notifications/tools/list_changed` |
| `POST /control/<s>/stdio/register` | `{"pid":N,"env":{...}}` | record the bridging child process and its shared environment (the child does this itself) |
| `POST /control/<s>/stdio/kill` | | kill the bridging child process |
| `POST /control/<s>/counters/reset` | | zero the tallies and clear the OAuth counters and the OAuth, reads, REST and LLM logs; configuration, OAuth clients and tokens, sessions and open streams stay |
| `POST /control/<s>/routes/set` | `{"routes":[...]}` | replace the REST routes |
| `POST /control/<s>/routes/add` | `{"route":{...}}` | add a route, or replace the one with the same method and path |
| `POST /control/<s>/routes/remove` | `{"path":"/x","method":"GET"}` | remove routes for a path (every method when none is given) |
| `POST /control/<s>/oauth/expire` | `{"identity":"..."}` / `{}` | that identity's live access tokens (everyone's when empty) now fail at the server |
| `POST /control/<s>/oauth/revoke` | `{"identity":"..."}` / `{"token":"..."}` / `{}` | end whole grants: access tokens fail, refresh tokens get `invalid_grant` |
| `POST /control/<s>/oauth/forget` | | drop every dynamically registered client and end its grants: authorize answers an unknown client, refresh gets `invalid_client`, access tokens fail; clients registered up front stay |
| `POST /control/<s>/oauth/fail` | `{"fail":{"endpoint","grant_type","status","error","count"}}` | the next `count` matching authorization server requests fail |
| `POST /control/<s>/llm/script` | `{"scenario":"k","turns":[...],"then":{...}}` | replace a scenario's turns and repeat turn, clearing its logged requests |
| `POST /control/<s>/llm/append` | `{"scenario":"k","turns":[...]}` | add turns, keeping the log |
| `POST /control/<s>/llm/clear` | `{"scenario":"k"}` / `{}` | drop one scenario with its log, or every scenario and the whole log |
| `POST /control/<s>/llm/models` | `{"models":["..."]}` | what the model listings answer |
| `GET /control/<s>/llm/requests` | `?scenario=k&since=N` | the logged LLM requests, oldest first |

Clients read instructions during the handshake, so changing them reaches only
clients that initialize afterwards. An identity with instructions of its own is
served those in place of the server-wide text; one without gets the
server-wide text, or none.

A verb that would do nothing is refused with 400 rather than accepted: clearing
an overlay, an identity's faults or its instructions when it has none, an
overlay with no identity, `<kind>/set` given an identity or `clear` (which
belong to `<kind>/overlay`), opening a gate that is unknown or already open.

`GET /control/<s>` shows, besides the base lists, the per-identity overlays
(`views`, `prompt_views`, `resource_views`, `template_views`, each keyed by
identity), `identity_instructions`, `identity_faults` and `gates`.

### Tools

A tool is `{"name","description","inputSchema"}` plus optional fields. `title`,
`icons`, `outputSchema` and `annotations` go on the wire with the first three;
the rest are instructions to the mock, shown in the state readback and never
sent to a client.

| Field | Effect |
|---|---|
| `title` | the tool's display name, sent in tools/list |
| `icons` | sent verbatim in tools/list, a list of `{"src","mimeType","sizes","theme"}` |
| `outputSchema` | sent verbatim in tools/list: the schema the tool's `structuredContent` follows |
| `annotations` | sent verbatim in tools/list, e.g. `{"readOnlyHint":true}` |
| `outputSchema` | sent verbatim in tools/list. Without `reply`, a call answers `structuredContent` `{"tool":"<name>","arguments":{...}}` (the arguments as sent, `{}` when none) and one text block holding the same JSON, as MCP asks of a server |
| `reply` | the CallToolResult tools/call returns, verbatim: several content blocks, `structuredContent`, `isError`. An empty result is `{"content":[]}`; clients reject a missing `content`. |
| `reply_error` | the JSON-RPC error tools/call answers with, `{"code","message","data"}` as given, e.g. `{"code":-32021,"message":"missing capability","data":{"capability":"elicitation"}}` |
| `reply_env` | answer with this variable from the stdio bridge's registered environment |
| `progress` | `[{"progress","total","message"}]`, sent in order as `notifications/progress` ahead of the result, under the call's `_meta.progressToken`, and only to a call that sent one. A streamable HTTP call is then answered as an SSE stream; the stdio bridge writes each message as its own line. `progress` must increase with every step |
| `fault` | a fault set that replaces the server-wide one for calls to this tool (see below) |

Without `reply`, `reply_error` or `reply_env`, a call echoes
`"<tool>:<arguments>"`. A definition that would misbehave quietly is rejected
with 400: annotations, an output schema or a reply that is not an object, icons
that are not a list, a `reply_error` without a non-zero code, more than one of
`reply`, `reply_error` and `reply_env`, or a tool fault field that cannot apply
to one tool.

### Prompts, resources and templates

Prompt text, completion values and what a resource or template reads as are
set with `prompts/set` and `resources/set` above. They are served the way tools
are: a base list every caller sees, and per-identity views (`<kind>/overlay`)
that replace one kind's list wholesale for one caller. A view with an empty or
omitted list shows that identity nothing of that kind; `clear` returns it to
the base list. `templates/set` replaces the templates alone, while
`resources/set` replaces resources and templates together.

`initialize` advertises `"prompts":{}` and `"completions":{}` when any prompt is
held, in the base list or any view, and `"resources":{}` when any resource or
template is. That is decided per server and never per caller: a caller whose
own view of an advertised kind is empty gets an empty list.

`prompts/list`, `resources/list` and `resources/templates/list` answer the
calling identity's view, and `prompts/get`, `resources/read` and
`completion/complete` look the name or uri up in it, so one outside the
caller's view is not found. A view can give an entry its own `text`, which is
how a test proves from a response alone whose view answered. The list methods
honour `list_fail` and `malformed` like `tools/list`.

## REST

Every server also answers plain HTTP under `/s/<s>/rest/...`, for clients that
reach an upstream over REST rather than MCP: an OpenAPI-backed tool (point its
`base_url` at `/s/<s>/rest`), or a catalog download. The mock never interprets
what it serves; an OpenAPI document or a catalog is just a route's body.

| Route field | Effect |
|---|---|
| `method` | matched case-insensitively; empty matches any |
| `path` | relative to `/rest`; a `{x}` segment matches any one segment; the query is not matched |
| `status` | default 200 |
| `json` / `body` / `body_base64` | at most one: JSON byte for byte, text verbatim (so it can be malformed), or binary |
| `content_type`, `headers` | override the default content type, add response headers |

Routes are tried in order and the first match answers. Anything unrouted gets
`{"body","method","path","query"}` back, which is deterministic. Every request
is logged in the state's `rest.calls` with method, path, raw query, headers
(credentials included, under canonical names), body, the status answered (0
when refused) and the route that answered. The log keeps the last 1000 calls
and `counters/reset` clears it. Unscoped server faults apply here too
(`refuse`, `status` with its companions, `hang`, `latency`, `jitter`); a fault
scoped with `methods` does not, since REST carries no JSON-RPC method.

## LLM

Every server also answers as a model provider under `/s/<s>/llm`, for a client
that sends model requests next to its MCP traffic: what it adds to a model
request (tools, instructions) is only provable on the wire, and what it does
with a reply (call a tool, loop, stop) is only testable when the reply is
scripted. Four wire formats are served, streaming and not, at their public API
paths below a per-format prefix, plus each format's model listing:

| Format | Path below `/llm` | Point a client's base URL at | Stream when |
|---|---|---|---|
| `openai.chat` | `POST /openai/v1/chat/completions` | `/s/<s>/llm/openai` | `"stream":true` |
| `openai.responses` | `POST /openai/v1/responses` | `/s/<s>/llm/openai` | `"stream":true` |
| `anthropic.messages` | `POST /anthropic/v1/messages` | `/s/<s>/llm/anthropic` | `"stream":true` |
| `genai` | `POST /genai/v1beta/models/<m>:generateContent`, `:streamGenerateContent` | `/s/<s>/llm/genai/v1beta` | the path |

A request finds its script by a `[scenario:<key>]` marker anywhere in its body,
usually the first user message, which a client copies into every later turn of
the same conversation. The first marker wins. Each scenario has a queue of
turns and an optional `then` turn served once the queue is empty, again and
again. A request with no marker, or whose scenario has no turn left, gets a 400
of type `chaosmock_unscripted` in the format's error shape, so an
under-scripted test fails at once.

| Turn field | Effect |
|---|---|
| `text` | the assistant's text |
| `tool_calls` | `[{"id","name","arguments"}]`; arguments as an object, or a JSON string sent verbatim (formats other than OpenAI's need it to be an object); an omitted id is numbered |
| `finish` | `stop`, `tool_calls` or `length`; default `tool_calls` with calls, else `stop` |
| `usage` | `{"input","output"}`, default 10 and 5 |
| `error` | `{"status","message","type","code","retry_after"}`: an HTTP error in the format's shape instead of a reply |
| `delay`, `chunk_delay` | hold the answer back, space a stream's events; both end when the client hangs up |
| `raw` | `{"status","content_type","body"}` sent verbatim, for a reply no renderer would produce |

Streams split the text and each arguments string into two deltas, so a client
that does not join them shows it. OpenAI chat streams end with a usage frame
when `stream_options.include_usage` is set, then `[DONE]`; Responses events
carry an increasing `sequence_number`; Anthropic events all carry their
`event:` line and end with `message_stop`; a Gemini stream puts the finish
reason and usage on its last chunk.

Every request is logged with its scenario, format, stream mode, method, path,
raw query, headers, raw body, the body parsed (`json`), the model, the declared
tool names in order (`tools`; a tool with no name, such as a provider's native
one, appears as `type:<type>`), the turn served (`-1` for `then`) and the status
answered (0 when refused or abandoned). `llm/requests` reads it; the state
carries only a summary (models, each scenario's pending and served counts,
unmarked requests). `llm/script` clears that scenario's entries, `counters/reset`
clears the whole log and keeps the scripts. The model listings answer
`mock-model` until `llm/models` or a seed's `llm_models` says otherwise.
Unscoped server faults apply here as on REST.

### The TLS listener

`-tls-addr <addr>` also serves the fleet over HTTPS, including `/s/<name>/mcp`.
It creates a self-signed loopback certificate at startup. `GET /control` reports
`tls_url` and `tls_cert_pem`; tests can trust that certificate as a custom CA.

```sh
./tmp/mcpchaos -servers alpha -tls-addr 127.0.0.1:8401
```

## OAuth

`POST /control/<s>/auth {"auth":{"oauth":{...}}}` makes a server an OAuth 2.1
protected resource with its own authorization server, so a client's whole
upstream OAuth path runs for real: discovery (RFC 9728, RFC 8414), dynamic
registration (RFC 7591) or Client ID Metadata Documents, authorization with
PKCE S256 (RFC 7636), code exchange and refresh (RFC 6749, with RFC 8707
resource indicators).

| Path | Serves |
|---|---|
| `/.well-known/oauth-protected-resource/s/<s>/mcp` (or `/sse`) | protected resource metadata |
| `/.well-known/oauth-authorization-server/s/<s>/as` | authorization server metadata |
| `/s/<s>/as/register`, `/authorize`, `/token` | the authorization server |

Only the path-inserted forms exist: one fleet hosts many servers, so the root
documents are 404. Every published URL uses the host the request arrived on.

Consent is approved automatically. A test follows the authorization URL
without following redirects, reads the code from the `Location` header, and
picks who approves by adding `login_hint=<identity>` (otherwise `approve_as`,
default `user`). That identity is what calls are attributed to, so
`calls_by_identity` shows per-user isolation.

| `oauth` field | Effect |
|---|---|
| `challenge_scope` | adds `scope="..."` to the 401 challenge |
| `challenge` | `"bare"` sends a challenge without `resource_metadata` |
| `resource` | the resource the metadata publishes (default: the endpoint's URL) |
| `registration` | `false` removes dynamic registration |
| `authorization_endpoint` | replaces the `authorization_endpoint` the metadata publishes, verbatim and unchecked (e.g. `javascript:alert(1)`); default: the server's own `/authorize` |
| `registration_endpoint` | replaces the `registration_endpoint` the metadata publishes while registration is on, verbatim and unchecked (e.g. an address on another host); default: the server's own `/register` |
| `clients` | pre-registered clients `{client_id, client_secret, redirect_uris}` |
| `approve_as` | the identity that approves without a `login_hint` |
| `deny` | every authorization ends in `access_denied` |
| `access_ttl` | access token lifetime (default `1h`) |
| `rotate_refresh` | a refresh issues a new refresh token and retires the old one |
| `revoke_on_reuse` | with `rotate_refresh`, presenting a retired refresh token revokes the whole grant (counted in `reuse_revocations`), as Notion's MCP server does |
| `metadata_documents` | `"advertised"` or `"accepted"`: an https `client_id` is a Client ID Metadata Document, fetched at its first authorization; `"advertised"` also sets `client_id_metadata_document_supported` in the metadata |
| `metadata_documents_via` | the base URL documents are fetched through, sending the document's own host and scheme as `Host` and `X-Forwarded-Proto` (default: the document URL itself) |

A document client is a public client: the document must name its own URL as
`client_id`, list `redirect_uris` and use `token_endpoint_auth_method` `none`.
It is fetched once, at the client's first authorization request, and known from
then on; a refused document is logged under `metadata_document` with the reason,
and the request is answered as for an unknown client.

With OAuth on, POST and GET on the MCP endpoint need an access token from this
server, or a static `bearer` token. A refusal is 401 with a plain-text body
(mcp-go reads a JSON error body as a JSON-RPC response) and
`WWW-Authenticate: Bearer resource_metadata="..."`. DELETE stays open: ending a
session needs only its id, and mcp-go sends it without credentials.

`GET /control/<s>` gains `oauth`: clients, grants with their current tokens,
counters (`prm`, `metadata`, `register`, `authorize`, `token_code`,
`token_refresh`, `token_errors`, `rejected`, `reuse_revocations`, `metadata_document_fetches`),
queued failures, and a log of the
last 500 requests with the raw secrets, verifier result (`pkce`), resource and
tokens presented and issued. A grant's earlier access tokens stay valid until
they expire, as with a real server. Changing the configuration keeps clients
and grants, and `faults/clear` drops queued failures.

## AWS SigV4

`POST /control/<s>/auth` with `{"sigv4": {...}}` makes a server accept only
requests SigV4-signed by a credential of the fleet's fake AWS account; anything
else is a 403 naming why, with no challenge. Fields: `region`, `service`,
`allow` (the identities IAM lets in: `pod`, `assumed-role/<role>/<session>`),
`expired_keys` (access key IDs refused as expired, as AWS refuses a temporary
credential past its expiry), and `sse_endpoint_base` (the scheme, host and port
the SSE endpoint event names instead of the stream's own, for checking a client
refuses a message endpoint on another origin). `GET /control/<s>` gains `sigv4`:
verified and rejected counters and a log of what each request was signed with.

The fake account lives under `/aws/`: `GET /aws/credentials` is the EKS Pod
Identity endpoint (it needs the container token `chaos-pod-identity`),
`POST /aws/sts` answers AssumeRole, `GET /aws/state` returns
`credential_fetches`, the AssumeRole log and `pod_access_key_id` (the key the
next fetch issues), `POST /aws/rotate` issues the pod a new access key from the
next fetch on (`AKIDCHAOSPOD1`, `AKIDCHAOSPOD2`, ...), `POST /aws/fail-credentials`
with `{"count": n}` answers the next n credential fetches 500 (counted in
`credential_failures`), `POST /aws/credential-life` with `{"seconds": n}` issues pod
credentials that expire after n seconds (so a client fetches again on each request), and
`POST /aws/reset` zeroes the counters, drops pending failures, restores the hour-long credential life,
forgets the rotated pod keys and goes back to `AKIDCHAOSPOD`.

## SDK clients

The fleet can also drive a real `mcp-go` OAuth client against an outside MCP
server, so a test sees that server the way an SDK client meets it: discovery
from the protected resource metadata, dynamic registration, authorization with
PKCE, the code exchange and every refresh after it. Consent is the test's to
give, through whatever the server offers, so the flow is split where a browser
would take over.

| Request | Does |
|---|---|
| `POST /client/<c>/connect {"url", "redirect_uri", "client_name"}` | starts client `<c>` against `url`; it discovers and registers, then answers `authorize_url` and `client_id` |
| `POST /client/<c>/authorized {"code", "state"}` | exchanges the code, completes the handshake and answers `protocol_version` and the `tools` it lists |
| `POST /client/<c>/call {"tool", "arguments"}` | one `tools/call`, refreshing an expired token first; answers `is_error` and the `text` |
| `GET /client/<c>` | every HTTP request the client made: `method`, `path`, `status`, and `grant_type` for a token request |
| `DELETE /client/<c>` | closes the client |

A step the client cannot complete answers 502 with the SDK's error. Without a
token the client sends no MCP request at all: it goes straight to discovery.

A plain client, with static headers and no OAuth, meets a server the way an SDK
caller holding a key does. `call`, `GET` and `DELETE` above work on it too.

| Request | Does |
|---|---|
| `POST /client/<c>/open {"url", "headers", "protocol_version", "listen"}` | starts client `<c>` with `headers` on every request and completes the handshake, pinned to `protocol_version` when set; with `listen` it then opens the notification stream (the GET stream before 2026-07-28, `subscriptions/listen` from it). Answers `protocol_version`, `server_name`, `server_version`, `tools_list_changed`, `session_id` and `instructions`; a refused handshake answers 502 with the error and the `requests` the client made |
| `GET /client/<c>/tools` | one `tools/list`: each tool's `name` and `input_schema_type` |
| `GET /client/<c>/notifications` | the method of every notification the client received |

No SDK exposes a raw stream, so one is probed directly:

| Request | Does |
|---|---|
| `POST /client/<c>/stream {"url", "headers", "hold"}` | a GET asking for `text/event-stream`, held for `hold`; answers its `status`, the `headers` a stream is judged by, the `body` received and whether it was still `open` when `hold` ended |

## Who the caller is

Per-identity tool, prompt, resource and template views, faults, instructions,
gates and `methods_by_identity` all key on one identity, resolved for each
request before anything answers it. A request on a known session is the
session's identity, fixed when the session began (at initialize under
streamable HTTP, when the stream opened under SSE); initialize, and a request
with no session, is whoever its credential names: a `bearer` token's mapping,
the `identity_header`, or the `login_hint` that approved an OAuth access token.
An unknown or rejected credential resolves to no one, and a request from no one
sees the base lists and the server-wide faults and instructions.

## Faults

Grouped by the layer they break at, because that grouping is what a client
should attribute a failure to, and attribution is one of the things worth
testing. All are independently settable, so a server can be slow and
intermittently rate-limited and refusing ping at once, which is what a degrading
upstream actually looks like.

| Layer | Fields |
|---|---|
| Transport | `refuse`, `reset`, `drop_sse` |
| HTTP | `status`, `status_once`, `retry_after`, `www_auth`, `redirect_to`, `redirect_status` |
| Protocol | `init_fail`, `bad_version`, `no_ping`, `ping_fail`, `list_fail` (every list method), `kill_session` |
| Timing | `hang`, `latency`, `jitter` (duration strings, e.g. `"1500ms"`) |
| Call | `err_rate`, `err_kind`, `malformed` (tools/call and every list method) |
| Scope | `methods`, `message` |

`methods` limits the whole set to the listed JSON-RPC methods. Every other
request, and every stream opened with GET, sees a healthy server, so
`{"status":503,"methods":["tools/call"]}` fails calls without also failing the
handshake in front of them. A one-shot status is spent only by a request in
scope. `message` is the text an injected failure carries: the body of `status`
and `err_kind` http (sent as plain text, since a client may read a JSON object
as a JSON-RPC response), the JSON-RPC error of `err_kind` protocol,
`init_fail`, `ping_fail` and `list_fail`, and the text of an `err_kind` tool
result. `err_kind` needs `err_rate` above 0 to fire.

An unscoped `hang` also holds a legacy SSE stream before its response headers,
so the client has a connection and no answer, until the hang or the client ends.

`redirect_to` answers every request in scope with a redirect to that URL
(`Location`), using `redirect_status` (a 3xx, 307 when unset, so a POST keeps
its method and body). It is checked before `status`. Point it at another fleet
server for a same-origin redirect, or at the TLS listener or `localhost` for a
cross-origin one; `headers_seen` on the target shows what a following client
sent there. A `redirect_status` outside 3xx, or without `redirect_to`, is
refused with 400.

`err_kind` distinguishes failures that are not interchangeable: `tool` is a
successful exchange reporting a failed tool, `protocol` is a failed exchange,
and `http` is a bare 500 with no JSON-RPC body. A client that conflates them
looks correct under one and wrong under another.

The list methods are `tools/list`, `prompts/list`, `resources/list` and
`resources/templates/list`. `list_fail` answers each with a JSON-RPC error
naming the method, and `malformed` with a body that is not JSON-RPC, so a
discovery that lists all four fails the same way on each.

`faults/identity` gives one identity a set that replaces the server-wide set
entirely for that identity's MCP requests, scope included: an identity whose
set does not cover a method sees a healthy server for it, not the server-wide
faults. Its one-shot status is its own. It reaches every MCP request from that
identity (POST, the listening GET, DELETE and the SSE stream); the REST and LLM
surfaces carry no identity and always see the server-wide set. Every field is
accepted, and `faults/clear` clears identity sets too.

A tool's `fault` replaces the server-wide set entirely for calls to that tool,
so one broken tool on an otherwise healthy server is expressible. It applies
once the call is known to reach the tool, after credentials and session
checks, and honours the transport, HTTP, timing and call fields. Its one-shot
status is spent without changing the tool-set revision. It also replaces the
caller's own identity set, so a tool's fault is the most specific of the three.
Fields that act on
something other than one call (`methods`, `init_fail`, `bad_version`,
`no_ping`, `ping_fail`, `list_fail`, `kill_session`, `drop_sse`) are rejected.

## Counters, and what they can honestly prove

| Counter | Proves |
|---|---|
| `calls` | keyed by the tool the server **resolved** the request to, not the name the caller sent. A call stopped in front of the tool, by an injected status, a 401 or a 404, is not counted here but is in `methods`. A client that maps a caller-facing name to the wrong upstream tool returns a correct-looking response and a wrong counter, and nothing else catches it. |
| `calls_by_identity` | that revoking one caller's credential did not affect another's |
| `progress_calls` | by tool, the calls that carried a `progressToken` and were sent progress, so a test can prove a client asked an upstream for progress only when its own caller did |
| `sessions` | the reconnect signal for HTTP (see below) |
| `open_streams` / `max_streams` | stream-level leak detection |
| `methods` | every JSON-RPC request received, counted as it arrives, before any fault, credential or session check can answer it. A call answered with an injected status, a 401 or a 404 still counts, so retries are countable. Unimplemented methods count too, so a surprise surfaces. |
| `methods_by_identity` | the same count split by the identity that sent each request, identity first (`{"alice":{"tools/list":1}}`), so a test can prove which credential a discovery used. A request from no identity is only in `methods`. |
| `headers_seen` | every distinct value of every request header an MCP request carried, by canonical name, sorted (`{"X-Api-Key":["k"]}`), so a test can prove which credentials reached this server and that one never did. Cleared by `counters/reset`. |
| `faulted` | how many responses were injected failures rather than real ones |
| `handshakes` | every `initialize` and `server/discover` the server answered, in order, with the version the client `requested` and the one it was answered with (`negotiated`), which is how a client's version cap is checked |

**Connection counts are not the HTTP reconnect signal.** Every mcp-go streamable
HTTP transport is built with a bare `&http.Client{}`, whose nil Transport
resolves to the process-wide `http.DefaultTransport` pool, so separate clients to
one host share keep-alive connections. Session count is the reliable measure,
since every initialize mints a new session id regardless of which socket carried
it. Fleet-level connection stats are still tracked, for genuine fleet-wide leaks
and for scenarios that deliberately disable pooling. `connections_test.go` pins
both behaviours so a change to how clients are built surfaces there rather than
silently invalidating an assertion that rests on it.

## Gates

A gate is a barrier for races: it holds every request it matches until a
scenario opens it, which is how a test puts two requests in a known order, such
as one caller's discovery landing while another's token refresh is still in
flight, instead of hoping the scheduler does.

| `gate` field | Effect |
|---|---|
| `name` | required; `gates/open` and `gates/clear` take it |
| `method` | an MCP method, e.g. `tools/list`, held over every transport |
| `identity` | narrows a method gate to that caller (see "Who the caller is") |
| `endpoint` | `token`: the OAuth token endpoint, every grant type |
| `timeout` | safety timeout, default `20s` |

Exactly one of `method` and `endpoint` is set; `identity` goes with `method`
only. A held request has already arrived: it is counted (in `methods`, or the
OAuth `token_code`/`token_refresh`) before the gate and answered after it,
against the server as it is when it is let go, so a credential revoked or a
fault set while it is held decides how it ends. A legacy SSE message is the
exception for credentials: it carries none of its own and rides the session its
stream authenticated, so revoking the credential while it is held does not
reject it, though a fault set meanwhile still applies. Opening a gate releases what it
holds and lets every later match straight through. A request still held when
its gate's timeout runs out is let through anyway, and a request whose client
hangs up while held is dropped unanswered. A request matching several gates
passes them in name order. Setting a gate again under its name starts a new,
closed gate and releases what the old one held, and the fleet releases every
gate of a server it stops, resets or removes.

Each gate in the state reads `{"name",...,"open","waiting","passed",
"timed_out","abandoned"}`: `waiting` is held now, `passed` let through because
the gate was or became open, `timed_out` let through by the timeout, and
`abandoned` dropped because the client gave up. A test waits for `waiting` to
reach the count it expects before it does the thing the gate makes room for.

## Push notifications

Streamable HTTP has two server-to-client channels: the stream returned in
response to a POST, and a standalone long-lived GET stream. Only the second can
carry an unsolicited notification, and a client only has one if it opted in with
`WithContinuousListening()`. `listening_test.go` pins both sides: a listening
client receives `notifications/tools/list_changed`, and a non-listening one
opens no stream at all, so the notification reaches nobody and the change is
only discoverable by asking again. A client on 2026-07-28 has no GET stream: it opts in with
`subscriptions/listen`, whose stream carries the same notifications after an acknowledgement.

## Testing

```sh
GOWORK=off go test ./chaosmock/ -race
```
