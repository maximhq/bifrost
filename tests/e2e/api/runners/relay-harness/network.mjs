// Relay harness cases: timeouts, limits, large replies and unreachable upstreams.
// build-relay-harness.mjs generates the collection from these; an item's name gets the " - relays-e2e" suffix.
import { folder, item, mint } from "../lib/relay-harness.mjs";

export const errorsAndLimits = folder("Errors and limits: timeout message, body depth and forced field names",
  "A relay timeout names the relay's own timeout_seconds (a run-scoped relay points at the fixture's /v1/slow, which answers after 3 seconds, with a 1 second timeout). A route billing on a request-body path accepts bodies nested up to 1000 levels and refuses deeper ones. A forced field key has no length cap.", [
  item({
    name: "[EXPECT-201] setup: create a run-scoped relay whose upstream never answers, with a 1 second timeout",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayTimeoutName}}",
      "description": "Created and deleted by the relays-e2e harness",
      "base_url": "http://127.0.0.1:8783",
      "auth": {
        "type": "none"
      },
      "network": {
        "timeout_seconds": 1
      },
      "skip_route_check": true
    },
    pre: [
      "pm.collectionVariables.set('relayTimeoutName', 'harness-relay-timeout-' + Date.now());",
    ],
    test: [
      "pm.test('create: HTTP 201', function () { pm.expect(pm.response.code, 'expected 201, got: ' + pm.response.text()).to.eql(201); });",
    ],
  }),
  item({
    name: "[EXPECT-504] a relay timeout names the relay's own timeout_seconds setting",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayTimeoutName}}/v1/slow",
    headers: { "Content-Type": "application/json" },
    body: {},
    test: [
      "pm.test('timeout: HTTP 504', function () { pm.expect(pm.response.code, 'expected 504, got: ' + pm.response.text()).to.eql(504); });",
      "var msg = (((pm.response.json() || {}).error) || {}).message || '';",
      "pm.test('timeout: the message names the relay and its timeout_seconds', function () {",
      "  pm.expect(msg, pm.response.text()).to.include('did not answer within 1 second');",
      "  pm.expect(msg, pm.response.text()).to.include('raise timeout_seconds in relay \"' + pm.collectionVariables.get('relayTimeoutName') + '\"');",
      "});",
    ],
  }),
  item({
    name: "[EXPECT-204] cleanup: delete the run-scoped timeout relay",
    method: "DELETE",
    url: "{{baseUrl}}/api/relays/{{relayTimeoutName}}",
    headers: { "Content-Type": "application/json" },
    test: [
      "pm.test('cleanup: HTTP 204', function () { pm.expect(pm.response.code, 'expected 204, got: ' + pm.response.text()).to.eql(204); });",
    ],
  }),
  item({
    name: "a body nested 1000 levels, the limit, on a route billing a request-body path is relayed and priced",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-pricing/v1/translate?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "sk-bf-harness-relay-all", "Content-Type": "application/json" },
    body: "{{relayNestedBody}}",
    pre: [
      ...mint("d1"),
      "// Exactly the 1000 level limit, counting the top one; 1001 is refused by the next case.",
      "var n = 1000;",
      "pm.variables.set('relayNestedBody', '{\"text\":\"hello\",\"n\":' + new Array(n - 1).join('{\"n\":') + '{}' + new Array(n - 1).join('}') + '}');",
    ],
    helpers: true,
    test: [
      "pm.test('1000 levels: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "relayLog(function (row) {",
      "  pm.test('1000 levels: billed for the 5 characters of text', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.0005), 'cost should be 0.0005: ' + dump).to.be.true; });",
      "});",
    ],
  }),
  item({
    name: "[EXPECT-400] a body nested 1001 levels on a route billing a request-body path is refused and never reaches the upstream",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-pricing/v1/translate?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "sk-bf-harness-relay-all", "Content-Type": "application/json" },
    body: "{{relayNestedBody}}",
    pre: [
      ...mint("d2"),
      "var n = 1001;",
      "pm.variables.set('relayNestedBody', '{\"text\":\"hello\",\"n\":' + new Array(n - 1).join('{\"n\":') + '{}' + new Array(n - 1).join('}') + '}');",
    ],
    helpers: true,
    test: [
      "pm.test('1001 levels: HTTP 400', function () { pm.expect(pm.response.code, 'expected 400, got: ' + pm.response.text()).to.eql(400); });",
      "pm.test('1001 levels: the refusal names the 1000 level limit', function () { pm.expect(pm.response.text()).to.include('nests deeper than 1000 levels'); });",
      "upstreamHits(function (n) { pm.test('1001 levels: the upstream was never called', function () { pm.expect(n, 'upstream hits for ' + ID).to.eql(0); }); });",
    ],
  }),
  item({
    name: "[EXPECT-201] a relay whose forced field key is 200 characters long is saved",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayLongFieldName}}",
      "description": "Created and deleted by the relays-e2e harness",
      "base_url": "http://127.0.0.1:8783",
      "auth": {
        "type": "none"
      },
      "body_overrides": {
        "options.{{relayLongFieldKey}}": true
      },
      "routes": [
        {
          "method": "POST",
          "path": "/v1/echo"
        }
      ]
    },
    pre: [
      "pm.collectionVariables.set('relayLongFieldName', 'harness-relay-longfield-' + Date.now());",
      "pm.variables.set('relayLongFieldKey', new Array(201).join('f'));",
    ],
    test: [
      "pm.test('long forced field: HTTP 201', function () { pm.expect(pm.response.code, 'expected 201, got: ' + pm.response.text()).to.eql(201); });",
      "pm.test('long forced field: the saved relay keeps the key', function () { var bo = (pm.response.json() || {}).body_overrides || {}; pm.expect(Object.keys(bo), pm.response.text()).to.eql(['options.' + new Array(201).join('f')]); });",
    ],
  }),
  item({
    name: "[EXPECT-204] cleanup: delete the long forced field relay",
    method: "DELETE",
    url: "{{baseUrl}}/api/relays/{{relayLongFieldName}}",
    headers: { "Content-Type": "application/json" },
    test: [
      "pm.test('cleanup: HTTP 204', function () { pm.expect(pm.response.code, 'expected 204, got: ' + pm.response.text()).to.eql(204); });",
    ],
  }),
]);

