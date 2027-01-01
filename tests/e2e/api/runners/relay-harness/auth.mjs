// Relay harness cases: upstream auth and the caller overrides a relay wins over.
// build-relay-harness.mjs generates the collection from these; an item's name gets the " - relays-e2e" suffix.
import { folder, item, mint } from "../lib/relay-harness.mjs";

export const callerOverrides = folder("Caller overrides: the relay's extra headers, method and query credential win",
  "A run-scoped relay with a query credential (key), an extra header X-Api-Version: 2024-01 and a route that matches on that header. A caller cannot replace the extra header, directly or through x-bf-eh-*, and the route matcher reads the relay's value; method-override headers are dropped; a credential query parameter is removed in any letter case. The fixture's echo shows what the upstream received.", [
  item({
    name: "[EXPECT-201] setup: create a run-scoped relay with an extra header, a route matched on it and a query credential",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayCallerProofName}}",
      "description": "Created and deleted by the relays-e2e harness",
      "base_url": "http://127.0.0.1:8783",
      "auth": {
        "type": "query",
        "query_param": "key"
      },
      "credential": {
        "value": "sk-harness-relay-callerproof"
      },
      "extra_headers": {
        "X-Api-Version": "2024-01"
      },
      "usage": {
        "cost_per_request": 0.001
      },
      "routes": [
        {
          "method": "POST",
          "path": "/v1/echo",
          "headers": {
            "X-Api-Version": "2024-01"
          }
        }
      ]
    },
    pre: [
      "// A name per run, so a run stopped before cleanup cannot collide with the next one.",
      "pm.collectionVariables.set('relayCallerProofName', 'harness-relay-callerproof-' + Date.now());",
    ],
    test: [
      "pm.test('create: HTTP 201', function () { pm.expect(pm.response.code, 'expected 201, got: ' + pm.response.text()).to.eql(201); });",
    ],
  }),
  item({
    name: "a caller's own copy of a relay extra header is replaced by the relay's value, and the route matcher reads the relay's value",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayCallerProofName}}/v1/echo?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "X-Api-Version": "caller-forged", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("c1"),
    ],
    helpers: true,
    test: [
      "pm.test('caller header: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var h = (pm.response.json() || {}).headers || {};",
      "pm.test('caller header: the upstream got the relay value, not the caller\\'s', function () { pm.expect(h['x-api-version'], pm.response.text()).to.eql('2024-01'); });",
      "relayLog(function (row) {",
      "  pm.test('caller header: the header-matched route priced the call', function () { var dump = JSON.stringify(row); pm.expect(row.route_path, dump).to.eql('/v1/echo'); pm.expect(near(row.cost, 0.001), 'cost should be 0.001: ' + dump).to.be.true; });",
      "});",
    ],
  }),
  item({
    name: "a caller's x-bf-eh- copy of a relay extra header is replaced by the relay's value",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayCallerProofName}}/v1/echo?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-eh-x-api-version": "caller-forged", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("c2"),
    ],
    test: [
      "pm.test('x-bf-eh header: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var h = (pm.response.json() || {}).headers || {};",
      "pm.test('x-bf-eh header: the upstream got the relay value, not the caller\\'s', function () { pm.expect(h['x-api-version'], pm.response.text()).to.eql('2024-01'); });",
    ],
  }),
  item({
    name: "caller method-override headers are dropped and never reach the upstream",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayCallerProofName}}/v1/echo?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "X-HTTP-Method-Override": "GET", "X-HTTP-Method": "DELETE", "X-Method-Override": "PUT", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("c3"),
    ],
    test: [
      "pm.test('method override: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var j = pm.response.json() || {};",
      "var h = j.headers || {};",
      "pm.test('method override: the upstream got a plain POST with no override header', function () {",
      "  pm.expect(j.method, pm.response.text()).to.eql('POST');",
      "  pm.expect(h['x-http-method-override'], pm.response.text()).to.equal(undefined);",
      "  pm.expect(h['x-http-method'], pm.response.text()).to.equal(undefined);",
      "  pm.expect(h['x-method-override'], pm.response.text()).to.equal(undefined);",
      "});",
    ],
  }),
  item({
    name: "a caller's credential query parameter is removed in any letter case, so only the relay's key reaches the upstream",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayCallerProofName}}/v1/echo?KEY=caller-key&Key=caller-key-2&tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "X-Api-Version": "2024-01", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("c4"),
    ],
    test: [
      "pm.test('query credential: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var q = (pm.response.json() || {}).query || {};",
      "pm.test('query credential: only the relay key reached the upstream', function () {",
      "  pm.expect(q.key, pm.response.text()).to.eql('sk-harness-relay-callerproof');",
      "  pm.expect(q.KEY, pm.response.text()).to.equal(undefined);",
      "  pm.expect(q.Key, pm.response.text()).to.equal(undefined);",
      "  pm.expect(q.tag, pm.response.text()).to.eql(pm.variables.get('relayReqId'));",
      "});",
    ],
  }),
  item({
    name: "[EXPECT-204] cleanup: delete the run-scoped caller overrides relay",
    method: "DELETE",
    url: "{{baseUrl}}/api/relays/{{relayCallerProofName}}",
    headers: { "Content-Type": "application/json" },
    test: [
      "pm.test('cleanup: HTTP 204', function () { pm.expect(pm.response.code, 'expected 204, got: ' + pm.response.text()).to.eql(204); });",
    ],
  }),
]);

