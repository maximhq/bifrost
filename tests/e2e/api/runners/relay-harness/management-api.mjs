// Relay harness cases: the relay management API and its validation.
// build-relay-harness.mjs generates the collection from these; an item's name gets the " - relays-e2e" suffix.
import { folder, item, mint, matrix } from "../lib/relay-harness.mjs";

export const management = folder("Management API: create, read, list, update live, refuse bad updates, reload under traffic and delete",
  "A run-scoped relay managed through /api/relays. Reads return the credential masked, the caller URL and the route match order; list takes search, limit and offset. An update that sends the masked credential back keeps the stored one and goes live at once; a rename, an unknown relay or a config that does not compile (an unparseable CA) is refused and the live relay keeps serving. Thirty calls in flight while the price changes all succeed, each priced at the old fee or the new one. A deleted relay answers relay not found.", [
  item({
    name: "[EXPECT-201] create a run-scoped relay through the management API",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayGapCrud}}",
      "description": "Created and deleted by the relays-e2e harness",
      "base_url": "http://127.0.0.1:8783",
      "credential": {
        "value": "sk-harness-relay-crud-secret"
      },
      "usage": {
        "cost_per_request": 0.001
      },
      "routes": [
        {
          "method": "POST",
          "path": "/v1/**"
        },
        {
          "method": "POST",
          "path": "/v1/echo"
        }
      ]
    },
    pre: [
      "pm.collectionVariables.set('relayGapCrud', 'harness-relay-gap-crud-' + Date.now());",
    ],
    helpers: true,
    test: [
      "expectStatus(201, 'create');",
      "pm.test('create: the reply names the caller URL and masks the credential', function () { var j = json(); pm.expect(j.url, pm.response.text()).to.eql('/relay/' + pm.collectionVariables.get('relayGapCrud')); pm.expect(pm.response.text()).to.not.include('sk-harness-relay-crud-secret'); });",
    ],
  }),
  item({
    name: "[EXPECT-409] creating a relay under a name already taken is refused",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayGapCrud}}",
      "base_url": "http://127.0.0.1:8783",
      "credential": {
        "value": "sk-other"
      }
    },
    helpers: true,
    test: [
      "expectStatus(409, 'duplicate');",
    ],
  }),
  item({
    name: "reading the relay returns the credential masked and the order the gateway tries its routes in",
    method: "GET",
    url: "{{baseUrl}}/api/relays/{{relayGapCrud}}",
    headers: { "Content-Type": "application/json" },
    helpers: true,
    test: [
      "expectStatus(200, 'get');",
      "var j = json();",
      "pm.test('get: masked credential', function () { var v = ((j.credential || {}).value || {}).value || ''; pm.expect(v, JSON.stringify(j.credential)).to.include('*'); pm.expect(v).to.not.eql('sk-harness-relay-crud-secret'); });",
      "pm.test('get: the exact /v1/echo route is tried before /v1/**', function () { pm.expect(j.match_order, JSON.stringify(j)).to.eql([1, 0]); });",
    ],
  }),
  item({
    name: "the relay list finds the relay by search, paged by limit",
    method: "GET",
    url: "{{baseUrl}}/api/relays?search={{relayGapCrud}}&limit=5&offset=0",
    headers: { "Content-Type": "application/json" },
    helpers: true,
    test: [
      "expectStatus(200, 'list');",
      "pm.test('list: one match, the run-scoped relay', function () { var j = json(); pm.expect(j.total_count, pm.response.text()).to.eql(1); pm.expect(j.relays[0].name, pm.response.text()).to.eql(pm.collectionVariables.get('relayGapCrud')); });",
    ],
  }),
  item({
    name: "[EXPECT-400] the relay list refuses a limit of 0",
    method: "GET",
    url: "{{baseUrl}}/api/relays?limit=0",
    headers: { "Content-Type": "application/json" },
    helpers: true,
    test: [
      "expectStatus(400, 'list limit');",
      "pm.test('list limit: the message names the bound', function () { pm.expect(errMsg(), pm.response.text()).to.include('invalid limit'); });",
    ],
  }),
  item({
    name: "a call signs in with the stored credential and pays the created fee",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapCrud}}/v1/echo?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("g135"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'call');",
      "pm.test('call: the stored credential reached the upstream', function () { pm.expect(upHeaders().authorization).to.eql('Bearer sk-harness-relay-crud-secret'); });",
      "relayLog(function (row) { pm.test('call: priced at $0.001', function () { pm.expect(near(row.cost, 0.001), JSON.stringify(row)).to.be.true; }); });",
    ],
  }),
  item({
    name: "an update that sends the masked credential back keeps the stored one and changes the fee",
    method: "PUT",
    url: "{{baseUrl}}/api/relays/{{relayGapCrud}}",
    headers: { "Content-Type": "application/json" },
    body: "{{relayGapCrudPut}}",
    pre: [
      "// A fresh body: the created relay's fields, the masked credential as the API returned it, and the new fee.",
      "// Left empty unless the read succeeds, so a failed read fails the PUT instead of sending a stale body.",
      "pm.variables.set('relayGapCrudPut', '');",
      "pm.sendRequest({ url: pm.variables.get('baseUrl') + '/api/relays/' + pm.collectionVariables.get('relayGapCrud'), method: 'GET', header: { 'X-Bifrost-Setup-Token': pm.variables.get('setupToken') || 'bifrost-e2e-setup-token' } }, function (err, res) {",
      "  var ok = !err && res.code === 200;",
      "  pm.test('update: reading the relay answers 200', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200); });",
      "  if (!ok) { return; }",
      "  var masked = (function () { try { return res.json().credential; } catch (e) { return undefined; } })();",
      "  var maskedValue = String(((masked || {}).value || {}).value || '');",
      "  pm.test('update: the relay read carries a masked credential', function () { pm.expect(maskedValue, res.text()).to.include('*'); });",
      "  if (maskedValue.indexOf('*') === -1) { return; }",
      "  pm.variables.set('relayGapCrudPut', JSON.stringify({ name: pm.collectionVariables.get('relayGapCrud'), description: 'Created and deleted by the relays-e2e harness', base_url: 'http://127.0.0.1:8783', credential: masked, usage: { cost_per_request: 0.004 }, routes: [{ method: 'POST', path: '/v1/**' }, { method: 'POST', path: '/v1/echo' }] }));",
      "});",
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'update');",
      "pm.test('update: the reply carries the new fee and a masked credential', function () { pm.expect(json().usage.cost_per_request).to.eql(0.004); pm.expect(pm.response.text()).to.not.include('sk-harness-relay-crud-secret'); });",
    ],
  }),
  item({
    name: "the next call still signs in with the stored credential and pays the new fee",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapCrud}}/v1/echo?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("g136"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'after update');",
      "pm.test('after update: the stored credential survived the masked round trip', function () { pm.expect(upHeaders().authorization).to.eql('Bearer sk-harness-relay-crud-secret'); });",
      "relayLog(function (row) { pm.test('after update: priced at the new $0.004', function () { pm.expect(near(row.cost, 0.004), JSON.stringify(row)).to.be.true; }); });",
    ],
  }),
  item({
    name: "[EXPECT-400] an update that renames the relay is refused",
    method: "PUT",
    url: "{{baseUrl}}/api/relays/{{relayGapCrud}}",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "harness-relay-gap-renamed",
      "base_url": "http://127.0.0.1:8783",
      "credential": {
        "value": "sk-x"
      }
    },
    helpers: true,
    test: [
      "expectStatus(400, 'rename');",
      "pm.test('rename: the message says the name is fixed', function () { pm.expect(errMsg(), pm.response.text()).to.include(\"a relay's name cannot be changed\"); });",
    ],
  }),
  item({
    name: "[EXPECT-400] an update whose CA certificate does not parse is refused and the live relay keeps serving",
    method: "PUT",
    url: "{{baseUrl}}/api/relays/{{relayGapCrud}}",
    headers: { "Content-Type": "application/json" },
    body: {
      "base_url": "http://127.0.0.1:8783",
      "credential": {
        "value": "sk-x"
      },
      "network": {
        "ca_cert_pem": "not a certificate"
      },
      "routes": []
    },
    helpers: true,
    test: [
      "expectStatus(400, 'bad update');",
      "pm.test('bad update: the message names the CA', function () { pm.expect(errMsg(), pm.response.text()).to.include('ca_cert_pem'); });",
      "// A fresh id per run: this case sets no relayReqId of its own, so a reused one could match another run's row.",
      "var afterId = 'relay-' + Date.now() + '-' + Math.floor(Math.random() * 1e6) + '-bad-update-after';",
      "function afterRow(attempt) { pm.sendRequest({ url: BASE + '/api/relay-logs?request_id=' + encodeURIComponent(afterId) + '&limit=5', method: 'GET' }, function (err, res) { if (err || res.code !== 200) { return pm.test('bad update: the follow-up row lookup answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); } var rows = res.json().logs || []; if (!rows.length && attempt < 20) { return setTimeout(function () { afterRow(attempt + 1); }, 500); } pm.test('bad update: the follow-up call is still priced by the live route', function () { var dump = err ? String(err) : res.text(); pm.expect(rows.length, dump).to.eql(1); pm.expect(rows[0].route_path, dump).to.eql('/v1/echo'); pm.expect(near(rows[0].cost, 0.004), dump).to.be.true; }); }); }",
      "pm.sendRequest({ url: BASE + '/relay/' + pm.collectionVariables.get('relayGapCrud') + '/v1/echo?tag=' + encodeURIComponent(afterId), method: 'POST', header: { 'Content-Type': 'application/json', 'x-request-id': afterId }, body: { mode: 'raw', raw: '{}' } }, function (err, res) { pm.test('bad update: the old routes and credential still serve', function () { pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(200); pm.expect(res.json().headers.authorization).to.eql('Bearer sk-harness-relay-crud-secret'); }); afterRow(0); });",
    ],
  }),
  item({
    name: "[EXPECT-404] updating a relay nobody created answers not found",
    method: "PUT",
    url: "{{baseUrl}}/api/relays/harness-relay-gap-nobody",
    headers: { "Content-Type": "application/json" },
    body: {
      "base_url": "http://127.0.0.1:8783",
      "credential": {
        "value": "sk-x"
      }
    },
    helpers: true,
    test: [
      "expectStatus(404, 'update unknown');",
    ],
  }),
  item({
    name: "[EXPECT-400] a create body that is not JSON is refused",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: "{not json",
    helpers: true,
    test: [
      "expectStatus(400, 'bad JSON');",
      "pm.test('bad JSON: the message says the relay is invalid', function () { pm.expect(errMsg(), pm.response.text()).to.include('invalid relay'); });",
    ],
  }),
  item({
    name: "thirty calls in flight while the fee changes all succeed, each priced at the old fee or the new one",
    method: "GET",
    url: "{{baseUrl}}/health",
    helpers: true,
    test: [
      "var NAME = pm.collectionVariables.get('relayGapCrud');",
      "var RUN = 'load-' + Date.now() + '-' + Math.floor(Math.random() * 1e6);",
      "var BATCH = 15, total = 30, pending = total + 1, statuses = [], ids = [];",
      "// One more call with its own id and tag, held at the fixture for 8s so it is open from before the update until after it.",
      "var HELD = RUN + '-held', heldStatus = null;",
      "function failNow(label, err, res) { pm.test(label, function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "// Every load call has its own x-request-id, so each must own exactly one Relay Logs row.",
      "function rows(attempt) {",
      "  api('GET', '/api/relay-logs?relay_names=' + encodeURIComponent(NAME) + '&search=load-&limit=100', undefined, function (err, res, body) {",
      "    if (err || res.code !== 200) { return failNow('reload under traffic: Relay Logs lookup answers 200', err, res); }",
      "    var byId = {};",
      "    (body.logs || []).forEach(function (r) { if (r.request_id === HELD || ids.indexOf(r.request_id) !== -1) { (byId[r.request_id] = byId[r.request_id] || []).push(r); } });",
      "    var missing = ids.concat([HELD]).filter(function (id) { return !byId[id]; });",
      "    if (missing.length && attempt < 10) { setTimeout(function () { rows(attempt + 1); }, 1000); return; }",
      "    var dump = JSON.stringify(byId);",
      "    pm.test('reload under traffic: exactly one row per request id', function () { pm.expect(ids.filter(function (id) { return (byId[id] || []).length !== 1; }), dump).to.eql([]); });",
      "    var costs = ids.map(function (id) { var r = (byId[id] || [])[0]; return r ? r.cost : null; });",
      "    pm.test('reload under traffic: each call is priced at $0.004 or $0.006', function () { pm.expect(costs.filter(function (c) { return !near(c, 0.004) && !near(c, 0.006); }), JSON.stringify(costs)).to.eql([]); });",
      "    // ids are pushed in fire order, so the first BATCH costs are the calls sent before the update.",
      "    var early = costs.slice(0, BATCH), late = costs.slice(BATCH);",
      "    pm.test('reload under traffic: a call open across the commit kept the old $0.004 fee', function () { pm.expect(early.some(function (c) { return near(c, 0.004); }), JSON.stringify(early)).to.be.true; });",
      "    pm.test('reload under traffic: every call sent after the update is priced at $0.006', function () { pm.expect(late.length, JSON.stringify(costs)).to.eql(total - BATCH); pm.expect(late.filter(function (c) { return !near(c, 0.006); }), JSON.stringify(late)).to.eql([]); });",
      "    pm.test('reload under traffic: the call held open across the update kept the old $0.004 fee on its own row', function () { var held = byId[HELD] || []; pm.expect(held.length, dump).to.eql(1); pm.expect(near(held[0].cost, 0.004), 'cost should be 0.004: ' + JSON.stringify(held)).to.be.true; });",
      "  });",
      "}",
      "function finish() {",
      "  pm.test('reload under traffic: every call answered 200', function () { pm.expect(statuses.filter(function (s) { return s !== 200; }), JSON.stringify(statuses)).to.eql([]); });",
      "  pm.test('reload under traffic: the held call answered 200', function () { pm.expect(heldStatus).to.eql(200); });",
      "  setTimeout(function () { rows(0); }, 2000);",
      "}",
      "// The fixture holds each call open for 2s, long enough to stay in flight through the fee update.",
      "function fire(i) {",
      "  var id = RUN + '-' + i;",
      "  ids.push(id);",
      "  pm.sendRequest({ url: BASE + '/relay/' + NAME + '/v1/program/load-' + i + '?tag=' + encodeURIComponent(RUN), method: 'POST', header: { 'Content-Type': 'application/json', 'x-request-id': id }, body: { mode: 'raw', raw: JSON.stringify({ __reply: { delay_ms: 2000, body: { ok: i } } }) } }, function (err, res) { statuses.push(err ? String(err) : res.code); if (--pending === 0) { finish(); } });",
      "}",
      "function fireHeld() {",
      "  pm.sendRequest({ url: BASE + '/relay/' + NAME + '/v1/program/load-held?tag=' + encodeURIComponent(HELD), method: 'POST', header: { 'Content-Type': 'application/json', 'x-request-id': HELD }, body: { mode: 'raw', raw: JSON.stringify({ __reply: { delay_ms: 8000, body: { ok: 'held' } } }) } }, function (err, res) { heldStatus = err ? String(err) : res.code; if (--pending === 0) { finish(); } });",
      "}",
      "// Waits until the fixture has at least one call with this tag open, so the update lands while Bifrost is mid-call.",
      "function whenInFlight(tag, cb, attempt) {",
      "  pm.sendRequest({ url: UPSTREAM + '/__relay/inflight?tag=' + encodeURIComponent(tag), method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return failNow('reload under traffic: the fixture\\'s in-flight counter answers 200', err, res); }",
      "    if (res.json().inflight >= 1) { return cb(); }",
      "    if (attempt < 50) { setTimeout(function () { whenInFlight(tag, cb, attempt + 1); }, 50); return; }",
      "    pm.test('reload under traffic: a call tagged ' + tag + ' reached the fixture before the update', function () { pm.expect.fail(res.text()); });",
      "  });",
      "}",
      "api('GET', '/api/relays/' + NAME, undefined, function (err, res, cfg) {",
      "  if (err || res.code !== 200) { return failNow('reload under traffic: reading the relay answers 200', err, res); }",
      "  // A fresh body: the created relay's fields, the masked credential as returned, and the new fee.",
      "  var body = { name: NAME, description: 'Created and deleted by the relays-e2e harness', base_url: 'http://127.0.0.1:8783', credential: cfg.credential, usage: { cost_per_request: 0.006 }, routes: [{ method: 'POST', path: '/v1/**' }, { method: 'POST', path: '/v1/echo' }] };",
      "  fireHeld();",
      "  for (var i = 0; i < BATCH; i++) { fire(i); }",
      "  whenInFlight(HELD, function () { whenInFlight(RUN, function () {",
      "    api('PUT', '/api/relays/' + NAME, body, function (e2, r2) {",
      "      pm.test('reload under traffic: the update answered 200', function () { pm.expect(e2 ? String(e2) : r2.code, e2 ? '' : r2.text()).to.eql(200); });",
      "      // The held call spans the update; ordinary calls may all finish first if the update is slow.",
      "        pm.sendRequest({ url: UPSTREAM + '/__relay/inflight?tag=' + encodeURIComponent(HELD), method: 'GET' }, function (e4, r4) {",
      "          pm.test('reload under traffic: the held call was still open when the update answered', function () { pm.expect(e4 ? String(e4) : r4.code, e4 ? '' : r4.text()).to.eql(200); pm.expect(r4.json().inflight, r4.text()).to.eql(1); });",
      "          for (var j = BATCH; j < total; j++) { fire(j); }",
      "        });",
      "    });",
      "  }, 0); }, 0);",
      "});",
    ],
  }),
  item({
    name: "[EXPECT-204] delete the run-scoped relay",
    method: "DELETE",
    url: "{{baseUrl}}/api/relays/{{relayGapCrud}}",
    headers: { "Content-Type": "application/json" },
    helpers: true,
    test: [
      "expectStatus(204, 'delete');",
    ],
  }),
  item({
    name: "[EXPECT-404] a call to the deleted relay answers relay not found and reaches no upstream",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapCrud}}/v1/echo?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("g137"),
    ],
    helpers: true,
    test: [
      "expectStatus(404, 'deleted');",
      "pm.test('deleted: the message names the relay', function () { pm.expect(errMsg(), pm.response.text()).to.include('not found'); });",
      "neverRelayed('deleted');",
    ],
  }),
  item({
    name: "[EXPECT-404] reading the deleted relay answers not found",
    method: "GET",
    url: "{{baseUrl}}/api/relays/{{relayGapCrud}}",
    headers: { "Content-Type": "application/json" },
    helpers: true,
    test: [
      "expectStatus(404, 'read deleted');",
    ],
  }),
  item({
    name: "[EXPECT-404] deleting it again answers not found",
    method: "DELETE",
    url: "{{baseUrl}}/api/relays/{{relayGapCrud}}",
    headers: { "Content-Type": "application/json" },
    helpers: true,
    test: [
      "expectStatus(404, 'delete again');",
    ],
  }),
]);

export const validation = folder("Management API: every validation rule refuses a bad relay with 400",
  "Each case POSTs one relay that breaks exactly one rule of RelayConfig.ValidateEndpoint, Validate, RepeatedRoute or the job block, and asserts the 400 and the message that names the rule. The name is unique per run; a case whose relay is wrongly saved tries to delete it again and fails if that delete does not succeed, so a leaked relay is reported. Its cases come from a table in runners/lib/relay-harness.mjs.", [
  ...matrix("invalid"),
]);