export const timeouts = folder("Timeouts, delays, large replies and an unreachable upstream",
  "A run-scoped relay under /v1/program with timeout_seconds 3, priced at a $0.001 fee plus usage.n x $0.01, and a second one pointed at a closed port. A reply slower than usual but inside the timeout succeeds; a body that stalls after its headers still times out; a buffered reply is held whole only up to 64 MiB, so a 3 MB reply (sent through the fixture's client in summary mode, to keep it out of the newman report) comes back whole, is priced from a field after the padding and its row counts every byte; an upstream that cannot be reached answers 502 and charges nothing.", [
  item({
    name: "[EXPECT-201] setup: create a run-scoped relay with a 3 second timeout and one aimed at a closed port",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayGapNet}}",
      "description": "Created and deleted by the relays-e2e harness",
      "base_url": "http://127.0.0.1:8783/v1/program",
      "credential": {
        "value": "sk-harness-relay-net"
      },
      "usage": {
        "cost_per_request": 0.001,
        "units_path": "usage.n",
        "cost_per_unit": 0.01
      },
      "network": {
        "timeout_seconds": 3
      },
      "routes": [
        {
          "method": "POST",
          "path": "/b"
        }
      ]
    },
    pre: [
      "var stamp = Date.now();",
      "pm.collectionVariables.set('relayGapNet', 'harness-relay-gap-net-' + stamp);",
      "pm.collectionVariables.set('relayGapDead', 'harness-relay-gap-dead-' + stamp);",
    ],
    helpers: true,
    test: [
      "expectStatus(201, 'create');",
      "var dead = { name: pm.collectionVariables.get('relayGapDead'), base_url: 'http://127.0.0.1:1', credential: { value: 'sk-harness-relay-dead' }, usage: { cost_per_request: 0.001 }, routes: [{ method: 'POST', path: '/v1/echo' }] };",
      "api('POST', '/api/relays', dead, function (err, res) { pm.test('create dead relay: HTTP 201', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(201); }); });",
    ],
  }),
  item({
    name: "a reply 1.5 seconds slow, inside the 3 second timeout, succeeds and the row records the wait",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapNet}}/b?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"__reply\":{\"delay_ms\":1500,\"body\":{\"usage\":{\"n\":1},\"data\":[]}}}",
    pre: [
      ...mint("g71"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'slow reply');",
      "relayLog(function (row) { pm.test('slow reply: priced, with a latency of at least the delay', function () { var dump = JSON.stringify(row); pm.expect(near(row.cost, 0.011), dump).to.be.true; pm.expect(row.latency, dump).to.be.at.least(1400); pm.expect(row.upstream_latency, dump).to.be.at.least(1400); }); });",
    ],
  }),
  item({
    name: "[EXPECT-504] headers that arrive in time with a body that stalls past timeout_seconds still time out",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapNet}}/b?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"__reply\":{\"stall_ms\":4500,\"body\":{\"usage\":{\"n\":1},\"data\":[]}}}",
    pre: [
      ...mint("g72"),
    ],
    helpers: true,
    test: [
      "expectStatus(504, 'stalled body');",
      "pm.test('stalled body: the message names timeout_seconds', function () { pm.expect(errMsg(), pm.response.text()).to.include('raise timeout_seconds'); });",
      "relayLog(function (row) { pm.test('stalled body: an error row with no charge', function () { var dump = JSON.stringify(row); pm.expect(row.status, dump).to.eql('error'); pm.expect(row.status_code, dump).to.eql(504); pm.expect(row.cost === undefined || row.cost === null, dump).to.be.true; }); });",
    ],
  }),
  item({
    name: "a 3 MB reply comes back whole, is priced from a field after the padding, and its row counts every byte",
    method: "GET",
    url: "{{baseUrl}}/health",
    pre: [
      ...mint("big"),
    ],
    helpers: true,
    test: [
      "// Sent through the fixture's client in summary mode, so the multi-MB reply stays out of the newman report.",
      "var spec = { url: BASE + '/relay/' + pm.collectionVariables.get('relayGapNet') + '/b', headers: { 'Content-Type': 'application/json', 'x-request-id': ID }, json: { __reply: { pad_bytes: 3145728, body: { usage: { n: 2 } } } }, summary: true };",
      "pm.sendRequest({ url: UPSTREAM + '/__relay/send', method: 'POST', header: { 'Content-Type': 'application/json' }, body: { mode: 'raw', raw: JSON.stringify(spec) } }, function (err, res) {",
      "  pm.test('large reply: the fixture client answered 200', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200); });",
      "  if (err || res.code !== 200) { return; }",
      "  var out = res.json();",
      "  // The fixture sends {\"pad\":\"x...x\",\"usage\":{\"n\":2}}, so the reply is the padding plus that frame.",
      "  var BYTES = 3145728 + JSON.stringify({ pad: '', usage: { n: 2 } }).length;",
      "  pm.test('large reply: 200 with more than 3 MB and the trailing usage intact', function () { pm.expect(out.status, JSON.stringify(out)).to.eql(200); pm.expect(out.bytes, JSON.stringify(out)).to.eql(BYTES); pm.expect(out.tail, out.tail).to.include('\"usage\":{\"n\":2}'); });",
      "  // Stats by request id carry the row's bytes and cost without its body.",
      "  function stats(attempt) {",
      "    api('GET', '/api/relay-logs/stats?request_id=' + encodeURIComponent(ID), undefined, function (e2, r2, s) {",
      "      if (e2 || r2.code !== 200) { return pm.test('large reply: stats lookup answers 200', function () { pm.expect.fail(e2 ? String(e2) : r2.code + ' ' + r2.text()); }); }",
      "      // Only a 200 whose row has not landed yet is retried.",
      "      if (!s.total_requests && attempt < 20) { return setTimeout(function () { stats(attempt + 1); }, 500); }",
      "      pm.test('large reply: one row counting every byte, priced from the trailing usage', function () { var dump = r2.text(); pm.expect(s.total_requests, dump).to.eql(1); pm.expect(s.total_bytes_out, dump).to.eql(BYTES); pm.expect(near(s.total_cost, 0.021), dump).to.be.true; });",
      "    });",
      "  }",
      "  stats(0);",
      "});",
    ],
  }),
  item({
    name: "a buffered reply of exactly 64 MiB, the bound, comes back whole",
    method: "GET",
    url: "{{baseUrl}}/health",
    pre: [
      ...mint("bound"),
    ],
    helpers: true,
    test: [
      "// 64 chunks of 1 MiB with no event-stream type, so the Auto route reads the reply whole; summary mode keeps it out of the report.",
      "var MIB = new Array(1048577).join('z');",
      "var spec = { url: BASE + '/relay/' + pm.collectionVariables.get('relayGapNet') + '/b', headers: { 'Content-Type': 'application/json', 'x-request-id': ID }, json: { __reply: { content_type: 'application/json', chunks: [{ data: MIB, repeat: 64 }] } }, summary: true };",
      "pm.sendRequest({ url: UPSTREAM + '/__relay/send', method: 'POST', header: { 'Content-Type': 'application/json' }, body: { mode: 'raw', raw: JSON.stringify(spec) } }, function (err, res) {",
      "  pm.test('64 MiB reply: the fixture client answered 200', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200); });",
      "  if (err || res.code !== 200) { return; }",
      "  var out = res.json();",
      "  pm.test('64 MiB reply: 200 with every byte', function () { pm.expect(out.status, JSON.stringify(out)).to.eql(200); pm.expect(out.bytes, JSON.stringify(out)).to.eql(67108864); });",
      "});",
    ],
  }),
  item({
    name: "a buffered reply past 64 MiB is refused with 502 instead of held whole",
    method: "GET",
    url: "{{baseUrl}}/health",
    pre: [
      ...mint("past"),
    ],
    helpers: true,
    test: [
      "// 65 chunks of 1 MiB with no event-stream type, so the Auto route would read the reply whole.",
      "var MIB = new Array(1048577).join('z');",
      "var spec = { url: BASE + '/relay/' + pm.collectionVariables.get('relayGapNet') + '/b', headers: { 'Content-Type': 'application/json', 'x-request-id': ID }, json: { __reply: { content_type: 'application/json', chunks: [{ data: MIB, repeat: 65 }] } }, summary: true };",
      "pm.sendRequest({ url: UPSTREAM + '/__relay/send', method: 'POST', header: { 'Content-Type': 'application/json' }, body: { mode: 'raw', raw: JSON.stringify(spec) } }, function (err, res) {",
      "  pm.test('past the bound: the fixture client answered 200', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200); });",
      "  if (err || res.code !== 200) { return; }",
      "  var out = res.json();",
      "  pm.test('past the bound: 502 naming the 64 MiB bound, not the reply', function () { pm.expect(out.status, JSON.stringify(out)).to.eql(502); pm.expect(out.bytes, JSON.stringify(out)).to.be.below(1048576); pm.expect(String(out.head), JSON.stringify(out)).to.include('64 MiB'); });",
      "  // Stats by request id carry the row's status and cost without its body.",
      "  function stats(attempt) {",
      "    api('GET', '/api/relay-logs/stats?request_id=' + encodeURIComponent(ID), undefined, function (e2, r2, s) {",
      "      if (e2 || r2.code !== 200) { return pm.test('past the bound: stats lookup answers 200', function () { pm.expect.fail(e2 ? String(e2) : r2.code + ' ' + r2.text()); }); }",
      "      if (!s.total_requests && attempt < 20) { return setTimeout(function () { stats(attempt + 1); }, 500); }",
      "      pm.test('past the bound: one error row with no charge', function () { var dump = r2.text(); pm.expect(s.total_requests, dump).to.eql(1); pm.expect(s.error_count, dump).to.eql(1); pm.expect(s.total_cost || 0, dump).to.eql(0); });",
      "    });",
      "  }",
      "  stats(0);",
      "});",
    ],
  }),
  item({
    name: "[EXPECT-502] an unreachable upstream answers 502, writes an error row and charges nothing",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapDead}}/v1/echo?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("g73"),
    ],
    helpers: true,
    test: [
      "expectStatus(502, 'unreachable');",
      "pm.test('unreachable: the error names no credential', function () { pm.expect(pm.response.text()).to.not.include('sk-harness-relay-dead'); });",
      "relayLog(function (row) { pm.test('unreachable: an error row with no charge', function () { var dump = JSON.stringify(row); pm.expect(row.status, dump).to.eql('error'); pm.expect(row.status_code, dump).to.eql(502); pm.expect(row.cost === undefined || row.cost === null, dump).to.be.true; }); });",
    ],
  }),
  item({
    name: "[EXPECT-204] cleanup: delete the run-scoped network relays",
    method: "DELETE",
    url: "{{baseUrl}}/api/relays/{{relayGapNet}}",
    headers: { "Content-Type": "application/json" },
    helpers: true,
    test: [
      "expectStatus(204, 'cleanup');",
      "api('DELETE', '/api/relays/' + pm.collectionVariables.get('relayGapDead'), undefined, function (err, res) { pm.test('cleanup dead relay: HTTP 204', function () { pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(204); }); });",
    ],
  }),
]);