export const auth = folder("Auth: basic, none, value prefix, SigV4 and caller credential stripping",
  "Run-scoped relays against the fixture's echo, one per auth type the shared profile does not cover: basic (user:password), none, custom header with a value_prefix, and AWS SigV4 with static keys (the fixture does not verify the signature, so the signer's output is checked on the wire). The caller's credentials (Authorization, api keys, cookies, any credential-looking header) never reach the upstream; x-bf-eh-* headers are forwarded without the prefix, and a copy of the relay's credential header sent that way is replaced by the credential. Query auth strips the caller's copy of the parameter however it is encoded, refuses an ambiguous ; separator, forwards every other query segment byte for byte, and hides the credential in a redirect the upstream sends back.", [
  item({
    name: "[EXPECT-201] setup: create run-scoped basic, none, header prefix and SigV4 relays",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayGapAuthBasic}}",
      "description": "Created and deleted by the relays-e2e harness",
      "base_url": "http://127.0.0.1:8783",
      "auth": {
        "type": "basic"
      },
      "credential": {
        "value": "alice:s3cret"
      },
      "usage": {
        "cost_per_request": 0.001
      },
      "routes": [
        {
          "method": "POST",
          "path": "/v1/echo"
        }
      ]
    },
    pre: [
      "// Names per run, so a run stopped before cleanup cannot collide with the next one.",
      "var stamp = Date.now();",
      "pm.collectionVariables.set('relayGapAuthBasic', 'harness-relay-gap-basic-' + stamp);",
      "pm.collectionVariables.set('relayGapAuthNone', 'harness-relay-gap-none-' + stamp);",
      "pm.collectionVariables.set('relayGapAuthPrefix', 'harness-relay-gap-prefix-' + stamp);",
      "pm.collectionVariables.set('relayGapAuthSig', 'harness-relay-gap-sigv4-' + stamp);",
    ],
    helpers: true,
    test: [
      "expectStatus(201, 'create basic relay');",
      "// The other run-scoped relays of this folder, created alongside the first.",
      "var others = [{\"var\":\"relayGapAuthNone\",\"cfg\":{\"base_url\":\"http://127.0.0.1:8783\",\"auth\":{\"type\":\"none\"},\"usage\":{\"cost_per_request\":0.001},\"routes\":[{\"method\":\"POST\",\"path\":\"/v1/echo\"}]}},{\"var\":\"relayGapAuthPrefix\",\"cfg\":{\"base_url\":\"http://127.0.0.1:8783\",\"auth\":{\"type\":\"header\",\"header_name\":\"X-Upstream-Key\",\"value_prefix\":\"Token \"},\"credential\":{\"value\":\"sk-harness-relay-prefix\"},\"usage\":{\"cost_per_request\":0.001},\"routes\":[{\"method\":\"POST\",\"path\":\"/v1/echo\"}]}},{\"var\":\"relayGapAuthSig\",\"cfg\":{\"base_url\":\"http://127.0.0.1:8783\",\"auth\":{\"type\":\"aws_sigv4\",\"aws\":{\"service\":\"textract\"}},\"credential\":{\"aws\":{\"access_key\":\"AKIAHARNESSRELAY0000\",\"secret_key\":\"harness-relay-secret-key\",\"region\":\"us-east-1\"}},\"usage\":{\"cost_per_request\":0.001},\"routes\":[{\"method\":\"POST\",\"path\":\"/v1/echo\",\"headers\":{\"X-Amz-Target\":\"Textract.*\"}}]}}];",
      "others.forEach(function (o) {",
      "  o.cfg.name = pm.collectionVariables.get(o.var);",
      "  api('POST', '/api/relays', o.cfg, function (err, res) {",
      "    pm.test('create ' + o.cfg.name + ': HTTP 201', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(201); });",
      "  });",
      "});",
    ],
  }),
  item({
    name: "basic auth sends Authorization: Basic of user:password and drops every caller credential header",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapAuthBasic}}/v1/echo?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Authorization": "Bearer caller-token", "x-api-key": "caller-key", "api-key": "caller-key", "x-goog-api-key": "caller-key", "ocp-apim-subscription-key": "caller-key", "x-functions-key": "caller-key", "Cookie": "session=caller", "x-auth-token": "caller-token", "x-client-secret": "caller-secret", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("g1"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'basic');",
      "var h = upHeaders();",
      "pm.test('basic: the upstream got the relay credential, base64 of alice:s3cret', function () { pm.expect(h.authorization, pm.response.text()).to.eql('Basic YWxpY2U6czNjcmV0'); });",
      "pm.test('basic: no caller credential header reached the upstream', function () {",
      "  ['x-api-key', 'api-key', 'x-goog-api-key', 'ocp-apim-subscription-key', 'x-functions-key', 'cookie', 'x-auth-token', 'x-client-secret'].forEach(function (name) { pm.expect(h[name], name + ': ' + pm.response.text()).to.equal(undefined); });",
      "});",
    ],
  }),
  item({
    name: "x-bf-eh headers reach the upstream without the prefix, credential-looking names included, and an x-bf-eh copy of Authorization is replaced by the credential",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapAuthBasic}}/v1/echo?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-eh-x-trace-tag": "trace-abc", "x-bf-eh-x-custom-token": "tok-123", "x-bf-eh-authorization": "Bearer caller-eh", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("g2"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'x-bf-eh');",
      "var h = upHeaders();",
      "pm.test('x-bf-eh: the prefixed headers were forwarded under their own names', function () { pm.expect(h['x-trace-tag'], pm.response.text()).to.eql('trace-abc'); pm.expect(h['x-custom-token'], pm.response.text()).to.eql('tok-123'); });",
      "pm.test('x-bf-eh: the credential, applied last, replaced the caller\\'s Authorization copy', function () { pm.expect(h.authorization, pm.response.text()).to.eql('Basic YWxpY2U6czNjcmV0'); });",
      "pm.test('x-bf-eh: no x-bf-* header reached the upstream', function () { Object.keys(h).forEach(function (k) { pm.expect(k.indexOf('x-bf-'), k).to.not.eql(0); }); });",
    ],
  }),
  item({
    name: "no-auth relay adds no credential and still drops the caller's Authorization and api key",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapAuthNone}}/v1/echo?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Authorization": "Bearer caller-token", "x-api-key": "caller-key", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("g3"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'none');",
      "var h = upHeaders();",
      "pm.test('none: the upstream got neither a credential nor the caller\\'s', function () { pm.expect(h.authorization, pm.response.text()).to.equal(undefined); pm.expect(h['x-api-key'], pm.response.text()).to.equal(undefined); });",
      "relayLog(function (row) { pm.test('none: the call is priced by the relay fee', function () { pm.expect(near(row.cost, 0.001), JSON.stringify(row)).to.be.true; }); });",
    ],
  }),
  item({
    name: "header auth with a value prefix sends Token plus the key, replacing the caller's copy and its x-bf-eh copy",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapAuthPrefix}}/v1/echo?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "X-Upstream-Key": "caller-key", "x-bf-eh-x-upstream-key": "caller-eh-key", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("g4"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'value prefix');",
      "pm.test('value prefix: the upstream got Token sk-harness-relay-prefix only', function () { pm.expect(upHeaders()['x-upstream-key'], pm.response.text()).to.eql('Token sk-harness-relay-prefix'); });",
    ],
  }),
  item({
    name: "SigV4 signs with the configured key, region and service, and drops the caller's signature and other X-Amz headers but keeps X-Amz-Target",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapAuthSig}}/v1/echo?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "X-Amz-Target": "Textract.AnalyzeDocument", "X-Amz-Security-Token": "caller-session", "X-Amz-Acl": "public-read", "X-Amz-Copy-Source": "other-bucket/key", "X-Amz-Date": "20200101T000000Z", "Authorization": "AWS4-HMAC-SHA256 Credential=CALLER", "Content-Type": "application/x-amz-json-1.1" },
    body: {},
    pre: [
      ...mint("g5"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'sigv4');",
      "var h = upHeaders();",
      "pm.test('sigv4: Authorization is a SigV4 signature for the relay key, us-east-1 and textract', function () {",
      "  pm.expect(h.authorization || '', pm.response.text()).to.match(/^AWS4-HMAC-SHA256 Credential=AKIAHARNESSRELAY0000\\/\\d{8}\\/us-east-1\\/textract\\/aws4_request, SignedHeaders=[^,]*x-amz-target[^,]*, Signature=[0-9a-f]{64}$/);",
      "});",
      "pm.test('sigv4: the signer set its own date and payload hash', function () { pm.expect(h['x-amz-date'], pm.response.text()).to.match(/^\\d{8}T\\d{6}Z$/); pm.expect(h['x-amz-date']).to.not.eql('20200101T000000Z'); pm.expect(h['x-amz-content-sha256'], pm.response.text()).to.match(/^[0-9a-f]{64}$/); });",
      "pm.test('sigv4: X-Amz-Target is forwarded and the caller\\'s other X-Amz headers are not', function () {",
      "  pm.expect(h['x-amz-target'], pm.response.text()).to.eql('Textract.AnalyzeDocument');",
      "  ['x-amz-security-token', 'x-amz-acl', 'x-amz-copy-source'].forEach(function (name) { pm.expect(h[name], name + ': ' + pm.response.text()).to.equal(undefined); });",
      "});",
    ],
  }),
  item({
    name: "a virtual key sent as Authorization: Bearer authenticates the caller and never reaches the upstream",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-alpha/v1/echo?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Authorization": "Bearer sk-bf-harness-relay-alpha", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("g6"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'bearer key');",
      "var h = upHeaders();",
      "pm.test('bearer key: the upstream got the relay credential and no Authorization', function () { pm.expect(h.authorization, pm.response.text()).to.equal(undefined); pm.expect(h['x-upstream-key'], pm.response.text()).to.eql('sk-harness-relay-alpha'); });",
      "relayLog(function (row) { pm.test('bearer key: the row is attributed to the key the Bearer header named', function () { pm.expect(row.virtual_key_id, JSON.stringify(row)).to.eql('vk-harness-relay-alpha'); }); });",
    ],
  }),
  item({
    name: "query auth removes the caller's copy of the parameter however it is spelled or percent-encoded",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-beta/v1/program/q?api%5Fkey=caller-encoded&API_KEY=caller-upper&page=2&tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "sk-bf-harness-relay-all", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("g7"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'query strip');",
      "var url = json().url || '';",
      "pm.test('query strip: only the relay key reaches the upstream, once, after the caller\\'s other fields', function () {",
      "  pm.expect(url.indexOf('caller-'), url).to.eql(-1);",
      "  pm.expect(url.split('api_key=').length - 1, url).to.eql(1);",
      "  pm.expect(url, url).to.match(/\\?page=2&tag=[^&]+&api_key=sk-harness-relay-beta$/);",
      "});",
    ],
  }),
  item({
    name: "[EXPECT-400] query auth refuses a ; separator in a query that names the credential parameter, before the upstream",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-beta/v1/program/q?a=1;api_key=caller&tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "sk-bf-harness-relay-all", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("g8"),
    ],
    helpers: true,
    test: [
      "expectStatus(400, 'semicolon');",
      "pm.test('semicolon: the message names the ambiguous separator', function () { pm.expect(errMsg(), pm.response.text()).to.include('a ; separator is ambiguous under query auth'); });",
      "neverRelayed('semicolon');",
    ],
  }),
  item({
    name: "query auth forwards a query without the credential parameter byte for byte, order and encoding kept",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-beta/v1/program/q?b=2&a=1&c=%20x&flag&tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "sk-bf-harness-relay-all", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("g9"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'raw query');",
      "var url = json().url || '';",
      "var want = '/v1/program/q?b=2&a=1&c=%20x&flag&tag=' + ID + '&api_key=sk-harness-relay-beta';",
      "pm.test('raw query: the caller\\'s segments arrive as sent, with the key appended last', function () { pm.expect(url, 'want ' + want).to.eql(want); });",
    ],
  }),
  item({
    name: "[EXPECT-302] query auth hides the credential in a redirect the upstream echoes the query into",
    method: "GET",
    url: "{{baseUrl}}/relay/harness-relay-beta/v1/redirect?a=1&tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "sk-bf-harness-relay-all" },
    noRedirect: true,
    pre: [
      ...mint("g10"),
    ],
    helpers: true,
    test: [
      "expectStatus(302, 'redirect');",
      "var loc = pm.response.headers.get('Location') || '';",
      "pm.test('redirect: Location keeps the caller\\'s query and loses the relay key', function () { pm.expect(loc, loc).to.include('a=1'); pm.expect(loc, loc).to.include('/v1/elsewhere'); pm.expect(loc.indexOf('sk-harness-relay-beta'), loc).to.eql(-1); });",
      "// Without the key upstream there is nothing to hide, so check the relay really sent it.",
      "pm.sendRequest({ url: UPSTREAM + '/__relay/hits?tag=' + encodeURIComponent(ID), method: 'GET' }, function (err, res) { pm.test('redirect: the upstream request carried the relay key', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200); pm.expect(res.json().last_query || '', res.text()).to.include('sk-harness-relay-beta'); }); });",
    ],
  }),
  item({
    name: "[EXPECT-204] cleanup: delete the run-scoped auth relays",
    method: "DELETE",
    url: "{{baseUrl}}/api/relays/{{relayGapAuthBasic}}",
    headers: { "Content-Type": "application/json" },
    helpers: true,
    test: [
      "expectStatus(204, 'cleanup basic');",
      "['relayGapAuthNone', 'relayGapAuthPrefix', 'relayGapAuthSig'].forEach(function (v) {",
      "  api('DELETE', '/api/relays/' + pm.collectionVariables.get(v), undefined, function (err, res) { pm.test('cleanup ' + v + ': HTTP 204', function () { pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(204); }); });",
      "});",
    ],
  }),
]);

