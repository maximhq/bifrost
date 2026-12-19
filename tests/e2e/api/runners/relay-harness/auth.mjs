// Relay harness cases: upstream auth and the caller overrides a relay wins over.
// build-relay-harness.mjs generates the collection from these; an item's name gets the " - relays-e2e" suffix.
import { folder, item, keepRelayId, mint } from "../lib/relay-harness.mjs";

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
      keepRelayId("relayCallerProofId"),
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
    url: "{{baseUrl}}/api/relays/{{relayCallerProofId}}",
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
      keepRelayId("relayGapAuthBasicId"),
      "// The other run-scoped relays of this folder, created alongside the first.",
      "var others = [{\"var\":\"relayGapAuthNone\",\"cfg\":{\"base_url\":\"http://127.0.0.1:8783\",\"auth\":{\"type\":\"none\"},\"usage\":{\"cost_per_request\":0.001},\"routes\":[{\"method\":\"POST\",\"path\":\"/v1/echo\"}]}},{\"var\":\"relayGapAuthPrefix\",\"cfg\":{\"base_url\":\"http://127.0.0.1:8783\",\"auth\":{\"type\":\"header\",\"header_name\":\"X-Upstream-Key\",\"value_prefix\":\"Token \"},\"credential\":{\"value\":\"sk-harness-relay-prefix\"},\"usage\":{\"cost_per_request\":0.001},\"routes\":[{\"method\":\"POST\",\"path\":\"/v1/echo\"}]}},{\"var\":\"relayGapAuthSig\",\"cfg\":{\"base_url\":\"http://127.0.0.1:8783\",\"auth\":{\"type\":\"aws_sigv4\",\"aws\":{\"service\":\"textract\"}},\"credential\":{\"aws\":{\"access_key\":\"AKIAHARNESSRELAY0000\",\"secret_key\":\"harness-relay-secret-key\",\"region\":\"us-east-1\"}},\"usage\":{\"cost_per_request\":0.001},\"routes\":[{\"method\":\"POST\",\"path\":\"/v1/echo\",\"headers\":{\"X-Amz-Target\":\"Textract.*\"}}]}}];",
      "others.forEach(function (o) {",
      "  o.cfg.name = pm.collectionVariables.get(o.var);",
      "  api('POST', '/api/relays', o.cfg, function (err, res, created) {",
      "    pm.test('create ' + o.cfg.name + ': HTTP 201', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(201); });",
      "    // Kept as <name variable>Id, which cleanup deletes by.",
      "    if (!err && res.code === 201) { pm.collectionVariables.set(o.var + 'Id', created.id || ''); }",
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
    url: "{{baseUrl}}/api/relays/{{relayGapAuthBasicId}}",
    headers: { "Content-Type": "application/json" },
    helpers: true,
    test: [
      "expectStatus(204, 'cleanup basic');",
      "['relayGapAuthNone', 'relayGapAuthPrefix', 'relayGapAuthSig'].forEach(function (v) {",
      "  api('DELETE', '/api/relays/' + pm.collectionVariables.get(v + 'Id'), undefined, function (err, res) { pm.test('cleanup ' + v + ': HTTP 204', function () { pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(204); }); });",
      "});",
    ],
  }),
]);