// ---- Per-user auth: each virtual key sends its own credential for the relay ----

// Helpers the per-user cases add to HELPERS. ES5 only (Postman sandbox).
const PER_USER_HELPERS = [
  "function fixturePost(path, body, cb) { pm.sendRequest({ url: UPSTREAM + path, method: 'POST', header: { 'Content-Type': 'application/json' }, body: { mode: 'raw', raw: JSON.stringify(body) } }, function (err, res) { cb(err || res.code !== 200 ? {} : res.json()); }); }",
  "function authRequired() { return (json().extra_fields || {}).relay_auth_required || null; }",
  "// Starts a flow's sign-in and consents at the fixture as who. The redirect chain reaches Bifrost's callback, which stores the token.",
  "function signIn(flow, who, cb) {",
  "  api('GET', '/api/relay-sessions/oauth-flows/' + encodeURIComponent(flow) + '/start', undefined, function (err, res, j) {",
  "    pm.test('sign-in for ' + who + ': the flow starts with an authorize URL', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200); pm.expect(j.authorize_url, res ? res.text() : '').to.be.a('string').and.not.empty; });",
  "    if (err || !j.authorize_url) { return cb && cb(); }",
  "    pm.sendRequest({ url: j.authorize_url + '&login_hint=' + who, method: 'GET' }, function (err2) {",
  "      pm.test('sign-in for ' + who + ': the consent and callback were reached', function () { pm.expect(err2 ? String(err2) : '').to.eql(''); });",
  "      if (cb) cb();",
  "    });",
  "  });",
  "}",
  "// The relay credentials list rows of relay r: of every kind, or of kind k.",
  "function relayRows(r, k, cb) { api('GET', '/api/relay-sessions?limit=500&relay_name=' + encodeURIComponent(r) + (k ? '&kind=' + k : ''), undefined, function (err, res, j) { cb(((j && j.sessions) || []).filter(function (s) { return s.relay && s.relay.name === r; }), err ? String(err) : res.text()); }); }",
  "// The MCP sessions list, which shows MCP client rows only: cb(rows, text).",
  "function mcpRows(cb) { api('GET', '/api/mcp/sessions?limit=500', undefined, function (err, res, j) { cb((j && j.sessions) || [], err ? String(err) : res.text()); }); }",
  "// Creates a key granted relay r and keeps its id and value in <v>Id and <v>Value.",
  "function makeKey(label, r, v, cb, extra) {",
  "  var body = { name: 'harness-relay-pu-' + label + '-' + Date.now(), is_active: true, relay_grants: [{ relay_name: r }] };",
  "  Object.keys(extra || {}).forEach(function (k) { body[k] = extra[k]; });",
  "  api('POST', '/api/governance/virtual-keys', body, function (err, res, j) {",
  "    var vk = (j && j.virtual_key) || {};",
  "    var value = (vk.value && typeof vk.value === 'object') ? vk.value.value : vk.value;",
  "    pm.test('key ' + label + ' created', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200); pm.expect(value, res ? res.text() : '').to.be.a('string').and.not.empty; });",
  "    pm.collectionVariables.set(v + 'Id', vk.id);",
  "    pm.collectionVariables.set(v + 'Value', value);",
  "    if (cb) cb();",
  "  });",
  "}",
];

// A request with the base and per-user helpers in its test script.
const pu = (spec) => {
  const out = item({ ...spec, helpers: true });
  const test = out.event.find((e) => e.listen === "test");
  test.script.exec = [...test.script.exec.slice(0, test.script.exec.length - spec.test.length), ...PER_USER_HELPERS, ...spec.test];
  return out;
};

// A call through relay variable r as the key in variable vk, with this case's request id.
const puCall = ({ name, r, vk, path = "/v1/protected/echo", headers = {}, body = {}, tag, pre = [], test }) => pu({
  name,
  method: "POST",
  url: `{{baseUrl}}/relay/{{${r}}}${path}?tag={{relayReqId}}`,
  headers: { "x-request-id": "{{relayReqId}}", ...(vk ? { "x-bf-vk": `{{${vk}}}` } : {}), "Content-Type": "application/json", ...headers },
  body,
  pre: [...mint(tag), ...pre],
  test,
});

// The relay_auth_required refusal: 401, its type, and extra_fields naming the relay and the flow.
const authRequiredLines = (label, r, kind) => [
  `expectStatus(401, '${label}');`,
  "var ar = authRequired() || {};",
  `pm.test('${label}: the refusal is relay_auth_required naming the relay and a ${kind} flow', function () {`,
  "  var j = json();",
  "  pm.expect(j.type || (j.error || {}).type, pm.response.text()).to.eql('relay_auth_required');",
  `  pm.expect(ar.kind, pm.response.text()).to.eql('${kind}');`,
  `  pm.expect(ar.relay_name, pm.response.text()).to.eql(pm.collectionVariables.get('${r}'));`,
  "  pm.expect(ar.session_id, pm.response.text()).to.be.a('string').and.not.empty;",
  "});",
  `pm.test('${label}: the message carries the URL for clients that read only the message', function () { var url = ar.authorize_url || ar.submit_url || ''; pm.expect(url, pm.response.text()).to.not.eql(''); pm.expect(errMsg(), pm.response.text()).to.include(url); });`,
  `neverRelayed('${label}');`,
];

const PUO_JOB = { id_path: "id", poll: { method: "GET", path: "/v1/protected/jobs2/check/{{job.id}}" }, status_path: "status", succeeded: ["done"], failed: ["failed"], interval_seconds: 2, usage: { units_path: "pages", cost_per_unit: 0.05 } };

export const perUserOAuth = folder("Per-user OAuth: each virtual key signs in to the relay with its own account",
  "A run-scoped per_user_oauth relay on the fixture's protected API, whose OAuth client is registered by discovery and dynamic registration against the fixture's authorization server (the shared profile's oauth_private_allowlist lets OAuth requests reach 127.0.0.1). Two keys granted the relay sign in as alice and bob through the flow a 401 relay_auth_required names; each then sends its own token and never the client's own Authorization. An upstream 401 is answered by one forced refresh and one retry, an expired token is refreshed before the call, and a refresh the authorization server rejects sends the key to sign in again. A key without the grant is refused before any flow starts, and a request with only an MCP session id has no identity the relay accepts. Async jobs are polled with their owner's token and not at all while the owner must reconnect. Replacing the relay's OAuth client and deleting the relay act on its credentials. Case ids RPU-01..RPU-19.", [
  pu({
    name: "[EXPECT-201] RPU-01 setup: create a per_user_oauth relay whose OAuth client is registered by discovery, and two keys granted it",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      name: "{{puoRelay}}",
      description: "Created and deleted by the relays-e2e harness",
      base_url: "http://127.0.0.1:8783",
      auth: { type: "per_user_oauth", oauth_config: {} },
      usage: { cost_per_request: 0.001 },
      routes: [
        { method: "POST", path: "/v1/protected/echo" },
        { method: "POST", path: "/v1/protected/jobs2/start", usage: { cost_per_request: 0.01 }, job: { ...PUO_JOB, timeout_seconds: 120 } },
        { method: "POST", path: "/v1/protected/jobs2/start", headers: { "x-kind": "short" }, usage: { cost_per_request: 0.01 }, job: { ...PUO_JOB, interval_seconds: 8, timeout_seconds: 12 } },
      ],
    },
    pre: ["pm.collectionVariables.set('puoRelay', 'harness-relay-puo-' + Date.now());"],
    test: [
      "expectStatus(201, 'create per_user_oauth relay');",
      "var auth = json().auth || {};",
      "pm.test('create: the relay names the OAuth client Bifrost registered and never returns the oauth_config block', function () { pm.expect(auth.type, pm.response.text()).to.eql('per_user_oauth'); pm.expect(auth.oauth_config_id, pm.response.text()).to.be.a('string').and.not.empty; pm.expect(auth.oauth_config, pm.response.text()).to.equal(undefined); });",
      "pm.collectionVariables.set('puoOauthConfigId', auth.oauth_config_id || '');",
      "var r = pm.collectionVariables.get('puoRelay');",
      "makeKey('puo-alice', r, 'puoAlice', function () { makeKey('puo-bob', r, 'puoBob'); });",
    ],
  }),
  puCall({
    name: "[EXPECT-401] RPU-02 a key with no credential for the relay gets relay_auth_required with a sign-in URL, and nothing reaches the upstream",
    r: "puoRelay", vk: "puoAliceValue", tag: "puo2",
    test: [
      ...authRequiredLines("no credential", "puoRelay", "oauth"),
      "pm.test('no credential: the URL to visit is the relay sign-in page for the flow', function () { var ar = authRequired() || {}; pm.expect(ar.authorize_url, pm.response.text()).to.include('/workspace/relay-sessions/auth?flow=' + ar.session_id); pm.expect(ar.authorize_url, pm.response.text()).to.not.include('mcp-sessions'); });",
      "pm.collectionVariables.set('puoAliceFlow', (authRequired() || {}).session_id || '');",
      "var flow = encodeURIComponent((authRequired() || {}).session_id || '');",
      "api('GET', '/api/relay-sessions/oauth-flows/' + flow, undefined, function (err, res, j) { pm.test('no credential: the relay sign-in route names the relay and no MCP client', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200); pm.expect((j.relay || {}).name, res.text()).to.eql(pm.collectionVariables.get('puoRelay')); pm.expect(j.mcp_client, res.text()).to.equal(undefined); pm.expect(j.flow_mode, res.text()).to.eql('vk'); }); });",
      "api('GET', '/api/oauth/per-user/flows/' + flow, undefined, function (err, res) { pm.test('no credential: the MCP sign-in route does not know the relay flow', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(404); pm.expect(res.text()).to.include('OAuth flow not found'); }); });",
      "api('GET', '/api/oauth/per-user/flows/' + flow + '/start', undefined, function (err, res) { pm.test('no credential: the MCP start route does not know the relay flow', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(404); }); });",
    ],
  }),
  puCall({
    name: "[EXPECT-403] RPU-03 a key without the grant is refused relay_blocked before any credential is read or flow started",
    r: "puoRelay", tag: "puo3", headers: { "x-bf-vk": "sk-bf-harness-relay-none" },
    test: [
      "expectStatus(403, 'no grant');",
      "pm.test('no grant: refusal type relay_blocked, not relay_auth_required', function () { pm.expect(json().type, pm.response.text()).to.eql('relay_blocked'); pm.expect(authRequired(), pm.response.text()).to.equal(null); });",
      "neverRelayed('no grant');",
      "relayRows(pm.collectionVariables.get('puoRelay'), '', function (rows, text) { pm.test('no grant: no flow was started for the key', function () { pm.expect(rows.filter(function (s) { return (s.virtual_key || {}).id === 'vk-harness-relay-none'; }).length, text).to.eql(0); }); });",
    ],
  }),
  puCall({
    name: "[EXPECT-401] RPU-04 a request with only x-bf-mcp-session-id has no identity the relay accepts",
    r: "puoRelay", tag: "puo4", headers: { "x-bf-mcp-session-id": "rpu-04-session" },
    test: [
      "expectStatus(401, 'session only');",
      "pm.test('session only: told to sign in or send a virtual key, with no flow', function () { pm.expect(errMsg(), pm.response.text()).to.include('requires an identity: sign in, or send a Virtual Key (x-bf-vk)'); pm.expect(authRequired(), pm.response.text()).to.equal(null); });",
      "neverRelayed('session only');",
    ],
  }),
  puCall({
    name: "RPU-05 after alice signs in, her key sends her own token and never the client's own Authorization",
    r: "puoRelay", vk: "puoAliceValue", tag: "puo5", headers: { Authorization: "Bearer client-own-token" },
    pre: [
      "var BASE = pm.variables.get('baseUrl');",
      "pm.sendRequest({ url: BASE + '/api/relay-sessions/oauth-flows/' + pm.collectionVariables.get('puoAliceFlow') + '/start', method: 'GET' }, function (err, res) {",
      "  var url = (!err && res.code === 200) ? res.json().authorize_url : '';",
      "  if (url) { pm.sendRequest({ url: url + '&login_hint=alice', method: 'GET' }, function () {}); }",
      "});",
    ],
    test: [
      "expectStatus(200, 'alice');",
      "var h = upHeaders();",
      "pm.test('alice: the upstream got a token issued to alice, not the client\\'s own Authorization', function () { pm.expect(json().token_owner, pm.response.text()).to.eql('alice'); pm.expect(h.authorization || '', pm.response.text()).to.match(/^Bearer at-alice-/); });",
      "pm.collectionVariables.set('puoAliceToken', h.authorization || '');",
    ],
  }),
  puCall({
    name: "[EXPECT-401] RPU-06 bob's key has no credential of its own though alice's key has one",
    r: "puoRelay", vk: "puoBobValue", tag: "puo6",
    test: [
      ...authRequiredLines("bob first call", "puoRelay", "oauth"),
      "signIn((authRequired() || {}).session_id || '', 'bob');",
    ],
  }),
  puCall({
    name: "RPU-07 bob's key sends bob's token, a different one from alice's",
    r: "puoRelay", vk: "puoBobValue", tag: "puo7",
    test: [
      "expectStatus(200, 'bob');",
      "var h = upHeaders();",
      "pm.test('bob: the upstream got a token issued to bob', function () { pm.expect(json().token_owner, pm.response.text()).to.eql('bob'); pm.expect(h.authorization, pm.response.text()).to.not.eql(pm.collectionVariables.get('puoAliceToken')); });",
    ],
  }),
  pu({
    name: "RPU-08 the relay credentials list shows each key's relay token naming the relay, and the MCP sessions list and routes know none of them",
    method: "GET",
    url: "{{baseUrl}}/health",
    test: [
      "relayRows(pm.collectionVariables.get('puoRelay'), 'token', function (rows, text) {",
      "  var tokens = rows.filter(function (s) { return s.kind === 'token'; });",
      "  pm.test('sessions: one active token per key, each naming the relay only', function () {",
      "    pm.expect(tokens.length, text).to.eql(2);",
      "    var keys = tokens.map(function (s) { return (s.virtual_key || {}).id; }).sort();",
      "    pm.expect(keys, text).to.eql([pm.collectionVariables.get('puoAliceId'), pm.collectionVariables.get('puoBobId')].sort());",
      "    tokens.forEach(function (s) { pm.expect(s.status, text).to.eql('active'); pm.expect(s.mcp_client, text).to.equal(undefined); pm.expect(s.auth_mode, text).to.eql('vk'); });",
      "  });",
      "  var ids = tokens.map(function (s) { return s.id; });",
      "  pm.collectionVariables.set('puoBobToken', (tokens.filter(function (s) { return (s.virtual_key || {}).id === pm.collectionVariables.get('puoBobId'); })[0] || {}).id || '');",
      "  mcpRows(function (rows, mtext) { pm.test('sessions: the MCP sessions list shows no relay row', function () { rows.forEach(function (s) { pm.expect(ids, mtext).to.not.include(s.id); pm.expect(s.relay, mtext).to.equal(undefined); pm.expect(s.mcp_client, mtext).to.not.equal(undefined); }); }); });",
      "  ids.forEach(function (id) {",
      "    api('DELETE', '/api/mcp/sessions/' + id, undefined, function (err, res) { pm.test('sessions: the MCP revoke route does not know relay row ' + id, function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(404); pm.expect(res.text()).to.include('MCP session not found'); }); });",
      "    api('POST', '/api/mcp/sessions/' + id + '/reauth', undefined, function (err, res) { pm.test('sessions: the MCP reauth route does not know relay row ' + id, function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(404); }); });",
      "  });",
      "});",
    ],
  }),
  puCall({
    name: "RPU-09 an upstream 401 is answered by one refresh and one retry with the new token and the same body",
    r: "puoRelay", vk: "puoAliceValue", tag: "puo9", body: { replay: "rpu-09-body", n: 9 },
    pre: [
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "pm.sendRequest({ url: UPSTREAM + '/__relay/oauth/state?who=alice', method: 'GET' }, function (err, res) {",
      "  pm.variables.set('puoBefore', JSON.stringify(err ? {} : res.json()));",
      "  // alice's live token stops working upstream; her refresh token still works, and the next token lasts 2 seconds.",
      "  pm.sendRequest({ url: UPSTREAM + '/__relay/oauth/control', method: 'POST', header: { 'Content-Type': 'application/json' }, body: { mode: 'raw', raw: JSON.stringify({ who: 'alice', revoke: true, expires_in: 2 }) } }, function () {});",
      "});",
    ],
    test: [
      "expectStatus(200, 'upstream 401');",
      "var h = upHeaders();",
      "pm.test('upstream 401: the retry carried a new token of alice', function () { pm.expect(json().token_owner, pm.response.text()).to.eql('alice'); pm.expect(h.authorization, pm.response.text()).to.not.eql(pm.collectionVariables.get('puoAliceToken')); });",
      "pm.test('upstream 401: the retry carried the request body unchanged', function () { pm.expect(sentBody(), pm.response.text()).to.eql({ replay: 'rpu-09-body', n: 9 }); });",
      "pm.collectionVariables.set('puoAliceToken', h.authorization || '');",
      "var before = JSON.parse(pm.variables.get('puoBefore') || '{}');",
      "fixture('/__relay/oauth/state?who=alice', function (s) { pm.test('upstream 401: one refusal upstream and one refresh', function () { pm.expect(s.rejected - before.rejected, JSON.stringify(s)).to.eql(1); pm.expect(s.refreshes - before.refreshes, JSON.stringify(s)).to.eql(1); }); });",
      "upstreamHits(function (n) { pm.test('upstream 401: the call was sent twice, once retried', function () { pm.expect(n).to.eql(2); }); });",
    ],
  }),
  puCall({
    name: "RPU-10 an expired token is refreshed before the call, with no 401 from the upstream",
    r: "puoRelay", vk: "puoAliceValue", tag: "puo10",
    pre: [
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "// RPU-09's token lasts 2 seconds; tokens issued from now on last an hour.",
      "setTimeout(function () {",
      "  pm.sendRequest({ url: UPSTREAM + '/__relay/oauth/state?who=alice', method: 'GET' }, function (err, res) {",
      "    pm.variables.set('puoBefore', JSON.stringify(err ? {} : res.json()));",
      "    pm.sendRequest({ url: UPSTREAM + '/__relay/oauth/control', method: 'POST', header: { 'Content-Type': 'application/json' }, body: { mode: 'raw', raw: JSON.stringify({ who: 'alice', expires_in: 3600 }) } }, function () {});",
      "  });",
      "}, 3000);",
    ],
    test: [
      "expectStatus(200, 'expired token');",
      "var h = upHeaders();",
      "pm.test('expired token: the call carried a new token of alice', function () { pm.expect(json().token_owner, pm.response.text()).to.eql('alice'); pm.expect(h.authorization, pm.response.text()).to.not.eql(pm.collectionVariables.get('puoAliceToken')); });",
      "var before = JSON.parse(pm.variables.get('puoBefore') || '{}');",
      "fixture('/__relay/oauth/state?who=alice', function (s) { pm.test('expired token: refreshed once, and the upstream refused nothing', function () { pm.expect(s.refreshes - before.refreshes, JSON.stringify(s)).to.eql(1); pm.expect(s.rejected - before.rejected, JSON.stringify(s)).to.eql(0); }); });",
      "upstreamHits(function (n) { pm.test('expired token: the call was sent once', function () { pm.expect(n).to.eql(1); }); });",
    ],
  }),
  puCall({
    name: "[EXPECT-401] RPU-11 a refresh the authorization server rejects marks the token needs_reauth and sends the key to sign in again",
    r: "puoRelay", vk: "puoAliceValue", tag: "puo11",
    pre: [
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "pm.sendRequest({ url: UPSTREAM + '/__relay/oauth/control', method: 'POST', header: { 'Content-Type': 'application/json' }, body: { mode: 'raw', raw: JSON.stringify({ who: 'alice', revoke: true, reject_refresh: true }) } }, function () {});",
    ],
    test: [
      "expectStatus(401, 'rejected refresh');",
      "var ar = authRequired() || {};",
      "pm.test('rejected refresh: relay_auth_required with a new sign-in', function () { pm.expect(ar.kind, pm.response.text()).to.eql('oauth'); pm.expect(ar.authorize_url, pm.response.text()).to.be.a('string').and.not.empty; pm.expect(ar.session_id, pm.response.text()).to.not.eql(pm.collectionVariables.get('puoAliceFlow')); });",
      "upstreamHits(function (n) { pm.test('rejected refresh: the call reached the upstream once and was not retried', function () { pm.expect(n).to.eql(1); }); });",
      "relayRows(pm.collectionVariables.get('puoRelay'), 'token', function (rows, text) {",
      "  var mine = rows.filter(function (s) { return s.kind === 'token' && (s.virtual_key || {}).id === pm.collectionVariables.get('puoAliceId'); });",
      "  pm.test('rejected refresh: alice\\'s token is needs_reauth', function () { pm.expect(mine.length, text).to.eql(1); pm.expect(mine[0].status, text).to.eql('needs_reauth'); });",
      "});",
      "fixturePost('/__relay/oauth/control', { who: 'alice', reject_refresh: false }, function () {});",
    ],
  }),
  puCall({
    name: "RPU-12 an async job is polled with its owner's own token",
    r: "puoRelay", vk: "puoBobValue", tag: "puo12", path: "/v1/protected/jobs2/start",
    body: { scenario: "ok", finish_after_ms: 0, pages: 2 },
    test: [
      "expectStatus(200, 'job start');",
      "var jobId = json().id;",
      "pm.test('job start: the upstream answered with a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "jobRows(jobId, 1, function (rows) {",
      "  pm.test('job: settled priced at 2 pages', function () { var dump = JSON.stringify(rows); pm.expect(rows.length, dump).to.eql(1); pm.expect(near(rows[0].cost, 0.1), dump).to.be.true; });",
      "  fixture('/__relay/jobs2?id=' + encodeURIComponent(jobId), function (j) { pm.test('job: every Bifrost poll carried bob\\'s token', function () { pm.expect(j.polls, JSON.stringify(j)).to.be.at.least(1); pm.expect(j.poll_owners.filter(function (o) { return o !== 'bob'; }).length, JSON.stringify(j)).to.eql(0); pm.expect(j.poll_owners.length, JSON.stringify(j)).to.eql(j.polls); }); });",
      "});",
    ],
  }),
  puCall({
    name: "RPU-13 setup: bob starts a job that never finishes, first due for a poll after 8 seconds and timing out after 12",
    r: "puoRelay", vk: "puoBobValue", tag: "puo13", path: "/v1/protected/jobs2/start", headers: { "x-kind": "short" },
    body: { scenario: "never" },
    test: [
      "expectStatus(200, 'never job start');",
      "pm.collectionVariables.set('puoNeverJob', json().id || '');",
    ],
  }),
  pu({
    name: "RPU-14 replacing the relay's OAuth client marks every token of the relay needs_reauth",
    method: "PUT",
    url: "{{baseUrl}}/api/relays/{{puoRelay}}",
    headers: { "Content-Type": "application/json" },
    body: "{{puoUpdateBody}}",
    pre: [
      "var BASE = pm.variables.get('baseUrl');",
      "pm.sendRequest({ url: BASE + '/api/relays/' + pm.collectionVariables.get('puoRelay'), method: 'GET' }, function (err, res) {",
      "  var cfg = (!err && res.code === 200) ? res.json() : {};",
      "  delete cfg.url; delete cfg.match_order;",
      "  cfg.auth = { type: 'per_user_oauth', oauth_config: {} };",
      "  pm.variables.set('puoUpdateBody', JSON.stringify(cfg));",
      "});",
    ],
    test: [
      "expectStatus(200, 'new OAuth client');",
      "pm.test('new OAuth client: the relay names a new oauth config', function () { var id = (json().auth || {}).oauth_config_id; pm.expect(id, pm.response.text()).to.be.a('string').and.not.empty; pm.expect(id, pm.response.text()).to.not.eql(pm.collectionVariables.get('puoOauthConfigId')); });",
      "relayRows(pm.collectionVariables.get('puoRelay'), 'token', function (rows, text) {",
      "  var tokens = rows.filter(function (s) { return s.kind === 'token'; });",
      "  pm.test('new OAuth client: every token of the relay needs reauth', function () { pm.expect(tokens.length, text).to.eql(2); tokens.forEach(function (s) { pm.expect(s.status, text).to.eql('needs_reauth'); }); });",
      "});",
    ],
  }),
  puCall({
    name: "[EXPECT-401] RPU-15 bob's key is sent to sign in to the new OAuth client",
    r: "puoRelay", vk: "puoBobValue", tag: "puo15",
    test: [...authRequiredLines("after client change", "puoRelay", "oauth")],
  }),
  pu({
    name: "RPU-16 a job whose owner must reconnect is never polled and ends unpriced at its timeout",
    method: "GET",
    url: "{{baseUrl}}/health",
    test: [
      "var jobId = pm.collectionVariables.get('puoNeverJob');",
      "jobRows(jobId, 1, function (rows) {",
      "  pm.test('owner not connected: one unpriced row naming the timeout', function () { var dump = JSON.stringify(rows); pm.expect(rows.length, dump).to.eql(1); pm.expect((rows[0].error_details || {}).error.type, dump).to.eql('relay_job_timeout'); pm.expect((rows[0].job_debug || {}).outcome, dump).to.eql('unpriced'); });",
      "  fixture('/__relay/jobs2?id=' + encodeURIComponent(jobId), function (j) { pm.test('owner not connected: no poll reached the upstream', function () { pm.expect(j.polls, JSON.stringify(j)).to.eql(0); }); });",
      "});",
    ],
  }),
  pu({
    name: "[EXPECT-204] RPU-18 revoking bob's relay token through the relay sessions route removes it and sends his key to sign in again",
    method: "DELETE",
    url: "{{baseUrl}}/api/relay-sessions/{{puoBobToken}}",
    test: [
      "expectStatus(204, 'revoke');",
      "relayRows(pm.collectionVariables.get('puoRelay'), 'token', function (rows, text) { pm.test('revoke: bob\\'s token is gone and alice\\'s is kept', function () { var ids = rows.map(function (s) { return s.id; }); pm.expect(ids, text).to.not.include(pm.collectionVariables.get('puoBobToken')); pm.expect(rows.filter(function (s) { return (s.virtual_key || {}).id === pm.collectionVariables.get('puoAliceId'); }).length, text).to.eql(1); }); });",
      "pm.sendRequest({ url: BASE + '/relay/' + pm.collectionVariables.get('puoRelay') + '/v1/protected/echo', method: 'POST', header: { 'Content-Type': 'application/json', 'x-bf-vk': pm.collectionVariables.get('puoBobValue') }, body: { mode: 'raw', raw: '{}' } }, function (err, res) {",
      "  pm.test('revoke: bob\\'s key is sent to sign in again', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(401); pm.expect(((res.json().extra_fields || {}).relay_auth_required || {}).kind, res.text()).to.eql('oauth'); });",
      "});",
      "api('DELETE', '/api/relay-sessions/' + pm.collectionVariables.get('puoBobToken'), undefined, function (err, res) { pm.test('revoke: the row is not found a second time', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(404); pm.expect(res.text()).to.include('Relay session not found'); }); });",
    ],
  }),
  pu({
    name: "[EXPECT-403] RPU-19 connecting a relay from the dashboard needs a signed-in user, and the MCP connect route takes no relay",
    method: "POST",
    url: "{{baseUrl}}/api/relay-sessions/connect",
    headers: { "Content-Type": "application/json" },
    body: { relay_name: "{{puoRelay}}" },
    test: [
      "expectStatus(403, 'connect without a user');",
      "pm.test('connect without a user: says a signed-in user is needed', function () { pm.expect(errMsg(), pm.response.text()).to.include('Connecting to a relay needs a signed-in user.'); });",
      "api('POST', '/api/relay-sessions/connect', {}, function (err, res) { pm.test('connect without relay_name: 400', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(400); pm.expect(res.text()).to.include('relay_name is required'); }); });",
      "api('POST', '/api/mcp/sessions/connect', { relay_name: pm.collectionVariables.get('puoRelay') }, function (err, res) { pm.test('MCP connect with relay_name: refused as a request without mcp_client_id', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(400); pm.expect(res.text()).to.include('mcp_client_id is required'); }); });",
    ],
  }),
  pu({
    name: "[EXPECT-204] RPU-17 deleting the relay removes every credential and flow it held",
    method: "DELETE",
    url: "{{baseUrl}}/api/relays/{{puoRelay}}",
    pre: [
      "var BASE = pm.variables.get('baseUrl');",
      "pm.sendRequest({ url: BASE + '/api/relay-sessions?limit=500&relay_name=' + encodeURIComponent(pm.collectionVariables.get('puoRelay')), method: 'GET' }, function (err, res) {",
      "  var rows = ((!err && res.code === 200) ? res.json().sessions : []).filter(function (s) { return s.relay && s.relay.name === pm.collectionVariables.get('puoRelay'); });",
      "  pm.variables.set('puoRowsBefore', String(rows.length));",
      "});",
    ],
    test: [
      "expectStatus(204, 'delete relay');",
      "pm.test('delete: the relay held credentials or flows before', function () { pm.expect(Number(pm.variables.get('puoRowsBefore'))).to.be.above(0); });",
      "relayRows(pm.collectionVariables.get('puoRelay'), '', function (rows, text) { pm.test('delete: no credential or flow of the relay is left', function () { pm.expect(rows.length, text).to.eql(0); }); });",
      "['puoAliceId', 'puoBobId'].forEach(function (v) { api('DELETE', '/api/governance/virtual-keys/' + pm.collectionVariables.get(v), undefined, function () {}); });",
    ],
  }),
]);

export const perUserHeaders = folder("Per-user headers: each virtual key submits its own header values for the relay",
  "A run-scoped per_user_headers relay declaring X-User-Key on the fixture's echo. A key with no values gets 401 relay_auth_required naming a submission flow; the submission page serves the relay's flow and stores the values; the key then sends its own value and never the client's copy. Another key has none of its own, a session-only request has no identity, and adding a declared header sends every key back to submit. An MCP client whose id is the relay's name keeps credentials of its own: the same key is asked to submit again for it, and deleting the relay leaves the MCP client's rows. Deleting the relay removes its credentials and flows. Case ids RPH-01..RPH-10.", [
  pu({
    name: "[EXPECT-201] RPH-01 setup: create a per_user_headers relay declaring X-User-Key, an OpenAPI per_user_headers MCP client whose id is the relay's name, and two keys granted both",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      name: "{{puhRelay}}",
      description: "Created and deleted by the relays-e2e harness",
      base_url: "http://127.0.0.1:8783",
      auth: { type: "per_user_headers", per_user_header_keys: ["X-User-Key"] },
      usage: { cost_per_request: 0.001 },
      routes: [{ method: "POST", path: "/v1/echo" }],
    },
    pre: ["pm.collectionVariables.set('puhRelay', 'harness-relay-puh-' + Date.now());"],
    test: [
      "expectStatus(201, 'create per_user_headers relay');",
      "pm.test('create: the relay keeps its declared header', function () { pm.expect((json().auth || {}).per_user_header_keys, pm.response.text()).to.eql(['X-User-Key']); });",
      "var r = pm.collectionVariables.get('puhRelay');",
      "var mcpName = 'rph_mcp_' + Date.now();",
      "pm.collectionVariables.set('puhMcpName', mcpName);",
      `var spec = JSON.stringify({ openapi: '3.0.3', info: { title: 'Echo', version: '1.0.0' }, servers: [{ url: UPSTREAM }], paths: { '/v1/echo': { post: { operationId: 'echo', responses: { '200': { description: 'ok' } } } } } });`,
      "api('POST', '/api/mcp/client', { client_id: r, name: mcpName, connection_type: 'openapi', auth_type: 'per_user_headers', per_user_header_keys: ['x-user-key'], tools_to_execute: ['*'], openapi_config: { spec: spec } }, function (err, res) {",
      "  pm.test('create: an MCP client with the relay\\'s name as its id', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200); });",
      "  var mcp = { mcp_configs: [{ mcp_client_name: mcpName, tools_to_execute: ['*'] }] };",
      "  makeKey('puh-alice', r, 'puhAlice', function () { makeKey('puh-bob', r, 'puhBob', null, mcp); }, mcp);",
      "});",
    ],
  }),
  puCall({
    name: "[EXPECT-401] RPH-02 a key with no values gets relay_auth_required naming a submission flow",
    r: "puhRelay", vk: "puhAliceValue", tag: "puh2", path: "/v1/echo",
    test: [
      ...authRequiredLines("no values", "puhRelay", "headers"),
      "pm.test('no values: the header to submit is named', function () { var ar = authRequired() || {}; pm.expect(ar.required_header_keys, pm.response.text()).to.eql(['x-user-key']); pm.expect(ar.submit_url, pm.response.text()).to.include('/workspace/relay-sessions/auth?flow=' + ar.session_id + '&kind=headers'); pm.expect(ar.submit_url, pm.response.text()).to.not.include('mcp-sessions'); });",
      "pm.collectionVariables.set('puhAliceFlow', (authRequired() || {}).session_id || '');",
    ],
  }),
  pu({
    name: "RPH-03 the relay submission route serves the relay's flow with the header to submit, and the MCP one does not know it",
    method: "GET",
    url: "{{baseUrl}}/api/relay-sessions/header-flows/{{puhAliceFlow}}",
    test: [
      "expectStatus(200, 'flow detail');",
      "pm.test('flow detail: names the relay and its header, and no MCP client', function () { var j = json(); pm.expect(j.required_header_keys, pm.response.text()).to.eql(['x-user-key']); pm.expect((j.relay || {}).name, pm.response.text()).to.eql(pm.collectionVariables.get('puhRelay')); pm.expect(j.mcp_client, pm.response.text()).to.equal(undefined); pm.expect(j.flow_mode, pm.response.text()).to.eql('vk'); });",
      "api('GET', '/api/mcp/per-user-headers/flows/' + pm.collectionVariables.get('puhAliceFlow'), undefined, function (err, res) { pm.test('flow detail: the MCP submission route does not know the relay flow', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(404); pm.expect(res.text()).to.include('Headers submission flow not found'); }); });",
      "api('PUT', '/api/mcp/per-user-headers/flows/' + pm.collectionVariables.get('puhAliceFlow'), { headers: { 'X-User-Key': 'via-mcp' } }, function (err, res) { pm.test('flow detail: the MCP submission route stores nothing for the relay flow', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(404); }); });",
    ],
  }),
  pu({
    name: "[EXPECT-400] RPH-04 a submission without the declared header is refused",
    method: "PUT",
    url: "{{baseUrl}}/api/relay-sessions/header-flows/{{puhAliceFlow}}",
    headers: { "Content-Type": "application/json" },
    body: { headers: { "X-Other": "x" } },
    test: [
      "expectStatus(400, 'missing value');",
      "pm.test('missing value: names the header', function () { pm.expect(errMsg(), pm.response.text()).to.include('missing values for required keys: x-user-key'); });",
    ],
  }),
  pu({
    name: "RPH-05 alice submits her value",
    method: "PUT",
    url: "{{baseUrl}}/api/relay-sessions/header-flows/{{puhAliceFlow}}",
    headers: { "Content-Type": "application/json" },
    body: { headers: { "X-User-Key": "alice-key-1" } },
    test: [
      "expectStatus(200, 'submit');",
      "pm.test('submit: a credential was stored', function () { pm.expect(json().credential_id, pm.response.text()).to.be.a('string').and.not.empty; });",
    ],
  }),
  puCall({
    name: "RPH-06 alice's key sends her own value and never the client's copy or its x-bf-eh copy",
    r: "puhRelay", vk: "puhAliceValue", tag: "puh6", path: "/v1/echo",
    headers: { "X-User-Key": "forged", "x-bf-eh-x-user-key": "forged-eh" },
    test: [
      "expectStatus(200, 'alice value');",
      "pm.test('alice value: the upstream got alice-key-1 only', function () { pm.expect(upHeaders()['x-user-key'], pm.response.text()).to.eql('alice-key-1'); });",
      "// The fixture echoes the headers it received in its reply, which the row keeps as the response; everything else on the row is Bifrost's own record of the call.",
      "relayLog(function (row) { var own = JSON.parse(JSON.stringify(row)); delete own.response_body; pm.test('alice value: the Relay Logs row records no value outside the upstream reply', function () { pm.expect(JSON.stringify(own).indexOf('alice-key-1'), JSON.stringify(own)).to.eql(-1); }); });",
    ],
  }),
  pu({
    name: "[EXPECT-400] RPH-07 an MCP client whose id is the relay's name does not see the relay's values: the same key is asked to submit its own",
    method: "POST",
    url: "{{baseUrl}}/v1/mcp/tool/execute",
    headers: { "Content-Type": "application/json", "x-bf-vk": "{{puhAliceValue}}" },
    body: { id: "c1", type: "function", function: { name: "{{puhMcpName}}-echo", arguments: "{}" } },
    test: [
      "expectStatus(400, 'MCP client of the same id');",
      "var mr = (json().extra_fields || {}).mcp_auth_required || {};",
      "pm.test('MCP client of the same id: mcp_auth_required for the MCP client, not a relay refusal', function () { pm.expect(mr.kind, pm.response.text()).to.eql('headers'); pm.expect(mr.mcp_client_id, pm.response.text()).to.eql(pm.collectionVariables.get('puhRelay')); pm.expect((json().extra_fields || {}).relay_auth_required, pm.response.text()).to.equal(undefined); });",
      "var r = pm.collectionVariables.get('puhRelay');",
      "relayRows(r, '', function (relayList, text) {",
      "  mcpRows(function (rows, mtext) {",
      "    var relayCreds = relayList.filter(function (s) { return s.kind === 'header'; });",
      "    var mine = rows.filter(function (s) { return s.mcp_client && s.mcp_client.client_id === r; });",
      "    pm.test('MCP client of the same id: the relay keeps its one credential and the MCP client holds only its own flow', function () {",
      "      pm.expect(relayCreds.length, text).to.eql(1);",
      "      pm.expect(relayCreds[0].mcp_client, text).to.equal(undefined);",
      "      pm.expect(mine.length, mtext).to.be.above(0);",
      "      mine.forEach(function (s) { pm.expect(s.kind, mtext).to.not.eql('header'); pm.expect(s.relay, mtext).to.equal(undefined); });",
      "      rows.forEach(function (s) { pm.expect(s.id, mtext).to.not.eql(relayCreds[0].id); });",
      "    });",
      "    api('DELETE', '/api/mcp/per-user-headers/credential/' + relayCreds[0].id, undefined, function (err, res) { pm.test('MCP client of the same id: the MCP credential revoke route does not know the relay credential', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(404); }); });",
      "  });",
      "});",
    ],
  }),
  puCall({
    name: "[EXPECT-401] RPH-08 bob's key has no values of its own, and a session-only request has no identity",
    r: "puhRelay", vk: "puhBobValue", tag: "puh7", path: "/v1/echo",
    test: [
      ...authRequiredLines("bob", "puhRelay", "headers"),
      "pm.sendRequest({ url: BASE + '/relay/' + pm.collectionVariables.get('puhRelay') + '/v1/echo?tag=' + encodeURIComponent(ID) + '-s', method: 'POST', header: { 'Content-Type': 'application/json', 'x-bf-mcp-session-id': 'rph-07-session' }, body: { mode: 'raw', raw: '{}' } }, function (err, res) {",
      "  pm.test('session only: 401 with no flow', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(401); pm.expect(res.text()).to.include('requires an identity: sign in, or send a Virtual Key (x-bf-vk)'); pm.expect(res.text()).to.not.include('relay_auth_required'); });",
      "});",
    ],
  }),
  pu({
    name: "RPH-09 declaring another header sends every key back to submit its values",
    method: "PUT",
    url: "{{baseUrl}}/api/relays/{{puhRelay}}",
    headers: { "Content-Type": "application/json" },
    body: "{{puhUpdateBody}}",
    pre: [
      "var BASE = pm.variables.get('baseUrl');",
      "pm.sendRequest({ url: BASE + '/api/relays/' + pm.collectionVariables.get('puhRelay'), method: 'GET' }, function (err, res) {",
      "  var cfg = (!err && res.code === 200) ? res.json() : {};",
      "  delete cfg.url; delete cfg.match_order;",
      "  cfg.auth = { type: 'per_user_headers', per_user_header_keys: ['X-User-Key', 'X-User-Region'] };",
      "  pm.variables.set('puhUpdateBody', JSON.stringify(cfg));",
      "});",
    ],
    test: [
      "expectStatus(200, 'add header');",
      "pm.sendRequest({ url: BASE + '/relay/' + pm.collectionVariables.get('puhRelay') + '/v1/echo', method: 'POST', header: { 'Content-Type': 'application/json', 'x-bf-vk': pm.collectionVariables.get('puhAliceValue') }, body: { mode: 'raw', raw: '{}' } }, function (err, res) {",
      "  var ar = (!err && res.code === 401) ? (res.json().extra_fields || {}).relay_auth_required || {} : {};",
      "  pm.test('add header: alice is asked for both headers', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(401); pm.expect(ar.kind, res.text()).to.eql('headers'); pm.expect(ar.required_header_keys, res.text()).to.eql(['x-user-key', 'x-user-region']); });",
      "});",
      "relayRows(pm.collectionVariables.get('puhRelay'), 'header', function (rows, text) {",
      "  var creds = rows.filter(function (s) { return s.kind === 'header'; });",
      "  pm.test('add header: alice\\'s stored values need an update', function () { pm.expect(creds.length, text).to.eql(1); pm.expect(creds[0].status, text).to.eql('needs_update'); });",
      "});",
    ],
  }),
  pu({
    name: "[EXPECT-204] RPH-10 deleting the relay removes every credential and flow it held",
    method: "DELETE",
    url: "{{baseUrl}}/api/relays/{{puhRelay}}",
    test: [
      "expectStatus(204, 'delete relay');",
      "relayRows(pm.collectionVariables.get('puhRelay'), '', function (rows, text) { pm.test('delete: no credential or flow of the relay is left', function () { pm.expect(rows.length, text).to.eql(0); }); });",
      "mcpRows(function (rows, text) {",
      "  var r = pm.collectionVariables.get('puhRelay');",
      "  var mine = rows.filter(function (s) { return s.mcp_client && s.mcp_client.client_id === r; });",
      "  pm.test('delete: the MCP client of the same id keeps its own flow', function () { pm.expect(mine.length, text).to.be.above(0); });",
      "  api('DELETE', '/api/mcp/client/' + encodeURIComponent(r), undefined, function () {});",
      "  // The keys go last: deleting a key deletes its flows.",
      "  ['puhAliceId', 'puhBobId'].forEach(function (v) { api('DELETE', '/api/governance/virtual-keys/' + pm.collectionVariables.get(v), undefined, function () {}); });",
      "});",
    ],
  }),
]);
