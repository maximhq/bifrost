// Relay harness cases: async jobs, charged once when they settle.
// build-relay-harness.mjs generates the collection from these; an item's name gets the " - relays-e2e" suffix.
import { folder, item, mint } from "../lib/relay-harness.mjs";

export const textractJobs = folder("Async jobs: a Textract-shaped job is charged once when it finishes, never per status check",
  "harness-relay-jobs mirrors AWS Textract on the local fixture: POST /v1/textract with X-Amz-Target Textract.StartDocumentAnalysis charges a $0.01 fee and starts a job (job.id_path JobId); no route takes Textract.Get*: the gateway recognizes the caller's own status check from the job's poll template and relays it free. The sweeper polls GetDocumentAnalysis every 2s (it ticks every 10s) until JobStatus is terminal, then writes one job row to Relay Logs priced at DocumentMetadata.Pages x $0.05 and charges it to the start call's budgets. The fixture's Scenario field picks the outcome: ok (3 pages), failed (no charge), throttle (one 400 ThrottlingException, then 2 pages). A run-scoped key with a $10 daily budget proves the charge reaches governance. /v1/rest/jobs returns a job id that climbs out of the poll path, which must not be polled.", [
  item({
    name: "setup: turn virtual_key_labels_enabled on, so the relay series below name the job's key",
    method: "PUT",
    url: "{{baseUrl}}/api/plugins/telemetry",
    headers: { "Content-Type": "application/json" },
    body: {
      "enabled": true,
      "config": {
        "virtual_key_labels_enabled": true
      }
    },
    test: [
      "pm.test('virtual_key_labels_enabled is stored as true: HTTP 200', function () {",
      "  pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200);",
      "  pm.expect(((pm.response.json() || {}).plugin || {}).config.virtual_key_labels_enabled, pm.response.text()).to.eql(true);",
      "});",
    ],
  }),
  item({
    name: "setup: create a run-scoped virtual key with a $10 daily budget, granted harness-relay-jobs",
    method: "POST",
    url: "{{baseUrl}}/api/governance/virtual-keys",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "harness-relay-jobs-{{$guid}}",
      "is_active": true,
      "relay_grants": [
        {
          "relay_name": "harness-relay-jobs"
        }
      ],
      "budgets": [
        {
          "max_limit": 10,
          "reset_duration": "1d"
        }
      ]
    },
    test: [
      "pm.test('jobs key created: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var vk = (pm.response.json() || {}).virtual_key || {};",
      "var vkValue = (vk.value && typeof vk.value === 'object') ? vk.value.value : vk.value;",
      "pm.test('jobs key: has an id and a value', function () { pm.expect(vk.id, 'key id').to.be.a('string').and.not.empty; pm.expect(typeof vkValue, 'key value type').to.eql('string'); pm.expect(vkValue.length, 'key value length').to.be.above(0); });",
      "pm.collectionVariables.set('relayJobsVkId', vk.id);",
      "pm.collectionVariables.set('relayJobsVkName', vk.name);",
      "pm.collectionVariables.set('relayJobsVkValue', vkValue);",
    ],
  }),
  item({
    name: "a start call is billed its fee and hands back the job id",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-jobs/v1/textract?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "{{relayJobsVkValue}}", "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Textract.StartDocumentAnalysis" },
    body: "{\"DocumentLocation\": {\"S3Object\": {\"Bucket\": \"docs\", \"Name\": \"invoice.pdf\"}}, \"Scenario\": \"ok\", \"ClientRequestToken\": \"{{relayReqId}}\"}",
    pre: [
      ...mint("1"),
    ],
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "// The Relay Logs row carries the caller's x-request-id as request_id and is written by the batching writer, so poll.",
      "function relayLog(check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?request_id=' + encodeURIComponent(ID) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for request ' + ID + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    var calls = logs.filter(function (l) { return l.kind !== 'job'; });",
      "    if (calls.length > 1) { return pm.test('one call row for request ' + ID, function () { pm.expect.fail(calls.length + ' call rows: ' + res.text()); }); }",
      "    if (calls.length) { return check(calls[0]); }",
      "    if (attempt < 20) { setTimeout(function () { relayLog(check, attempt + 1); }, 500); return; }",
      "    pm.test('Relay Logs row for request ' + ID + ' was written', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "// How many requests carrying this case's tag reached the local upstream fixture.",
      "function upstreamHits(cb) {",
      "  pm.sendRequest({ url: UPSTREAM + '/__relay/hits?tag=' + encodeURIComponent(ID), method: 'GET' }, function (err, res) {",
      "    var ok = !err && res && res.code === 200;",
      "    pm.test('the relay upstream fixture answers on ' + UPSTREAM, function () {",
      "      pm.expect(ok, 'start it with: node tests/e2e/api/runners/relay-upstream-fixture.mjs (' + (err ? String(err) : res.code) + ')').to.be.true;",
      "    });",
      "    cb(ok ? res.json().hits : -1);",
      "  });",
      "}",
      "// The body the upstream fixture echoed, parsed; {} when it was empty or not JSON.",
      "function sentBody() { var echo = pm.response.json(); try { return echo.body ? JSON.parse(echo.body) : {}; } catch (e) { return {}; } }",
      "pm.test('start ok: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var jobId = pm.response.json().JobId;",
      "pm.test('start ok: the upstream answered with a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayJobOk', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayJobOkStartLogId', row.id);",
      "  pm.test('start ok: the start call is one billed call carrying the route fee and the job id', function () {",
      "    var dump = JSON.stringify(row);",
      "    pm.expect(row.kind, dump).to.eql('call');",
      "    pm.expect(row.billable, dump).to.eql(true);",
      "    pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true;",
      "    pm.expect(row.job_id, dump).to.eql(jobId);",
      "    pm.expect(row.job_status, dump).to.eql('started');",
      "  });",
      "});",
    ],
  }),
  item({
    name: "a caller's own status check is relayed but not charged",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-jobs/v1/textract?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "{{relayJobsVkValue}}", "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Textract.GetDocumentAnalysis" },
    body: "{\"JobId\": \"{{relayJobOk}}\"}",
    pre: [
      ...mint("2"),
    ],
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "// The Relay Logs row carries the caller's x-request-id as request_id and is written by the batching writer, so poll.",
      "function relayLog(check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?request_id=' + encodeURIComponent(ID) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for request ' + ID + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    var calls = logs.filter(function (l) { return l.kind !== 'job'; });",
      "    if (calls.length > 1) { return pm.test('one call row for request ' + ID, function () { pm.expect.fail(calls.length + ' call rows: ' + res.text()); }); }",
      "    if (calls.length) { return check(calls[0]); }",
      "    if (attempt < 20) { setTimeout(function () { relayLog(check, attempt + 1); }, 500); return; }",
      "    pm.test('Relay Logs row for request ' + ID + ' was written', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "// How many requests carrying this case's tag reached the local upstream fixture.",
      "function upstreamHits(cb) {",
      "  pm.sendRequest({ url: UPSTREAM + '/__relay/hits?tag=' + encodeURIComponent(ID), method: 'GET' }, function (err, res) {",
      "    var ok = !err && res && res.code === 200;",
      "    pm.test('the relay upstream fixture answers on ' + UPSTREAM, function () {",
      "      pm.expect(ok, 'start it with: node tests/e2e/api/runners/relay-upstream-fixture.mjs (' + (err ? String(err) : res.code) + ')').to.be.true;",
      "    });",
      "    cb(ok ? res.json().hits : -1);",
      "  });",
      "}",
      "// The body the upstream fixture echoed, parsed; {} when it was empty or not JSON.",
      "function sentBody() { var echo = pm.response.json(); try { return echo.body ? JSON.parse(echo.body) : {}; } catch (e) { return {}; } }",
      "pm.test('status check: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "pm.test('status check: the upstream reports the job in progress or finished, as the sweeper may have polled it first', function () { pm.expect(['IN_PROGRESS', 'SUCCEEDED'], pm.response.text()).to.include(pm.response.json().JobStatus); });",
      "relayLog(function (row) {",
      "  pm.test('status check: not billable and free', function () {",
      "    var dump = JSON.stringify(row);",
      "    pm.expect(row.billable, dump).to.eql(false);",
      "    pm.expect(near(row.cost || 0, 0), dump).to.be.true;",
      "    pm.expect(row.route_path || '', 'no route of its own: the gateway recognized the status check. ' + dump).to.eql('');",
      "  });",
      "});",
    ],
  }),
  item({
    name: "setup: create a second run-scoped virtual key, also granted harness-relay-jobs",
    method: "POST",
    url: "{{baseUrl}}/api/governance/virtual-keys",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "harness-relay-jobs-other-{{$guid}}",
      "is_active": true,
      "relay_grants": [
        {
          "relay_name": "harness-relay-jobs"
        }
      ]
    },
    test: [
      "pm.test('second jobs key created: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var vk = (pm.response.json() || {}).virtual_key || {};",
      "var vkValue = (vk.value && typeof vk.value === 'object') ? vk.value.value : vk.value;",
      "pm.test('second jobs key: has an id and a value', function () { pm.expect(vk.id, 'key id').to.be.a('string').and.not.empty; pm.expect(typeof vkValue, 'key value type').to.eql('string'); });",
      "pm.collectionVariables.set('relayJobsOtherVkId', vk.id);",
      "pm.collectionVariables.set('relayJobsOtherVkValue', vkValue);",
    ],
  }),
  item({
    name: "[EXPECT-404] a status check from another key granted the same relay is answered not found and the upstream is never called",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-jobs/v1/textract?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "{{relayJobsOtherVkValue}}", "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Textract.GetDocumentAnalysis" },
    body: "{\"JobId\": \"{{relayJobOk}}\"}",
    pre: [
      ...mint("2-other"),
    ],
    test: [
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "pm.test('other key status check: HTTP 404', function () { pm.expect(pm.response.code, 'expected 404, got: ' + pm.response.code + ' ' + pm.response.text()).to.eql(404); });",
      "pm.test('other key status check: the reply says not found', function () { pm.expect(pm.response.text().toLowerCase(), pm.response.text()).to.include('not found'); });",
      "pm.sendRequest({ url: UPSTREAM + '/__relay/hits?tag=' + encodeURIComponent(ID), method: 'GET' }, function (err, res) {",
      "  pm.test('the relay upstream fixture answers on ' + UPSTREAM, function () { pm.expect(err ? String(err) : res.code, 'start it with: node tests/e2e/api/runners/relay-upstream-fixture.mjs').to.eql(200); });",
      "  if (err || res.code !== 200) { return; }",
      "  pm.test('other key status check: the upstream is never called', function () { pm.expect(res.json().hits, res.text()).to.eql(0); });",
      "});",
    ],
  }),
  item({
    name: "the job settles once at 3 pages x $0.05, charged to the start call's key",
    method: "GET",
    url: "{{baseUrl}}/health",
    headers: { "Content-Type": "application/json" },
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "function jobRows(jobId, check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?kinds=job&job_id=' + encodeURIComponent(jobId) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for request ' + ID + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    if (logs.length) { return check(logs); }",
      "    if (attempt < 45) { setTimeout(function () { jobRows(jobId, check, attempt + 1); }, 2000); return; }",
      "    pm.test('a settlement row for job ' + jobId + ' was written within 90s', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "var jobId = pm.collectionVariables.get('relayJobOk');",
      "jobRows(jobId, function (rows) {",
      "  pm.test('settled ok: one settlement row, priced once from the terminal status', function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    var row = rows[0];",
      "    pm.expect(row.kind, dump).to.eql('job');",
      "    pm.expect(row.job_status, dump).to.eql(\"SUCCEEDED\");",
      "    pm.expect(near(row.cost, 0.15), 'cost should be 0.15: ' + dump).to.be.true;",
      "    pm.expect(near(row.units, 3), 'units should be 3: ' + dump).to.be.true;",
      "    pm.expect(row.parent_log_id, 'the row points at its start call: ' + dump).to.eql(pm.collectionVariables.get('relayJobOkStartLogId'));",
      "    pm.expect(row.virtual_key_id, dump).to.eql(pm.collectionVariables.get('relayJobsVkId'));",
      "    pm.expect(row.job_debug && row.job_debug.polls >= 1, 'the row records the status checks sent: ' + dump).to.be.true;",
      "    pm.expect(row.job_debug.last_status, dump).to.eql(\"SUCCEEDED\");",
      "    pm.expect(row.job_debug.last_http_status, dump).to.eql(200);",
      "    pm.expect(row.job_debug.settled_at, dump).to.be.a('string').and.not.empty;",
      "    pm.expect(row.virtual_key_name, 'the start call\\'s names are copied: ' + dump).to.eql(pm.collectionVariables.get('relayJobsVkName'));",
      "  });",
      "});",
    ],
  }),
  item({
    name: "the settled job's charge reaches /metrics as relay cost, never as a relay call",
    method: "GET",
    url: "{{baseUrl}}/health",
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var VK = pm.collectionVariables.get('relayJobsVkId');",
      "function near(a, b) { return Math.abs(a - b) < 1e-9; }",
      "// The settlement's own series: this run's key, and no status code, since a settlement is no HTTP call.",
      "function settled(text, family) {",
      "  var sum = 0, found = false;",
      "  (text || '').split('\\n').forEach(function (l) {",
      "    if (l.indexOf(family + '{') !== 0) { return; }",
      "    if (l.indexOf('relay_name=\"harness-relay-jobs\"') === -1 || l.indexOf('virtual_key_id=\"' + VK + '\"') === -1 || l.indexOf('status_code=\"\"') === -1) { return; }",
      "    var parts = l.trim().split(' ');",
      "    sum += parseFloat(parts[parts.length - 1]);",
      "    found = true;",
      "  });",
      "  return { sum: sum, found: found };",
      "}",
      "function scrape(attempt) {",
      "  var spec = { url: BASE + '/metrics', token: pm.variables.get('setupToken') || 'bifrost-e2e-setup-token', match: 'relay_name=\"harness-relay-jobs\"' };",
      "  pm.sendRequest({ url: (pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783') + '/__relay/metrics', method: 'POST', header: { 'Content-Type': 'application/json' }, body: { mode: 'raw', raw: JSON.stringify(spec) } }, function (err, res) {",
      "    var out = (!err && res.code === 200) ? res.json() : {};",
      "    if (out.status !== 200) { return pm.test('GET /metrics answers 200', function () { pm.expect.fail(err ? String(err) : res.text()); }); }",
      "    var text = (out.lines || []).join('\\n');",
      "    var cost = settled(text, 'bifrost_relay_cost_total');",
      "    if (!near(cost.sum, 0.15) && attempt < 10) { setTimeout(function () { scrape(attempt + 1); }, 2000); return; }",
      "    pm.test('the settled job adds its $0.15 to bifrost_relay_cost_total for the start call\\'s key', function () {",
      "      pm.expect(near(cost.sum, 0.15), 'settlement cost on /metrics = ' + cost.sum + ' (found=' + cost.found + ')').to.be.true;",
      "    });",
      "    pm.test('the settlement counts no relay call: no duration, upstream or overhead sample', function () {",
      "      ['bifrost_relay_operation_duration_seconds_count', 'bifrost_relay_upstream_socket_duration_seconds_count', 'bifrost_relay_overhead_latency_microseconds_count'].forEach(function (family) {",
      "        pm.expect(settled(text, family).found, family + ' has a sample with no status code').to.be.false;",
      "      });",
      "    });",
      "  });",
      "}",
      "scrape(0);",
    ],
  }),
  item({
    name: "the key budget carries the start fee and the job charge, once each",
    method: "GET",
    url: "{{baseUrl}}/api/governance/virtual-keys/{{relayJobsVkId}}",
    headers: { "Content-Type": "application/json" },
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "function waitForKey(pred, cb, attempt) {",
      "  attempt = attempt || 0;",
      "  var id = pm.collectionVariables.get('relayJobsVkId');",
      "  pm.sendRequest({ url: BASE + '/api/governance/virtual-keys/' + encodeURIComponent(id), method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('virtual key ' + id + ' lookup answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var vk = res.json().virtual_key || {};",
      "    if (vk && pred(vk)) { return cb(vk, true); }",
      "    if (attempt < 20) { setTimeout(function () { waitForKey(pred, cb, attempt + 1); }, 500); return; }",
      "    cb(vk || {}, false);",
      "  });",
      "}",
      "function usage(vk) { return (vk.budgets || []).reduce(function (s, b) { return s + (b.current_usage || 0); }, 0); }",
      "waitForKey(function (vk) { return near(usage(vk), 0.16); }, function (vk, ok) {",
      "  pm.test('jobs key budget: $0.01 start fee + $0.15 job = $0.16, status checks add nothing', function () { pm.expect(ok, 'usage: ' + usage(vk) + ' ' + JSON.stringify(vk.budgets)).to.be.true; });",
      "});",
    ],
  }),
  item({
    name: "a retried start with the same ClientRequestToken is billed its fee but opens no second job",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-jobs/v1/textract?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "{{relayJobsVkValue}}", "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Textract.StartDocumentAnalysis" },
    body: "{\"DocumentLocation\": {}, \"Scenario\": \"ok\", \"ClientRequestToken\": \"{{relayReqId}}\"}",
    pre: [
      ...mint("3"),
    ],
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "// The Relay Logs row carries the caller's x-request-id as request_id and is written by the batching writer, so poll.",
      "function relayLog(check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?request_id=' + encodeURIComponent(ID) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for request ' + ID + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    var calls = logs.filter(function (l) { return l.kind !== 'job'; });",
      "    if (calls.length > 1) { return pm.test('one call row for request ' + ID, function () { pm.expect.fail(calls.length + ' call rows: ' + res.text()); }); }",
      "    if (calls.length) { return check(calls[0]); }",
      "    if (attempt < 20) { setTimeout(function () { relayLog(check, attempt + 1); }, 500); return; }",
      "    pm.test('Relay Logs row for request ' + ID + ' was written', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "// How many requests carrying this case's tag reached the local upstream fixture.",
      "function upstreamHits(cb) {",
      "  pm.sendRequest({ url: UPSTREAM + '/__relay/hits?tag=' + encodeURIComponent(ID), method: 'GET' }, function (err, res) {",
      "    var ok = !err && res && res.code === 200;",
      "    pm.test('the relay upstream fixture answers on ' + UPSTREAM, function () {",
      "      pm.expect(ok, 'start it with: node tests/e2e/api/runners/relay-upstream-fixture.mjs (' + (err ? String(err) : res.code) + ')').to.be.true;",
      "    });",
      "    cb(ok ? res.json().hits : -1);",
      "  });",
      "}",
      "// The body the upstream fixture echoed, parsed; {} when it was empty or not JSON.",
      "function sentBody() { var echo = pm.response.json(); try { return echo.body ? JSON.parse(echo.body) : {}; } catch (e) { return {}; } }",
      "pm.test('first start: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var first = pm.response.json().JobId;",
      "pm.collectionVariables.set('relayJobRetry', first);",
      "pm.collectionVariables.set('relayJobRetryToken', ID);",
      "pm.sendRequest({ url: BASE + '/relay/harness-relay-jobs/v1/textract', method: 'POST', header: { 'x-bf-vk': pm.collectionVariables.get('relayJobsVkValue'), 'X-Amz-Target': 'Textract.StartDocumentAnalysis', 'Content-Type': 'application/x-amz-json-1.1' }, body: { mode: 'raw', raw: JSON.stringify({ DocumentLocation: {}, Scenario: 'ok', ClientRequestToken: ID }) } }, function (err, res) {",
      "  pm.test('retried start: the upstream answers with the same job id', function () { pm.expect(!err && res.code, err ? String(err) : res.text()).to.eql(200); pm.expect(res.json().JobId).to.eql(first); });",
      "});",
      "relayLog(function (row) { pm.collectionVariables.set('relayJobRetryStartLogId', row.id); });",
    ],
  }),
  item({
    name: "the retried job still settles exactly once",
    method: "GET",
    url: "{{baseUrl}}/health",
    headers: { "Content-Type": "application/json" },
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "function jobRows(jobId, check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?kinds=job&job_id=' + encodeURIComponent(jobId) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for request ' + ID + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    if (logs.length) { return check(logs); }",
      "    if (attempt < 45) { setTimeout(function () { jobRows(jobId, check, attempt + 1); }, 2000); return; }",
      "    pm.test('a settlement row for job ' + jobId + ' was written within 90s', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "var jobId = pm.collectionVariables.get('relayJobRetry');",
      "jobRows(jobId, function (rows) {",
      "  pm.test('settled retry: one settlement row, priced once from the terminal status', function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    var row = rows[0];",
      "    pm.expect(row.kind, dump).to.eql('job');",
      "    pm.expect(row.job_status, dump).to.eql(\"SUCCEEDED\");",
      "    pm.expect(near(row.cost, 0.15), 'cost should be 0.15: ' + dump).to.be.true;",
      "    pm.expect(near(row.units, 3), 'units should be 3: ' + dump).to.be.true;",
      "    pm.expect(row.parent_log_id, 'the row points at its start call: ' + dump).to.eql(pm.collectionVariables.get('relayJobRetryStartLogId'));",
      "    pm.expect(row.virtual_key_id, dump).to.eql(pm.collectionVariables.get('relayJobsVkId'));",
      "    pm.expect(row.job_debug && row.job_debug.polls >= 1, 'the row records the status checks sent: ' + dump).to.be.true;",
      "    pm.expect(row.job_debug.last_status, dump).to.eql(\"SUCCEEDED\");",
      "    pm.expect(row.job_debug.last_http_status, dump).to.eql(200);",
      "    pm.expect(row.job_debug.settled_at, dump).to.be.a('string').and.not.empty;",
      "    pm.expect(row.virtual_key_name, 'the start call\\'s names are copied: ' + dump).to.eql(pm.collectionVariables.get('relayJobsVkName'));",
      "  });",
      "});",
    ],
  }),
  item({
    name: "a start retried after its job was charged opens no new job, so the job is not charged again",
    method: "GET",
    url: "{{baseUrl}}/health",
    headers: { "Content-Type": "application/json" },
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var jobId = pm.collectionVariables.get('relayJobRetry');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "// How many times the fixture was polled for the job, so a retry that restarts polling is caught even when it writes no second row.",
      "function fixturePolls(cb) { pm.sendRequest({ url: UPSTREAM + '/__relay/jobs?id=' + encodeURIComponent(jobId), method: 'GET' }, function (err, res) { if (err || res.code !== 200) { return pm.test('fixture job lookup answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); } cb(res.json().polls); }); }",
      "var token = pm.collectionVariables.get('relayJobRetryToken');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "function usage(vk) { return (vk.budgets || []).reduce(function (s, b) { return s + (b.current_usage || 0); }, 0); }",
      "// The row lands before the charge, so wait for the charge: 3 starts at $0.01 and 2 jobs at $0.15.",
      "function whenCharged(cb, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/governance/virtual-keys/' + encodeURIComponent(pm.collectionVariables.get('relayJobsVkId')), method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('jobs key lookup answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var vk = res.json().virtual_key || {};",
      "    if (near(usage(vk), 0.33)) { return setTimeout(cb, 2000); }",
      "    if (attempt < 40) { return setTimeout(function () { whenCharged(cb, attempt + 1); }, 500); }",
      "    pm.test('the retried job was charged before its start is retried again', function () { pm.expect.fail('usage: ' + usage(vk)); });",
      "  });",
      "}",
      "whenCharged(function () { fixturePolls(function (pollsBefore) {",
      "pm.sendRequest({ url: BASE + '/relay/harness-relay-jobs/v1/textract', method: 'POST', header: { 'x-bf-vk': pm.collectionVariables.get('relayJobsVkValue'), 'X-Amz-Target': 'Textract.StartDocumentAnalysis', 'Content-Type': 'application/x-amz-json-1.1' }, body: { mode: 'raw', raw: JSON.stringify({ DocumentLocation: {}, Scenario: 'ok', ClientRequestToken: token }) } }, function (err, res) {",
      "  pm.test('start after settlement: the upstream answers with the settled job id', function () { pm.expect(!err && res.code, err ? String(err) : res.text()).to.eql(200); pm.expect(res.json().JobId).to.eql(jobId); });",
      "  // Three sweeper ticks (10s each, 2s interval): a second job would have settled even if a tick or two skipped it.",
      "  setTimeout(function () {",
      "    pm.sendRequest({ url: BASE + '/api/relay-logs?kinds=job&job_id=' + encodeURIComponent(jobId) + '&limit=5', method: 'GET' }, function (err2, res2) {",
      "      pm.test('still one settlement row for the job', function () {",
      "        pm.expect(!err2 && res2.code, err2 ? String(err2) : res2.text()).to.eql(200);",
      "        var rows = res2.json().logs || [];",
      "        pm.expect(rows.length, JSON.stringify(rows)).to.eql(1);",
      "      });",
      "    });",
      "    fixturePolls(function (pollsAfter) { pm.test('the settled job is not polled again after the retry', function () { pm.expect(pollsAfter, 'polls before the retry: ' + pollsBefore).to.eql(pollsBefore); }); });",
      "    pm.sendRequest({ url: BASE + '/api/governance/virtual-keys/' + encodeURIComponent(pm.collectionVariables.get('relayJobsVkId')), method: 'GET' }, function (err3, res3) {",
      "      pm.test('the retry is charged only its $0.01 fee: $0.34 in all', function () { pm.expect(!err3 && res3.code, err3 ? String(err3) : res3.text()).to.eql(200); var vk = res3.json().virtual_key || {}; pm.expect(near(usage(vk), 0.34), 'usage: ' + usage(vk)).to.be.true; });",
      "    });",
      "  }, 35000);",
      "});",
      "}); });",
    ],
  }),
  item({
    name: "a job the upstream will fail is started like any other",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-jobs/v1/textract?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "{{relayJobsVkValue}}", "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Textract.StartDocumentAnalysis" },
    body: "{\"DocumentLocation\": {\"S3Object\": {\"Bucket\": \"docs\", \"Name\": \"invoice.pdf\"}}, \"Scenario\": \"failed\"}",
    pre: [
      ...mint("4"),
    ],
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "// The Relay Logs row carries the caller's x-request-id as request_id and is written by the batching writer, so poll.",
      "function relayLog(check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?request_id=' + encodeURIComponent(ID) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for request ' + ID + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    var calls = logs.filter(function (l) { return l.kind !== 'job'; });",
      "    if (calls.length > 1) { return pm.test('one call row for request ' + ID, function () { pm.expect.fail(calls.length + ' call rows: ' + res.text()); }); }",
      "    if (calls.length) { return check(calls[0]); }",
      "    if (attempt < 20) { setTimeout(function () { relayLog(check, attempt + 1); }, 500); return; }",
      "    pm.test('Relay Logs row for request ' + ID + ' was written', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "// How many requests carrying this case's tag reached the local upstream fixture.",
      "function upstreamHits(cb) {",
      "  pm.sendRequest({ url: UPSTREAM + '/__relay/hits?tag=' + encodeURIComponent(ID), method: 'GET' }, function (err, res) {",
      "    var ok = !err && res && res.code === 200;",
      "    pm.test('the relay upstream fixture answers on ' + UPSTREAM, function () {",
      "      pm.expect(ok, 'start it with: node tests/e2e/api/runners/relay-upstream-fixture.mjs (' + (err ? String(err) : res.code) + ')').to.be.true;",
      "    });",
      "    cb(ok ? res.json().hits : -1);",
      "  });",
      "}",
      "// The body the upstream fixture echoed, parsed; {} when it was empty or not JSON.",
      "function sentBody() { var echo = pm.response.json(); try { return echo.body ? JSON.parse(echo.body) : {}; } catch (e) { return {}; } }",
      "pm.test('start failed: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var jobId = pm.response.json().JobId;",
      "pm.test('start failed: the upstream answered with a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayJobFailed', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayJobFailedStartLogId', row.id);",
      "  pm.test('start failed: the start call is one billed call carrying the route fee and the job id', function () {",
      "    var dump = JSON.stringify(row);",
      "    pm.expect(row.kind, dump).to.eql('call');",
      "    pm.expect(row.billable, dump).to.eql(true);",
      "    pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true;",
      "    pm.expect(row.job_id, dump).to.eql(jobId);",
      "    pm.expect(row.job_status, dump).to.eql('started');",
      "  });",
      "});",
    ],
  }),
  item({
    name: "a failed job is recorded at no charge",
    method: "GET",
    url: "{{baseUrl}}/health",
    headers: { "Content-Type": "application/json" },
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "function jobRows(jobId, check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?kinds=job&job_id=' + encodeURIComponent(jobId) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for request ' + ID + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    if (logs.length) { return check(logs); }",
      "    if (attempt < 45) { setTimeout(function () { jobRows(jobId, check, attempt + 1); }, 2000); return; }",
      "    pm.test('a settlement row for job ' + jobId + ' was written within 90s', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "var jobId = pm.collectionVariables.get('relayJobFailed');",
      "jobRows(jobId, function (rows) {",
      "  pm.test('settled failed: one settlement row, priced once from the terminal status', function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    var row = rows[0];",
      "    pm.expect(row.kind, dump).to.eql('job');",
      "    pm.expect(row.job_status, dump).to.eql(\"FAILED\");",
      "    pm.expect(near(row.cost, 0), 'cost should be 0: ' + dump).to.be.true;",
      "    pm.expect(row.units == null, 'units: ' + dump).to.be.true;",
      "    pm.expect(row.parent_log_id, 'the row points at its start call: ' + dump).to.eql(pm.collectionVariables.get('relayJobFailedStartLogId'));",
      "    pm.expect(row.virtual_key_id, dump).to.eql(pm.collectionVariables.get('relayJobsVkId'));",
      "    pm.expect(row.job_debug && row.job_debug.polls >= 1, 'the row records the status checks sent: ' + dump).to.be.true;",
      "    pm.expect(row.job_debug.last_status, dump).to.eql(\"FAILED\");",
      "    pm.expect(row.job_debug.outcome, 'a failed job is a $0 settlement, not unpriced: ' + dump).to.eql(\"failed\");",
      "    pm.expect(row.job_debug.last_http_status, dump).to.eql(200);",
      "    pm.expect(row.job_debug.settled_at, dump).to.be.a('string').and.not.empty;",
      "    pm.expect(row.virtual_key_name, 'the start call\\'s names are copied: ' + dump).to.eql(pm.collectionVariables.get('relayJobsVkName'));",
      "  });",
      "});",
    ],
  }),
  item({
    name: "a job a caller finds finished is started like any other",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-jobs/v1/textract?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "{{relayJobsVkValue}}", "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Textract.StartDocumentAnalysis" },
    body: "{\"DocumentLocation\": {\"S3Object\": {\"Bucket\": \"docs\", \"Name\": \"invoice.pdf\"}}, \"Scenario\": \"instant\"}",
    pre: [
      ...mint("4"),
    ],
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "// The Relay Logs row carries the caller's x-request-id as request_id and is written by the batching writer, so poll.",
      "function relayLog(check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?request_id=' + encodeURIComponent(ID) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for request ' + ID + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    var calls = logs.filter(function (l) { return l.kind !== 'job'; });",
      "    if (calls.length > 1) { return pm.test('one call row for request ' + ID, function () { pm.expect.fail(calls.length + ' call rows: ' + res.text()); }); }",
      "    if (calls.length) { return check(calls[0]); }",
      "    if (attempt < 20) { setTimeout(function () { relayLog(check, attempt + 1); }, 500); return; }",
      "    pm.test('Relay Logs row for request ' + ID + ' was written', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "// How many requests carrying this case's tag reached the local upstream fixture.",
      "function upstreamHits(cb) {",
      "  pm.sendRequest({ url: UPSTREAM + '/__relay/hits?tag=' + encodeURIComponent(ID), method: 'GET' }, function (err, res) {",
      "    var ok = !err && res && res.code === 200;",
      "    pm.test('the relay upstream fixture answers on ' + UPSTREAM, function () {",
      "      pm.expect(ok, 'start it with: node tests/e2e/api/runners/relay-upstream-fixture.mjs (' + (err ? String(err) : res.code) + ')').to.be.true;",
      "    });",
      "    cb(ok ? res.json().hits : -1);",
      "  });",
      "}",
      "// The body the upstream fixture echoed, parsed; {} when it was empty or not JSON.",
      "function sentBody() { var echo = pm.response.json(); try { return echo.body ? JSON.parse(echo.body) : {}; } catch (e) { return {}; } }",
      "pm.test('start instant: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var jobId = pm.response.json().JobId;",
      "pm.test('start instant: the upstream answered with a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayJobInstant', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayJobInstantStartLogId', row.id);",
      "  pm.test('start instant: the start call is one billed call carrying the route fee and the job id', function () {",
      "    var dump = JSON.stringify(row);",
      "    pm.expect(row.kind, dump).to.eql('call');",
      "    pm.expect(row.billable, dump).to.eql(true);",
      "    pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true;",
      "    pm.expect(row.job_id, dump).to.eql(jobId);",
      "    pm.expect(row.job_status, dump).to.eql('started');",
      "  });",
      "});",
    ],
  }),
  item({
    name: "a caller's status check that finds the job finished settles it at once, as a video retrieve does",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-jobs/v1/textract?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "{{relayJobsVkValue}}", "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Textract.GetDocumentAnalysis" },
    body: "{\"JobId\": \"{{relayJobInstant}}\"}",
    pre: [
      ...mint("2"),
    ],
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "pm.test('instant status check: HTTP 200 reporting the job finished', function () {",
      "  pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200);",
      "  pm.expect(pm.response.json().JobStatus, pm.response.text()).to.eql('SUCCEEDED');",
      "});",
      "var jobId = pm.collectionVariables.get('relayJobInstant');",
      "// The status check settles the job before its reply returns; a few tries cover a slow log store.",
      "function jobRows(check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?kinds=job&job_id=' + encodeURIComponent(jobId) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for job ' + jobId + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    if (logs.length) { return check(logs); }",
      "    if (attempt < 10) { setTimeout(function () { jobRows(check, attempt + 1); }, 500); return; }",
      "    pm.test('the status check settled job ' + jobId + ' at once', function () { pm.expect.fail('no job row within 5s'); });",
      "  });",
      "}",
      "jobRows(function (rows) {",
      "  pm.test('the caller was told 1 page, yet the job is priced from Bifrost\\'s own poll at 4 pages', function () { pm.expect(pm.response.json().DocumentMetadata.Pages, pm.response.text()).to.eql(1); });",
      "  pm.test('one job row at 4 pages x $0.05, linked to its start call', function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    var row = rows[0];",
      "    pm.expect(row.job_status, dump).to.eql('SUCCEEDED');",
      "    pm.expect(near(row.cost, 0.2), 'cost should be 0.2: ' + dump).to.be.true;",
      "    pm.expect(row.parent_log_id, dump).to.eql(pm.collectionVariables.get('relayJobInstantStartLogId'));",
      "  });",
      "  // The caller's check triggers Bifrost's own poll at once, well before the job's 2s interval and the 10s tick.",
      "  var settledBy = rows[0].job_debug && rows[0].job_debug.settled_by_request_id;",
      "  pm.test('the caller\\'s status check settled the job, not Bifrost\\'s own schedule', function () { pm.expect(settledBy, 'settled_by_request_id is empty, so the caller path settled nothing: ' + JSON.stringify(rows)).to.be.a('string').and.not.empty; });",
      "  if (!settledBy) { return; }",
      "  // The settling request is this status check's own row, not the start call's.",
      "  (function callRow(attempt) {",
      "    pm.sendRequest({ url: BASE + '/api/relay-logs?kinds=call&request_id=' + encodeURIComponent(pm.variables.get('relayReqId')) + '&limit=5', method: 'GET' }, function (err, res) {",
      "      if (err || res.code !== 200) { return pm.test('Relay Logs lookup for the status check answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "      var calls = res.json().logs || [];",
      "      if (!calls.length && attempt < 10) { return setTimeout(function () { callRow(attempt + 1); }, 500); }",
      "      pm.test('settled by this status check\\'s own Relay Logs row', function () {",
      "        pm.expect(calls.length, res.text()).to.eql(1);",
      "        pm.expect(settledBy, res.text()).to.eql(calls[0].id);",
      "        pm.expect(calls[0].billable, 'the terminal status check is not billable: ' + res.text()).to.eql(false);",
      "        pm.expect(calls[0].cost || 0, 'and carries no charge: ' + res.text()).to.eql(0);",
      "      });",
      "    });",
      "  })(0);",
      "});",
    ],
  }),
  item({
    name: "a job whose reply lacks its usage is started like any other",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-jobs/v1/textract?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "{{relayJobsVkValue}}", "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Textract.StartDocumentAnalysis" },
    body: "{\"DocumentLocation\": {\"S3Object\": {\"Bucket\": \"docs\", \"Name\": \"invoice.pdf\"}}, \"Scenario\": \"nousage\"}",
    pre: [
      ...mint("4"),
    ],
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "// The Relay Logs row carries the caller's x-request-id as request_id and is written by the batching writer, so poll.",
      "function relayLog(check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?request_id=' + encodeURIComponent(ID) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for request ' + ID + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    var calls = logs.filter(function (l) { return l.kind !== 'job'; });",
      "    if (calls.length > 1) { return pm.test('one call row for request ' + ID, function () { pm.expect.fail(calls.length + ' call rows: ' + res.text()); }); }",
      "    if (calls.length) { return check(calls[0]); }",
      "    if (attempt < 20) { setTimeout(function () { relayLog(check, attempt + 1); }, 500); return; }",
      "    pm.test('Relay Logs row for request ' + ID + ' was written', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "// How many requests carrying this case's tag reached the local upstream fixture.",
      "function upstreamHits(cb) {",
      "  pm.sendRequest({ url: UPSTREAM + '/__relay/hits?tag=' + encodeURIComponent(ID), method: 'GET' }, function (err, res) {",
      "    var ok = !err && res && res.code === 200;",
      "    pm.test('the relay upstream fixture answers on ' + UPSTREAM, function () {",
      "      pm.expect(ok, 'start it with: node tests/e2e/api/runners/relay-upstream-fixture.mjs (' + (err ? String(err) : res.code) + ')').to.be.true;",
      "    });",
      "    cb(ok ? res.json().hits : -1);",
      "  });",
      "}",
      "// The body the upstream fixture echoed, parsed; {} when it was empty or not JSON.",
      "function sentBody() { var echo = pm.response.json(); try { return echo.body ? JSON.parse(echo.body) : {}; } catch (e) { return {}; } }",
      "pm.test('start no usage: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var jobId = pm.response.json().JobId;",
      "pm.test('start no usage: the upstream answered with a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayJobNoUsage', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayJobNoUsageStartLogId', row.id);",
      "  pm.test('start no usage: the start call is one billed call carrying the route fee and the job id', function () {",
      "    var dump = JSON.stringify(row);",
      "    pm.expect(row.kind, dump).to.eql('call');",
      "    pm.expect(row.billable, dump).to.eql(true);",
      "    pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true;",
      "    pm.expect(row.job_id, dump).to.eql(jobId);",
      "    pm.expect(row.job_status, dump).to.eql('started');",
      "  });",
      "});",
    ],
  }),
  item({
    name: "a job whose reply lacks its usage gets a job row with a blank cost",
    method: "GET",
    url: "{{baseUrl}}/health",
    headers: { "Content-Type": "application/json" },
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "function jobRows(jobId, check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?kinds=job&job_id=' + encodeURIComponent(jobId) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for request ' + ID + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    if (logs.length) { return check(logs); }",
      "    if (attempt < 45) { setTimeout(function () { jobRows(jobId, check, attempt + 1); }, 2000); return; }",
      "    pm.test('a settlement row for job ' + jobId + ' was written within 90s', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "var jobId = pm.collectionVariables.get('relayJobNoUsage');",
      "jobRows(jobId, function (rows) {",
      "  pm.test('settled no usage: one settlement row, priced once from the terminal status', function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    var row = rows[0];",
      "    pm.expect(row.kind, dump).to.eql('job');",
      "    pm.expect(row.job_status, dump).to.eql(\"SUCCEEDED\");",
      "    pm.expect(row.cost == null, 'cost should be blank, not $0: ' + dump).to.be.true;",
      "    pm.expect(row.units == null, 'units: ' + dump).to.be.true;",
      "    pm.expect(row.parent_log_id, 'the row points at its start call: ' + dump).to.eql(pm.collectionVariables.get('relayJobNoUsageStartLogId'));",
      "    pm.expect(row.virtual_key_id, dump).to.eql(pm.collectionVariables.get('relayJobsVkId'));",
      "    pm.expect(row.job_debug && row.job_debug.polls >= 1, 'the row records the status checks sent: ' + dump).to.be.true;",
      "    pm.expect(row.job_debug.last_status, dump).to.eql(\"SUCCEEDED\");",
      "    pm.expect(row.job_debug.outcome, 'the upstream said SUCCEEDED but the reply had no usage, so the job is unpriced: ' + dump).to.eql(\"unpriced\");",
      "    pm.expect(row.job_debug.last_http_status, dump).to.eql(200);",
      "    pm.expect(row.job_debug.settled_at, dump).to.be.a('string').and.not.empty;",
      "    pm.expect(row.virtual_key_name, 'the start call\\'s names are copied: ' + dump).to.eql(pm.collectionVariables.get('relayJobsVkName'));",
      "  });",
      "});",
    ],
  }),
  item({
    name: "a job whose first status check is throttled is started",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-jobs/v1/textract?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "{{relayJobsVkValue}}", "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Textract.StartDocumentAnalysis" },
    body: "{\"DocumentLocation\": {\"S3Object\": {\"Bucket\": \"docs\", \"Name\": \"invoice.pdf\"}}, \"Scenario\": \"throttle\"}",
    pre: [
      ...mint("5"),
    ],
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "// The Relay Logs row carries the caller's x-request-id as request_id and is written by the batching writer, so poll.",
      "function relayLog(check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?request_id=' + encodeURIComponent(ID) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for request ' + ID + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    var calls = logs.filter(function (l) { return l.kind !== 'job'; });",
      "    if (calls.length > 1) { return pm.test('one call row for request ' + ID, function () { pm.expect.fail(calls.length + ' call rows: ' + res.text()); }); }",
      "    if (calls.length) { return check(calls[0]); }",
      "    if (attempt < 20) { setTimeout(function () { relayLog(check, attempt + 1); }, 500); return; }",
      "    pm.test('Relay Logs row for request ' + ID + ' was written', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "// How many requests carrying this case's tag reached the local upstream fixture.",
      "function upstreamHits(cb) {",
      "  pm.sendRequest({ url: UPSTREAM + '/__relay/hits?tag=' + encodeURIComponent(ID), method: 'GET' }, function (err, res) {",
      "    var ok = !err && res && res.code === 200;",
      "    pm.test('the relay upstream fixture answers on ' + UPSTREAM, function () {",
      "      pm.expect(ok, 'start it with: node tests/e2e/api/runners/relay-upstream-fixture.mjs (' + (err ? String(err) : res.code) + ')').to.be.true;",
      "    });",
      "    cb(ok ? res.json().hits : -1);",
      "  });",
      "}",
      "// The body the upstream fixture echoed, parsed; {} when it was empty or not JSON.",
      "function sentBody() { var echo = pm.response.json(); try { return echo.body ? JSON.parse(echo.body) : {}; } catch (e) { return {}; } }",
      "pm.test('start throttle: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var jobId = pm.response.json().JobId;",
      "pm.test('start throttle: the upstream answered with a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayJobThrottle', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayJobThrottleStartLogId', row.id);",
      "  pm.test('start throttle: the start call is one billed call carrying the route fee and the job id', function () {",
      "    var dump = JSON.stringify(row);",
      "    pm.expect(row.kind, dump).to.eql('call');",
      "    pm.expect(row.billable, dump).to.eql(true);",
      "    pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true;",
      "    pm.expect(row.job_id, dump).to.eql(jobId);",
      "    pm.expect(row.job_status, dump).to.eql('started');",
      "  });",
      "});",
    ],
  }),
  item({
    name: "a throttled status check (AWS answers 400) is retried and the job still settles at 2 pages",
    method: "GET",
    url: "{{baseUrl}}/health",
    headers: { "Content-Type": "application/json" },
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "function jobRows(jobId, check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?kinds=job&job_id=' + encodeURIComponent(jobId) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for request ' + ID + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    if (logs.length) { return check(logs); }",
      "    if (attempt < 45) { setTimeout(function () { jobRows(jobId, check, attempt + 1); }, 2000); return; }",
      "    pm.test('a settlement row for job ' + jobId + ' was written within 90s', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "var jobId = pm.collectionVariables.get('relayJobThrottle');",
      "jobRows(jobId, function (rows) {",
      "  pm.test('settled throttle: one settlement row, priced once from the terminal status', function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    var row = rows[0];",
      "    pm.expect(row.kind, dump).to.eql('job');",
      "    pm.expect(row.job_status, dump).to.eql(\"SUCCEEDED\");",
      "    pm.expect(near(row.cost, 0.1), 'cost should be 0.1: ' + dump).to.be.true;",
      "    pm.expect(near(row.units, 2), 'units should be 2: ' + dump).to.be.true;",
      "    pm.expect(row.parent_log_id, 'the row points at its start call: ' + dump).to.eql(pm.collectionVariables.get('relayJobThrottleStartLogId'));",
      "    pm.expect(row.virtual_key_id, dump).to.eql(pm.collectionVariables.get('relayJobsVkId'));",
      "    pm.expect(row.job_debug && row.job_debug.polls >= 2, 'the throttled poll and the one that settled are both counted: ' + dump).to.be.true;",
      "    pm.expect(row.job_debug.last_status, dump).to.eql(\"SUCCEEDED\");",
      "    pm.expect(row.job_debug.last_http_status, dump).to.eql(200);",
      "    pm.expect(row.job_debug.settled_at, dump).to.be.a('string').and.not.empty;",
      "    pm.expect(row.virtual_key_name, 'the start call\\'s names are copied: ' + dump).to.eql(pm.collectionVariables.get('relayJobsVkName'));",
      "  });",
      "});",
    ],
  }),
  item({
    name: "a job id that would climb out of the poll path is not recorded, so it is never polled",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-jobs/v1/rest/jobs?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "{{relayJobsVkValue}}", "Content-Type": "application/json" },
    body: "{\"id\": \"../../../__relay/escaped\"}",
    pre: [
      ...mint("6"),
      "// The fixture may be reused across runs, so this case compares against the count before its job.",
      "pm.sendRequest({ url: (pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783') + '/__relay/escaped', method: 'GET' }, function (err, res) {",
      "  pm.test('unsafe id: the escaped counter baseline answers 200', function () { pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(200); });",
      "  pm.collectionVariables.set('relayEscapedBefore', !err && res.code === 200 ? String(res.json().hits) : '');",
      "});",
    ],
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "// The Relay Logs row carries the caller's x-request-id as request_id and is written by the batching writer, so poll.",
      "function relayLog(check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?request_id=' + encodeURIComponent(ID) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for request ' + ID + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    var calls = logs.filter(function (l) { return l.kind !== 'job'; });",
      "    if (calls.length > 1) { return pm.test('one call row for request ' + ID, function () { pm.expect.fail(calls.length + ' call rows: ' + res.text()); }); }",
      "    if (calls.length) { return check(calls[0]); }",
      "    if (attempt < 20) { setTimeout(function () { relayLog(check, attempt + 1); }, 500); return; }",
      "    pm.test('Relay Logs row for request ' + ID + ' was written', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "// How many requests carrying this case's tag reached the local upstream fixture.",
      "function upstreamHits(cb) {",
      "  pm.sendRequest({ url: UPSTREAM + '/__relay/hits?tag=' + encodeURIComponent(ID), method: 'GET' }, function (err, res) {",
      "    var ok = !err && res && res.code === 200;",
      "    pm.test('the relay upstream fixture answers on ' + UPSTREAM, function () {",
      "      pm.expect(ok, 'start it with: node tests/e2e/api/runners/relay-upstream-fixture.mjs (' + (err ? String(err) : res.code) + ')').to.be.true;",
      "    });",
      "    cb(ok ? res.json().hits : -1);",
      "  });",
      "}",
      "// The body the upstream fixture echoed, parsed; {} when it was empty or not JSON.",
      "function sentBody() { var echo = pm.response.json(); try { return echo.body ? JSON.parse(echo.body) : {}; } catch (e) { return {}; } }",
      "pm.test('unsafe id: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "pm.test('unsafe id: the start reply carries the unsafe id the fixture was asked for', function () { var asked = JSON.parse(pm.request.body.raw).id; pm.expect(asked, 'request body id').to.be.a('string'); pm.expect(pm.response.json().id, pm.response.text()).to.eql(asked); });",
      "relayLog(function (row) {",
      "  pm.test('unsafe id: the call is billed its fee with no job attached', function () {",
      "    var dump = JSON.stringify(row);",
      "    pm.expect(near(row.cost, 0.01), dump).to.be.true;",
      "    pm.expect(row.job_id == null, 'job_id: ' + dump).to.be.true;",
      "  });",
      "  setTimeout(function () {",
      "    pm.sendRequest({ url: UPSTREAM + '/__relay/escaped', method: 'GET' }, function (err, res) {",
      "      pm.test('unsafe id: nothing reached a path outside /v1/rest/jobs/ after two poll intervals', function () { var before = pm.collectionVariables.get('relayEscapedBefore'); pm.expect(err ? String(err) : res.code, 'escaped counter lookup: ' + (err ? String(err) : res.text())).to.eql(200); pm.expect(before, 'escaped counter read before the job').to.match(/^[0-9]+$/); pm.expect(res.json().hits, res.text()).to.eql(Number(before)); });",
      "    });",
      "  }, 12000);",
      "});",
    ],
  }),
  item({
    name: "a job id that climbs out through ;param dot segments (..;x) is not recorded, so it is never polled",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-jobs/v1/rest/jobs?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "{{relayJobsVkValue}}", "Content-Type": "application/json" },
    body: "{\"id\": \"..;x/..;y/__relay/escaped\"}",
    pre: [
      ...mint("6"),
      "// The fixture may be reused across runs, so this case compares against the count before its job.",
      "pm.sendRequest({ url: (pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783') + '/__relay/escaped', method: 'GET' }, function (err, res) {",
      "  pm.test(';param id: the escaped counter baseline answers 200', function () { pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(200); });",
      "  pm.collectionVariables.set('relayEscapedBefore', !err && res.code === 200 ? String(res.json().hits) : '');",
      "});",
    ],
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "var ID = pm.variables.get('relayReqId');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "// The Relay Logs row carries the caller's x-request-id as request_id and is written by the batching writer, so poll.",
      "function relayLog(check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?request_id=' + encodeURIComponent(ID) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('Relay Logs lookup for request ' + ID + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    var calls = logs.filter(function (l) { return l.kind !== 'job'; });",
      "    if (calls.length > 1) { return pm.test('one call row for request ' + ID, function () { pm.expect.fail(calls.length + ' call rows: ' + res.text()); }); }",
      "    if (calls.length) { return check(calls[0]); }",
      "    if (attempt < 20) { setTimeout(function () { relayLog(check, attempt + 1); }, 500); return; }",
      "    pm.test('Relay Logs row for request ' + ID + ' was written', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "// How many requests carrying this case's tag reached the local upstream fixture.",
      "function upstreamHits(cb) {",
      "  pm.sendRequest({ url: UPSTREAM + '/__relay/hits?tag=' + encodeURIComponent(ID), method: 'GET' }, function (err, res) {",
      "    var ok = !err && res && res.code === 200;",
      "    pm.test('the relay upstream fixture answers on ' + UPSTREAM, function () {",
      "      pm.expect(ok, 'start it with: node tests/e2e/api/runners/relay-upstream-fixture.mjs (' + (err ? String(err) : res.code) + ')').to.be.true;",
      "    });",
      "    cb(ok ? res.json().hits : -1);",
      "  });",
      "}",
      "// The body the upstream fixture echoed, parsed; {} when it was empty or not JSON.",
      "function sentBody() { var echo = pm.response.json(); try { return echo.body ? JSON.parse(echo.body) : {}; } catch (e) { return {}; } }",
      "pm.test(';param id: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "pm.test(';param id: the start reply carries the unsafe id the fixture was asked for', function () { var asked = JSON.parse(pm.request.body.raw).id; pm.expect(asked, 'request body id').to.be.a('string'); pm.expect(pm.response.json().id, pm.response.text()).to.eql(asked); });",
      "relayLog(function (row) {",
      "  pm.test(';param id: the call is billed its fee with no job attached', function () {",
      "    var dump = JSON.stringify(row);",
      "    pm.expect(near(row.cost, 0.01), dump).to.be.true;",
      "    pm.expect(row.job_id == null, 'job_id: ' + dump).to.be.true;",
      "  });",
      "  setTimeout(function () {",
      "    pm.sendRequest({ url: UPSTREAM + '/__relay/escaped', method: 'GET' }, function (err, res) {",
      "      pm.test(';param id: nothing reached a path outside /v1/rest/jobs/ after two poll intervals', function () { var before = pm.collectionVariables.get('relayEscapedBefore'); pm.expect(err ? String(err) : res.code, 'escaped counter lookup: ' + (err ? String(err) : res.text())).to.eql(200); pm.expect(before, 'escaped counter read before the job').to.match(/^[0-9]+$/); pm.expect(res.json().hits, res.text()).to.eql(Number(before)); });",
      "    });",
      "  }, 12000);",
      "});",
    ],
  }),
  item({
    name: "[EXPECT-400] a job that polls with a credential header is refused at save time",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayJobsBadCredential}}",
      "base_url": "http://127.0.0.1:8783",
      "auth": {
        "type": "none"
      },
      "routes": [
        {
          "method": "POST",
          "path": "/start",
          "job": {
            "id_path": "id",
            "poll": {
              "method": "GET",
              "path": "/jobs/{{job.id}}",
              "headers": {
                "Authorization": "Bearer sk-live"
              }
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ]
          }
        }
      ]
    },
    pre: [
      "pm.collectionVariables.set('relayJobsBadCredential', 'harness-relay-jobs-poll-credential-' + Date.now());",
    ],
    test: [
      "pm.test('poll credential: HTTP 400', function () { pm.expect(pm.response.code, 'expected 400, got: ' + pm.response.text()).to.eql(400); });",
      "pm.test('poll credential: the error names the header', function () { pm.expect(pm.response.text()).to.include('Authorization'); });",
      "if (pm.response.code === 201) { var created = pm.collectionVariables.get('relayJobsBadCredential'); pm.sendRequest({ url: pm.variables.get('baseUrl') + '/api/relays/' + encodeURIComponent(created), method: 'DELETE' }, function (err, res) { pm.test('cleanup: the relay ' + created + ' that should not exist is deleted', function () { pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(204); }); }); }",
    ],
  }),
  item({
    name: "[EXPECT-400] a job whose status check names no job is refused at save time",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayJobsBadNoId}}",
      "base_url": "http://127.0.0.1:8783",
      "auth": {
        "type": "none"
      },
      "routes": [
        {
          "method": "POST",
          "path": "/start",
          "job": {
            "id_path": "id",
            "poll": {
              "method": "GET",
              "path": "/jobs/latest"
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ]
          }
        }
      ]
    },
    pre: [
      "pm.collectionVariables.set('relayJobsBadNoId', 'harness-relay-jobs-poll-no-id-' + Date.now());",
    ],
    test: [
      "pm.test('poll without job id: HTTP 400', function () { pm.expect(pm.response.code, 'expected 400, got: ' + pm.response.text()).to.eql(400); });",
      "pm.test('poll without job id: the error names the placeholder', function () { pm.expect(pm.response.text()).to.include('{{job.id}}'); });",
      "if (pm.response.code === 201) { var created = pm.collectionVariables.get('relayJobsBadNoId'); pm.sendRequest({ url: pm.variables.get('baseUrl') + '/api/relays/' + encodeURIComponent(created), method: 'DELETE' }, function (err, res) { pm.test('cleanup: the relay ' + created + ' that should not exist is deleted', function () { pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(204); }); }); }",
    ],
  }),
  item({
    name: "[EXPECT-400] a job that polls with a credential in the query is refused at save time",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayJobsBadQuery}}",
      "base_url": "http://127.0.0.1:8783",
      "auth": {
        "type": "none"
      },
      "routes": [
        {
          "method": "POST",
          "path": "/start",
          "job": {
            "id_path": "id",
            "poll": {
              "method": "GET",
              "path": "/jobs/{{job.id}}?api_key=sk-live"
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ]
          }
        }
      ]
    },
    pre: [
      "pm.collectionVariables.set('relayJobsBadQuery', 'harness-relay-jobs-poll-query-credential-' + Date.now());",
    ],
    test: [
      "pm.test('poll query credential: HTTP 400', function () { pm.expect(pm.response.code, 'expected 400, got: ' + pm.response.text()).to.eql(400); });",
      "pm.test('poll query credential: the error names the parameter', function () { pm.expect(pm.response.text()).to.include('api_key'); });",
      "if (pm.response.code === 201) { var created = pm.collectionVariables.get('relayJobsBadQuery'); pm.sendRequest({ url: pm.variables.get('baseUrl') + '/api/relays/' + encodeURIComponent(created), method: 'DELETE' }, function (err, res) { pm.test('cleanup: the relay ' + created + ' that should not exist is deleted', function () { pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(204); }); }); }",
    ],
  }),
  item({
    name: "[EXPECT-400] a job with a blank status is refused at save time",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayJobsBadStatus}}",
      "base_url": "http://127.0.0.1:8783",
      "auth": {
        "type": "none"
      },
      "routes": [
        {
          "method": "POST",
          "path": "/start",
          "job": {
            "id_path": "id",
            "poll": {
              "method": "GET",
              "path": "/jobs/{{job.id}}"
            },
            "status_path": "status",
            "succeeded": [
              ""
            ]
          }
        }
      ]
    },
    pre: [
      "pm.collectionVariables.set('relayJobsBadStatus', 'harness-relay-jobs-blank-status-' + Date.now());",
    ],
    test: [
      "pm.test('blank status: HTTP 400', function () { pm.expect(pm.response.code, 'expected 400, got: ' + pm.response.text()).to.eql(400); });",
      "pm.test('blank status: the refusal names the blank status', function () { pm.expect(pm.response.text()).to.include('must be non-empty with no surrounding spaces'); });",
      "if (pm.response.code === 201) { var created = pm.collectionVariables.get('relayJobsBadStatus'); pm.sendRequest({ url: pm.variables.get('baseUrl') + '/api/relays/' + encodeURIComponent(created), method: 'DELETE' }, function (err, res) { pm.test('cleanup: the relay ' + created + ' that should not exist is deleted', function () { pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(204); }); }); }",
    ],
  }),
  item({
    name: "cleanup: delete the run-scoped jobs key",
    method: "DELETE",
    url: "{{baseUrl}}/api/governance/virtual-keys/{{relayJobsVkId}}",
    headers: { "Content-Type": "application/json" },
    test: [
      "pm.test('cleanup: HTTP 200 or 204', function () { pm.expect([200, 204], 'got: ' + pm.response.code + ' ' + pm.response.text()).to.include(pm.response.code); });",
    ],
  }),
  item({
    name: "cleanup: turn virtual_key_labels_enabled back off, as the gateway started",
    method: "PUT",
    url: "{{baseUrl}}/api/plugins/telemetry",
    headers: { "Content-Type": "application/json" },
    body: {
      "enabled": true,
      "config": {
        "virtual_key_labels_enabled": false
      }
    },
    test: [
      "pm.test('virtual_key_labels_enabled is stored as false: HTTP 200', function () {",
      "  pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200);",
      "  pm.expect(((pm.response.json() || {}).plugin || {}).config.virtual_key_labels_enabled, pm.response.text()).to.eql(false);",
      "});",
    ],
  }),
  item({
    name: "cleanup: delete the second run-scoped jobs key",
    method: "DELETE",
    url: "{{baseUrl}}/api/governance/virtual-keys/{{relayJobsOtherVkId}}",
    headers: { "Content-Type": "application/json" },
    pre: [
      "if (!pm.collectionVariables.get('relayJobsOtherVkId')) { pm.execution.skipRequest(); }",
    ],
    test: [
      "pm.test('cleanup second key: HTTP 200 or 204', function () { pm.expect([200, 204], 'got: ' + pm.response.code + ' ' + pm.response.text()).to.include(pm.response.code); });",
      "if (pm.response.code === 200 || pm.response.code === 204) { pm.collectionVariables.unset('relayJobsOtherVkId'); pm.collectionVariables.unset('relayJobsOtherVkValue'); }",
    ],
  }),
]);

export const jobEdgeCases = folder("Async jobs: untracked starts, start routes edited mid-job, relays deleted mid-job",
  "A job route whose reply names no job id is billed its fee and its row says the job was untracked. A job is filed under its status check, so editing the start route (header matcher and fee) while it runs keeps the caller's status check free and a start retried with the same ClientRequestToken opens no second job. A job whose relay is deleted ends unpriced with relay_job_relay_deleted once its timeout passes. Both run-scoped relays use the fixture's Textract-shaped /v1/textract.", [
  item({
    name: "a job route reply with no job id is billed its fee and its row says the job was untracked",
    method: "POST",
    url: "{{baseUrl}}/relay/harness-relay-jobs/v1/rest/jobs?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-bf-vk": "sk-bf-harness-relay-all", "Content-Type": "application/json" },
    body: {},
    pre: [
      ...mint("u1"),
    ],
    helpers: true,
    test: [
      "pm.test('untracked: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "relayLog(function (row) {",
      "  pm.test('untracked: only the fee, and the row says why no job was tracked', function () {",
      "    var dump = JSON.stringify(row);",
      "    pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true;",
      "    pm.expect(row.job_id == null, 'job_id: ' + dump).to.be.true;",
      "    pm.expect(row.job_status, dump).to.eql('untracked');",
      "    pm.expect((row.job_debug || {}).outcome, dump).to.eql('untracked');",
      "    pm.expect((row.job_debug || {}).last_error, dump).to.eql('the reply has no job id at id');",
      "  });",
      "});",
    ],
  }),
  item({
    name: "[EXPECT-201] setup: create a run-scoped jobs relay to edit mid-job",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayJobsEditName}}",
      "description": "Created and deleted by the relays-e2e harness",
      "base_url": "http://127.0.0.1:8783",
      "auth": {
        "type": "bearer"
      },
      "credential": {
        "value": "sk-harness-relay-jobs-run"
      },
      "routes": [
        {
          "method": "POST",
          "path": "/v1/textract",
          "headers": {
            "X-Amz-Target": "Textract.StartDocumentAnalysis"
          },
          "usage": {
            "cost_per_request": 0.01
          },
          "job": {
            "id_path": "JobId",
            "poll": {
              "method": "POST",
              "path": "/v1/textract",
              "headers": {
                "X-Amz-Target": "Textract.GetDocumentAnalysis"
              },
              "body": "{\"JobId\":\"{{job.id}}\"}",
              "content_type": "application/x-amz-json-1.1"
            },
            "status_path": "JobStatus",
            "succeeded": [
              "SUCCEEDED"
            ],
            "failed": [
              "FAILED"
            ],
            "interval_seconds": 2,
            "timeout_seconds": 300,
            "usage": {
              "units_path": "DocumentMetadata.Pages",
              "cost_per_unit": 0.05
            }
          }
        }
      ]
    },
    pre: [
      "pm.collectionVariables.set('relayJobsEditName', 'harness-relay-jobs-edit-' + Date.now());",
    ],
    test: [
      "pm.test('create: HTTP 201', function () { pm.expect(pm.response.code, 'expected 201, got: ' + pm.response.text()).to.eql(201); });",
    ],
  }),
  item({
    name: "edited relay: a start call opens a job",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayJobsEditName}}/v1/textract?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Textract.StartDocumentAnalysis" },
    body: "{\"DocumentLocation\": {}, \"Scenario\": \"ok\", \"ClientRequestToken\": \"{{relayReqId}}\"}",
    pre: [
      ...mint("e1"),
    ],
    helpers: true,
    test: [
      "pm.test('edit start: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var jobId = (pm.response.json() || {}).JobId;",
      "pm.test('edit start: the upstream answered with a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayJobEdit', jobId);",
      "pm.collectionVariables.set('relayJobEditToken', ID);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayJobEditStartLogId', row.id);",
      "  pm.test('edit start: billed the fee and the job started', function () { var dump = JSON.stringify(row); pm.expect(near(row.cost, 0.01), dump).to.be.true; pm.expect(row.job_id, dump).to.eql(jobId); pm.expect(row.job_status, dump).to.eql('started'); });",
      "});",
    ],
  }),
  item({
    name: "edited relay: the start route's header matcher and fee are edited while the job runs",
    method: "PUT",
    url: "{{baseUrl}}/api/relays/{{relayJobsEditName}}",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayJobsEditName}}",
      "description": "Created and deleted by the relays-e2e harness",
      "base_url": "http://127.0.0.1:8783",
      "auth": {
        "type": "bearer"
      },
      "credential": {
        "value": "sk-harness-relay-jobs-run"
      },
      "routes": [
        {
          "method": "POST",
          "path": "/v1/textract",
          "headers": {
            "X-Amz-Target": "Textract.Start*"
          },
          "usage": {
            "cost_per_request": 0.02
          },
          "job": {
            "id_path": "JobId",
            "poll": {
              "method": "POST",
              "path": "/v1/textract",
              "headers": {
                "X-Amz-Target": "Textract.GetDocumentAnalysis"
              },
              "body": "{\"JobId\":\"{{job.id}}\"}",
              "content_type": "application/x-amz-json-1.1"
            },
            "status_path": "JobStatus",
            "succeeded": [
              "SUCCEEDED"
            ],
            "failed": [
              "FAILED"
            ],
            "interval_seconds": 2,
            "timeout_seconds": 300,
            "usage": {
              "units_path": "DocumentMetadata.Pages",
              "cost_per_unit": 0.05
            }
          }
        }
      ]
    },
    pre: [
      "// The edit only proves something while the job is still running: the fixture settles an ok job on its 3rd poll.",
      "var UPSTREAM = pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783';",
      "pm.sendRequest({ url: UPSTREAM + '/__relay/jobs?id=' + encodeURIComponent(pm.collectionVariables.get('relayJobEdit')), method: 'GET' }, function (err, res) {",
      "  pm.test('edit: the job is still running when the route is edited', function () {",
      "    pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(200);",
      "    pm.expect(res.json().polls, 'the job may already have settled: ' + res.text()).to.be.below(3);",
      "  });",
      "});",
    ],
    test: [
      "pm.test('edit: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "pm.test('edit: the route reads back edited', function () { var r = ((pm.response.json() || {}).routes || [])[0] || {}; pm.expect((r.headers || {})['X-Amz-Target'], pm.response.text()).to.eql('Textract.Start*'); pm.expect((r.usage || {}).cost_per_request, pm.response.text()).to.eql(0.02); });",
      "// Read after the edit returned, so fewer than 3 polls means the job was still running when the edit committed.",
      "pm.sendRequest({ url: (pm.variables.get('relayUpstreamUrl') || 'http://127.0.0.1:8783') + '/__relay/jobs?id=' + encodeURIComponent(pm.collectionVariables.get('relayJobEdit')), method: 'GET' }, function (err, res) {",
      "  pm.test('edit: the job was still running when the edit committed', function () {",
      "    pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(200);",
      "    pm.expect(res.json().polls, 'the job may have settled before the edit: ' + res.text()).to.be.below(3);",
      "  });",
      "});",
    ],
  }),
  item({
    name: "edited relay: a caller's status check for the running job is still free",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayJobsEditName}}/v1/textract?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Textract.GetDocumentAnalysis" },
    body: "{\"JobId\": \"{{relayJobEdit}}\"}",
    pre: [
      ...mint("e2"),
    ],
    helpers: true,
    test: [
      "pm.test('edit status check: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "pm.test('edit status check: the upstream reports the job', function () { pm.expect(['IN_PROGRESS', 'SUCCEEDED'], pm.response.text()).to.include(pm.response.json().JobStatus); });",
      "relayLog(function (row) {",
      "  pm.test('edit status check: recognized as the job\\'s status check, not billable and free', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(false); pm.expect(near(row.cost || 0, 0), dump).to.be.true; pm.expect(row.route_path || '', dump).to.eql(''); });",
      "});",
    ],
  }),
  item({
    name: "edited relay: a start retried with the same ClientRequestToken is billed the new fee but opens no second job",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayJobsEditName}}/v1/textract?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Textract.StartDocumentAnalysis" },
    body: "{\"DocumentLocation\": {}, \"Scenario\": \"ok\", \"ClientRequestToken\": \"{{relayJobEditToken}}\"}",
    pre: [
      ...mint("e3"),
    ],
    helpers: true,
    test: [
      "pm.test('edit retry: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "pm.test('edit retry: the upstream answers with the same job id', function () { pm.expect(pm.response.json().JobId, pm.response.text()).to.eql(pm.collectionVariables.get('relayJobEdit')); });",
      "relayLog(function (row) { pm.test('edit retry: billed the edited fee', function () { var dump = JSON.stringify(row); pm.expect(near(row.cost, 0.02), 'cost should be 0.02: ' + dump).to.be.true; }); });",
    ],
  }),
  item({
    name: "edited relay: the job settles exactly once at 3 pages x $0.05",
    method: "GET",
    url: "{{baseUrl}}/health",
    headers: { "Content-Type": "application/json" },
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "function near(a, b) { return typeof a === 'number' && Math.abs(a - b) < 1e-9; }",
      "// Job settlement rows for one upstream job id; polls until at least one exists.",
      "function jobRows(jobId, check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?kinds=job&job_id=' + encodeURIComponent(jobId) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('job rows lookup for ' + jobId + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    if (logs.length) { return check(logs); }",
      "    if (attempt < 45) { setTimeout(function () { jobRows(jobId, check, attempt + 1); }, 2000); return; }",
      "    pm.test('a settlement row for job ' + jobId + ' was written within 90s', function () { pm.expect.fail(res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "var jobId = pm.collectionVariables.get('relayJobEdit');",
      "jobRows(jobId, function (rows) {",
      "  pm.test('edit settled: one row, priced once, pointing at the first start', function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    pm.expect(rows[0].job_status, dump).to.eql('SUCCEEDED');",
      "    pm.expect(near(rows[0].cost, 0.15), 'cost should be 0.15: ' + dump).to.be.true;",
      "    pm.expect(rows[0].parent_log_id, dump).to.eql(pm.collectionVariables.get('relayJobEditStartLogId'));",
      "  });",
      "  // A second job opened by the retry would settle on a later sweep, so look again after one.",
      "  setTimeout(function () {",
      "    pm.sendRequest({ url: BASE + '/api/relay-logs?kinds=job&job_id=' + encodeURIComponent(jobId) + '&limit=5', method: 'GET' }, function (err, res) {",
      "      pm.test('edit settled: still one job row a sweep later', function () { pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(200); pm.expect((res.json().logs || []).length, res.text()).to.eql(1); });",
      "    });",
      "  }, 14000);",
      "});",
    ],
  }),
  item({
    name: "[EXPECT-204] cleanup: delete the edited jobs relay",
    method: "DELETE",
    url: "{{baseUrl}}/api/relays/{{relayJobsEditName}}",
    headers: { "Content-Type": "application/json" },
    test: [
      "pm.test('cleanup: HTTP 204', function () { pm.expect(pm.response.code, 'expected 204, got: ' + pm.response.text()).to.eql(204); });",
    ],
  }),
  item({
    name: "[EXPECT-201] setup: create a run-scoped jobs relay with a 10 second job timeout, to delete mid-job",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayJobsDeletedName}}",
      "description": "Created and deleted by the relays-e2e harness",
      "base_url": "http://127.0.0.1:8783",
      "auth": {
        "type": "bearer"
      },
      "credential": {
        "value": "sk-harness-relay-jobs-run"
      },
      "routes": [
        {
          "method": "POST",
          "path": "/v1/textract",
          "headers": {
            "X-Amz-Target": "Textract.StartDocumentAnalysis"
          },
          "usage": {
            "cost_per_request": 0.01
          },
          "job": {
            "id_path": "JobId",
            "poll": {
              "method": "POST",
              "path": "/v1/textract",
              "headers": {
                "X-Amz-Target": "Textract.GetDocumentAnalysis"
              },
              "body": "{\"JobId\":\"{{job.id}}\"}",
              "content_type": "application/x-amz-json-1.1"
            },
            "status_path": "JobStatus",
            "succeeded": [
              "SUCCEEDED"
            ],
            "failed": [
              "FAILED"
            ],
            "interval_seconds": 2,
            "timeout_seconds": 10,
            "usage": {
              "units_path": "DocumentMetadata.Pages",
              "cost_per_unit": 0.05
            }
          }
        }
      ]
    },
    pre: [
      "pm.collectionVariables.set('relayJobsDeletedName', 'harness-relay-jobs-deleted-' + Date.now());",
    ],
    test: [
      "pm.test('create: HTTP 201', function () { pm.expect(pm.response.code, 'expected 201, got: ' + pm.response.text()).to.eql(201); });",
    ],
  }),
  item({
    name: "deleted relay: a job is started, then its relay is deleted",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayJobsDeletedName}}/v1/textract?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "Textract.StartDocumentAnalysis" },
    body: "{\"DocumentLocation\": {}, \"Scenario\": \"ok\"}",
    pre: [
      ...mint("x1"),
    ],
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "pm.test('deleted start: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var jobId = (pm.response.json() || {}).JobId;",
      "pm.test('deleted start: the upstream answered with a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayJobDeleted', jobId);",
      "pm.collectionVariables.set('relayJobDeletedStartedAt', String(Date.now()));",
      "// Deleted at once, before the job's first poll.",
      "pm.sendRequest({ url: BASE + '/api/relays/' + encodeURIComponent(pm.collectionVariables.get('relayJobsDeletedName')), method: 'DELETE' }, function (err, res) {",
      "  pm.test('deleted start: the relay is deleted', function () { pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(204); });",
      "});",
    ],
  }),
  item({
    name: "deleted relay: the job ends unpriced with relay_job_relay_deleted after its timeout",
    method: "GET",
    url: "{{baseUrl}}/health",
    headers: { "Content-Type": "application/json" },
    test: [
      "var BASE = pm.variables.get('baseUrl');",
      "// Job settlement rows for one upstream job id; polls until at least one exists.",
      "function jobRows(jobId, check, attempt) {",
      "  attempt = attempt || 0;",
      "  pm.sendRequest({ url: BASE + '/api/relay-logs?kinds=job&job_id=' + encodeURIComponent(jobId) + '&limit=5', method: 'GET' }, function (err, res) {",
      "    if (err || res.code !== 200) { return pm.test('job rows lookup for ' + jobId + ' answers 200', function () { pm.expect.fail(err ? String(err) : res.code + ' ' + res.text()); }); }",
      "    var logs = res.json().logs || [];",
      "    if (logs.length) { return check(logs); }",
      "    if (attempt < 45) { setTimeout(function () { jobRows(jobId, check, attempt + 1); }, 2000); return; }",
      "    pm.test('a settlement row for job ' + jobId + ' was written within 90s', function () { pm.expect.fail(res.code + ' ' + res.text()); });",
      "  });",
      "}",
      "jobRows(pm.collectionVariables.get('relayJobDeleted'), function (rows) {",
      "  pm.test('deleted relay: one unpriced row naming the deleted relay', function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    var row = rows[0];",
      "    pm.expect(row.cost == null, 'cost should be blank: ' + dump).to.be.true;",
      "    pm.expect(row.job_status, dump).to.eql('relay_job_relay_deleted');",
      "    pm.expect(((row.error_details || {}).error || {}).type, dump).to.eql('relay_job_relay_deleted');",
      "    pm.expect((row.job_debug || {}).outcome, dump).to.eql('unpriced');",
      "    // Retried until the job's 10 second timeout, not ended at once (a relay can vanish mid reload).",
      "    var startedAt = Number(pm.collectionVariables.get('relayJobDeletedStartedAt'));",
      "    pm.expect(Date.parse((row.job_debug || {}).settled_at), 'settled before its timeout: ' + dump).to.be.at.least(startedAt + 10000 - 1500);",
      "  });",
      "});",
    ],
  }),
]);

export const statusChecks = folder("Async jobs: query, header, form, JSON and XML status checks, shared checks, reused ids, settlement fees and deadlines",
  "A run-scoped jobs relay on the fixture's /v1/jobs2 API: POST /v1/jobs2/start takes {id?, scenario, finish_after_ms, pages} and returns {id}; /v1/jobs2/check/** reports {status, pages} reading the id from the path, ?job=, an x-job-id header or a JSON, form or XML JobId (scenarios: ok, never, failed, nousage). Start routes share one path and differ by an x-kind header, one job template each: a path, query, header, form-encoded and JSON (with MaxResults and a fixed Action number) status check, an XML one (which Bifrost can poll but cannot read field by field, so a caller's identical call is not free), two routes a and b sharing one status check at different prices, a reused_id_is_new_job route, a route whose job sets its own settlement fee, and a never-finishing job with a 12 second timeout. Priced catch-all routes ($0.02) show which caller checks are not status checks. Every start costs a $0.01 fee; jobs settle at pages x $0.05 unless the case says otherwise. The sweeper ticks every 10 seconds.", [
  item({
    name: "[EXPECT-201] setup: create a run-scoped jobs relay with one start route per status check template",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayGapJobs}}",
      "description": "Created and deleted by the relays-e2e harness",
      "base_url": "http://127.0.0.1:8783",
      "credential": {
        "value": "sk-harness-relay-gap-jobs"
      },
      "routes": [
        {
          "method": "POST",
          "path": "/v1/jobs2/start",
          "headers": {
            "x-kind": "path"
          },
          "usage": {
            "cost_per_request": 0.01
          },
          "job": {
            "id_path": "id",
            "poll": {
              "method": "GET",
              "path": "/v1/jobs2/check/{{job.id}}"
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ],
            "failed": [
              "failed"
            ],
            "interval_seconds": 2,
            "timeout_seconds": 120,
            "usage": {
              "units_path": "pages",
              "cost_per_unit": 0.05
            }
          }
        },
        {
          "method": "POST",
          "path": "/v1/jobs2/start",
          "headers": {
            "x-kind": "query"
          },
          "usage": {
            "cost_per_request": 0.01
          },
          "job": {
            "id_path": "id",
            "poll": {
              "method": "GET",
              "path": "/v1/jobs2/check/status?job={{job.id}}"
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ],
            "failed": [
              "failed"
            ],
            "interval_seconds": 2,
            "timeout_seconds": 120,
            "usage": {
              "units_path": "pages",
              "cost_per_unit": 0.05
            }
          }
        },
        {
          "method": "POST",
          "path": "/v1/jobs2/start",
          "headers": {
            "x-kind": "header"
          },
          "usage": {
            "cost_per_request": 0.01
          },
          "job": {
            "id_path": "id",
            "poll": {
              "method": "GET",
              "path": "/v1/jobs2/check/status-h",
              "headers": {
                "X-Job-Id": "{{job.id}}"
              }
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ],
            "failed": [
              "failed"
            ],
            "interval_seconds": 2,
            "timeout_seconds": 120,
            "usage": {
              "units_path": "pages",
              "cost_per_unit": 0.05
            }
          }
        },
        {
          "method": "POST",
          "path": "/v1/jobs2/start",
          "headers": {
            "x-kind": "form"
          },
          "usage": {
            "cost_per_request": 0.01
          },
          "job": {
            "id_path": "id",
            "poll": {
              "method": "POST",
              "path": "/v1/jobs2/check/status-f",
              "body": "JobId={{job.id}}&Action=Get",
              "content_type": "application/x-www-form-urlencoded"
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ],
            "failed": [
              "failed"
            ],
            "interval_seconds": 2,
            "timeout_seconds": 120,
            "usage": {
              "units_path": "pages",
              "cost_per_unit": 0.05
            }
          }
        },
        {
          "method": "POST",
          "path": "/v1/jobs2/start",
          "headers": {
            "x-kind": "json"
          },
          "usage": {
            "cost_per_request": 0.01
          },
          "job": {
            "id_path": "id",
            "poll": {
              "method": "POST",
              "path": "/v1/jobs2/check/status-j",
              "body": "{\"JobId\":\"{{job.id}}\",\"MaxResults\":1,\"Action\":1}"
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ],
            "failed": [
              "failed"
            ],
            "interval_seconds": 2,
            "timeout_seconds": 120,
            "usage": {
              "units_path": "pages",
              "cost_per_unit": 0.05
            }
          }
        },
        {
          "method": "POST",
          "path": "/v1/jobs2/start",
          "headers": {
            "x-kind": "xml"
          },
          "usage": {
            "cost_per_request": 0.01
          },
          "job": {
            "id_path": "id",
            "poll": {
              "method": "POST",
              "path": "/v1/jobs2/check/status-x",
              "body": "<Get><JobId>{{job.id}}</JobId></Get>",
              "content_type": "application/xml"
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ],
            "failed": [
              "failed"
            ],
            "interval_seconds": 2,
            "timeout_seconds": 120,
            "usage": {
              "units_path": "pages",
              "cost_per_unit": 0.05
            }
          }
        },
        {
          "method": "POST",
          "path": "/v1/jobs2/start",
          "headers": {
            "x-kind": "a"
          },
          "usage": {
            "cost_per_request": 0.01
          },
          "job": {
            "id_path": "id",
            "poll": {
              "method": "POST",
              "path": "/v1/jobs2/check/status-s",
              "body": "{\"JobId\":\"{{job.id}}\"}"
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ],
            "failed": [
              "failed"
            ],
            "interval_seconds": 2,
            "timeout_seconds": 120,
            "usage": {
              "units_path": "pages",
              "cost_per_unit": 0.01
            }
          }
        },
        {
          "method": "POST",
          "path": "/v1/jobs2/start",
          "headers": {
            "x-kind": "b"
          },
          "usage": {
            "cost_per_request": 0.01
          },
          "job": {
            "id_path": "id",
            "poll": {
              "method": "POST",
              "path": "/v1/jobs2/check/status-s",
              "body": "{\"JobId\":\"{{job.id}}\"}"
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ],
            "failed": [
              "failed"
            ],
            "interval_seconds": 2,
            "timeout_seconds": 120,
            "usage": {
              "units_path": "pages",
              "cost_per_unit": 0.02
            }
          }
        },
        {
          "method": "POST",
          "path": "/v1/jobs2/start",
          "headers": {
            "x-kind": "reuse"
          },
          "usage": {
            "cost_per_request": 0.01
          },
          "job": {
            "id_path": "id",
            "poll": {
              "method": "GET",
              "path": "/v1/jobs2/check/{{job.id}}?r=1"
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ],
            "failed": [
              "failed"
            ],
            "interval_seconds": 2,
            "timeout_seconds": 120,
            "usage": {
              "units_path": "pages",
              "cost_per_unit": 0.05
            },
            "reused_id_is_new_job": true
          }
        },
        {
          "method": "POST",
          "path": "/v1/jobs2/start",
          "headers": {
            "x-kind": "fee"
          },
          "usage": {
            "cost_per_request": 0.01
          },
          "job": {
            "id_path": "id",
            "poll": {
              "method": "GET",
              "path": "/v1/jobs2/check/{{job.id}}?f=1"
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ],
            "failed": [
              "failed"
            ],
            "interval_seconds": 2,
            "timeout_seconds": 120,
            "usage": {
              "cost_per_request": 0.5,
              "units_path": "pages",
              "cost_per_unit": 0.05
            }
          }
        },
        {
          "method": "POST",
          "path": "/v1/jobs2/start",
          "headers": {
            "x-kind": "never"
          },
          "usage": {
            "cost_per_request": 0.01
          },
          "job": {
            "id_path": "id",
            "poll": {
              "method": "GET",
              "path": "/v1/jobs2/check/{{job.id}}?n=1"
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ],
            "failed": [
              "failed"
            ],
            "interval_seconds": 3,
            "timeout_seconds": 12,
            "usage": {
              "units_path": "pages",
              "cost_per_unit": 0.05
            }
          }
        },
        {
          "method": "POST",
          "path": "/v1/rest/jobs",
          "usage": {
            "cost_per_request": 0.01
          },
          "job": {
            "id_path": "id",
            "poll": {
              "method": "GET",
              "path": "/v1/rest/jobs/{{job.id}}"
            },
            "status_path": "status",
            "succeeded": [
              "done"
            ],
            "failed": [
              "failed"
            ],
            "interval_seconds": 2,
            "timeout_seconds": 120,
            "usage": {
              "units_path": "pages",
              "cost_per_unit": 0.05
            }
          }
        },
        {
          "method": "GET",
          "path": "/v1/jobs2/check/**",
          "billable": true,
          "usage": {
            "cost_per_request": 0.02
          }
        },
        {
          "method": "POST",
          "path": "/v1/jobs2/check/**",
          "usage": {
            "cost_per_request": 0.02
          }
        }
      ]
    },
    pre: [
      "var stamp = Date.now();",
      "pm.collectionVariables.set('relayGapJobs', 'harness-relay-gap-jobs-' + stamp);",
      "pm.collectionVariables.set('relayGapJobsForced', 'harness-relay-gap-jobs-forced-' + stamp);",
      "pm.collectionVariables.set('relayGapReuseId', 'reuse-' + stamp);",
    ],
    helpers: true,
    test: [
      "expectStatus(201, 'create');",
      "// A second relay forcing a body field on every call, to show a JSON status check still matches.",
      "var forced = { name: pm.collectionVariables.get('relayGapJobsForced'), base_url: 'http://127.0.0.1:8783', credential: { value: 'sk-harness-relay-gap-jobs' }, body_overrides: { include_usage: true }, routes: [{\"method\":\"POST\",\"path\":\"/v1/jobs2/start\",\"headers\":{\"x-kind\":\"json\"},\"usage\":{\"cost_per_request\":0.01},\"job\":{\"id_path\":\"id\",\"poll\":{\"method\":\"POST\",\"path\":\"/v1/jobs2/check/status-j\",\"body\":\"{\\\"JobId\\\":\\\"{{job.id}}\\\"}\"},\"status_path\":\"status\",\"succeeded\":[\"done\"],\"failed\":[\"failed\"],\"interval_seconds\":2,\"timeout_seconds\":120,\"usage\":{\"units_path\":\"pages\",\"cost_per_unit\":0.05}}}, { method: 'POST', path: '/v1/jobs2/check/**', usage: { cost_per_request: 0.02 } }] };",
      "api('POST', '/api/relays', forced, function (err, res) { pm.test('create forced jobs relay: HTTP 201', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(201); }); });",
    ],
  }),
  item({
    name: "path template: a start call is billed its fee and opens a job",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "path", "Content-Type": "application/json" },
    body: "{\"finish_after_ms\":30000}",
    pre: [
      ...mint("g89"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'start');",
      "var jobId = json().id;",
      "pm.test('start: the upstream handed back a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayGapJobPath', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayGapJobPathStart', row.id);",
      "  pm.test('start: one billed call carrying the start fee and the job id', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true; pm.expect(row.job_id, dump).to.eql(jobId); pm.expect(row.job_status, dump).to.eql('started'); });",
      "});",
    ],
  }),
  item({
    name: "path template: a caller's check on the job's path is relayed free while the job runs",
    method: "GET",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/check/{{relayGapJobPath}}?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}" },
    pre: [
      ...mint("g90"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'path check');",
      "pm.test('path check: the upstream reports the job running', function () { pm.expect(json().status, pm.response.text()).to.eql('running'); });",
      "relayLog(function (row) { pm.test('path check: relayed free, as a status check', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(false); pm.expect(row.cost === undefined || row.cost === null, 'no cost: ' + dump).to.be.true; }); });",
    ],
  }),
  item({
    name: "[EXPECT-404] path template: a made-up id on the same path is no status check, so the route prices it and the upstream 404 comes back",
    method: "GET",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/check/made-up-job-id?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}" },
    pre: [
      ...mint("g91"),
    ],
    helpers: true,
    test: [
      "expectStatus(404, 'made-up id');",
      "relayLog(function (row) { pm.test('made-up id: billable by its route and, as a 404, not charged', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(row.route_path, dump).to.eql('/v1/jobs2/check/**'); pm.expect(row.cost === undefined || row.cost === null, dump).to.be.true; }); });",
    ],
  }),
  item({
    name: "query template: a start call opens a job",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "query", "Content-Type": "application/json" },
    body: "{\"finish_after_ms\":30000}",
    pre: [
      ...mint("g92"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'start');",
      "var jobId = json().id;",
      "pm.test('start: the upstream handed back a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayGapJobQuery', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayGapJobQueryStart', row.id);",
      "  pm.test('start: one billed call carrying the start fee and the job id', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true; pm.expect(row.job_id, dump).to.eql(jobId); pm.expect(row.job_status, dump).to.eql('started'); });",
      "});",
    ],
  }),
  item({
    name: "query template: a caller's check carrying an extra query field of its own is free",
    method: "GET",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/check/status?job={{relayGapJobQuery}}&extra=1&tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}" },
    pre: [
      ...mint("g93"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'query check');",
      "relayLog(function (row) { pm.test('query check: relayed free, as a status check', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(false); pm.expect(row.cost === undefined || row.cost === null, 'no cost: ' + dump).to.be.true; }); });",
    ],
  }),
  item({
    name: "header template: a start call opens a job",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "header", "Content-Type": "application/json" },
    body: "{\"finish_after_ms\":30000}",
    pre: [
      ...mint("g94"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'start');",
      "var jobId = json().id;",
      "pm.test('start: the upstream handed back a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayGapJobHeader', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayGapJobHeaderStart', row.id);",
      "  pm.test('start: one billed call carrying the start fee and the job id', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true; pm.expect(row.job_id, dump).to.eql(jobId); pm.expect(row.job_status, dump).to.eql('started'); });",
      "});",
    ],
  }),
  item({
    name: "header template: a caller's check naming the job in X-Job-Id is free",
    method: "GET",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/check/status-h?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "X-Job-Id": "{{relayGapJobHeader}}" },
    pre: [
      ...mint("g95"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'header check');",
      "relayLog(function (row) { pm.test('header check: relayed free, as a status check', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(false); pm.expect(row.cost === undefined || row.cost === null, 'no cost: ' + dump).to.be.true; }); });",
    ],
  }),
  item({
    name: "form template: a start call opens a job",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "form", "Content-Type": "application/json" },
    body: "{\"finish_after_ms\":30000}",
    pre: [
      ...mint("g96"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'start');",
      "var jobId = json().id;",
      "pm.test('start: the upstream handed back a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayGapJobForm', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayGapJobFormStart', row.id);",
      "  pm.test('start: one billed call carrying the start fee and the job id', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true; pm.expect(row.job_id, dump).to.eql(jobId); pm.expect(row.job_status, dump).to.eql('started'); });",
      "});",
    ],
  }),
  item({
    name: "form template: a caller's form check with a paging field of its own is free",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/check/status-f?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/x-www-form-urlencoded" },
    body: "JobId={{relayGapJobForm}}&Action=Get&Page=2",
    pre: [
      ...mint("g97"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'form check');",
      "relayLog(function (row) { pm.test('form check: relayed free, as a status check', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(false); pm.expect(row.cost === undefined || row.cost === null, 'no cost: ' + dump).to.be.true; }); });",
    ],
  }),
  item({
    name: "form template: the same form with another fixed value (Action=Delete) is no status check and is priced",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/check/status-f?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/x-www-form-urlencoded" },
    body: "JobId={{relayGapJobForm}}&Action=Delete",
    pre: [
      ...mint("g98"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'form other operation');",
      "relayLog(function (row) { pm.test('form other operation: not a status check, so the route prices it', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.02), 'cost should be 0.02: ' + dump).to.be.true; }); });",
    ],
  }),
  item({
    name: "JSON template: a start call opens a job",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "json", "Content-Type": "application/json" },
    body: "{\"finish_after_ms\":30000}",
    pre: [
      ...mint("g99"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'start');",
      "var jobId = json().id;",
      "pm.test('start: the upstream handed back a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayGapJobJson', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayGapJobJsonStart', row.id);",
      "  pm.test('start: one billed call carrying the start fee and the job id', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true; pm.expect(row.job_id, dump).to.eql(jobId); pm.expect(row.job_status, dump).to.eql('started'); });",
      "});",
    ],
  }),
  item({
    name: "JSON template: a larger MaxResults and an extra paging token still make a free status check",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/check/status-j?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"JobId\": \"{{relayGapJobJson}}\", \"MaxResults\": 1000, \"Action\": 1, \"NextToken\": \"abc\"}",
    pre: [
      ...mint("g100"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'JSON check');",
      "relayLog(function (row) { pm.test('JSON check: relayed free, as a status check', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(false); pm.expect(row.cost === undefined || row.cost === null, 'no cost: ' + dump).to.be.true; }); });",
    ],
  }),
  item({
    name: "JSON template: another Action number names another operation, so the call is priced",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/check/status-j?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"JobId\": \"{{relayGapJobJson}}\", \"MaxResults\": 1, \"Action\": 2}",
    pre: [
      ...mint("g101"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'JSON other action');",
      "relayLog(function (row) { pm.test('JSON other action: not a status check, so the route prices it', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.02), 'cost should be 0.02: ' + dump).to.be.true; }); });",
    ],
  }),
  item({
    name: "XML template: a start call opens a job that finishes at once",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "xml", "Content-Type": "application/json" },
    body: "{\"finish_after_ms\":0,\"pages\":3}",
    pre: [
      ...mint("g102"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'start');",
      "var jobId = json().id;",
      "pm.test('start: the upstream handed back a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayGapJobXml', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayGapJobXmlStart', row.id);",
      "  pm.test('start: one billed call carrying the start fee and the job id', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true; pm.expect(row.job_id, dump).to.eql(jobId); pm.expect(row.job_status, dump).to.eql('started'); });",
      "});",
    ],
  }),
  item({
    name: "XML template: a caller's identical XML check cannot be read field by field, so it is priced",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/check/status-x?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/xml" },
    body: "<Get><JobId>{{relayGapJobXml}}</JobId></Get>",
    pre: [
      ...mint("g103"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'XML check');",
      "relayLog(function (row) { pm.test('XML check: not a status check, so the route prices it', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.02), 'cost should be 0.02: ' + dump).to.be.true; }); });",
    ],
  }),
  item({
    name: "XML template: Bifrost's own XML poll settles the job once at 3 pages x $0.05",
    method: "GET",
    url: "{{baseUrl}}/health",
    helpers: true,
    test: [
      "jobRows(pm.collectionVariables.get('relayGapJobXml'), 1, function (rows) {",
      "  pm.test(\"XML settled: one job row at 3 pages x $0.05\", function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    var row = rows[0];",
      "    pm.expect(row.job_status, dump).to.eql('done');",
      "    pm.expect(near(row.cost, 0.15), 'cost should be 0.15: ' + dump).to.be.true;",
      "    pm.expect(near(row.units, 3), 'units should be 3: ' + dump).to.be.true;",
      "    pm.expect(row.parent_log_id, dump).to.eql(pm.collectionVariables.get('relayGapJobXmlStart'));",
      "  });",
      "});",
    ],
  }),
  item({
    name: "shared status check: route a starts a job",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "a", "Content-Type": "application/json" },
    body: "{\"scenario\":\"never\",\"pages\":4}",
    pre: [
      ...mint("g104"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'start');",
      "var jobId = json().id;",
      "pm.test('start: the upstream handed back a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayGapJobA', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayGapJobAStart', row.id);",
      "  pm.test('start: one billed call carrying the start fee and the job id', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true; pm.expect(row.job_id, dump).to.eql(jobId); pm.expect(row.job_status, dump).to.eql('started'); });",
      "});",
    ],
  }),
  item({
    name: "shared status check: route b returning route a's open job id is billed its fee but opens no second job",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "b", "Content-Type": "application/json" },
    body: "{\"id\": \"{{relayGapJobA}}\", \"scenario\": \"never\", \"pages\": 4}",
    pre: [
      ...mint("g105"),
      "// Job a runs the fixture's never scenario, and this call keeps it, so job a is still open here; the test script releases it.",
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'shared start');",
      "relayLog(function (row) { pm.test('shared start: billed the start fee and named the same job', function () { var dump = JSON.stringify(row); pm.expect(near(row.cost, 0.01), dump).to.be.true; pm.expect(row.job_id, dump).to.eql(pm.collectionVariables.get('relayGapJobA')); }); });",
      "// Route b has returned, so job a may finish now: restarted on the fixture directly, it is done at 4 pages.",
      "pm.sendRequest({ url: UPSTREAM + '/v1/jobs2/start', method: 'POST', header: { 'Content-Type': 'application/json' }, body: { mode: 'raw', raw: JSON.stringify({ id: pm.collectionVariables.get('relayGapJobA'), pages: 4 }) } }, function (err, res) { pm.test('shared start: job a is released on the fixture', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200); }); });",
    ],
  }),
  item({
    name: "shared status check: the job settles once, at route a's price of 4 pages x $0.01",
    method: "GET",
    url: "{{baseUrl}}/health",
    helpers: true,
    test: [
      "jobRows(pm.collectionVariables.get('relayGapJobA'), 1, function (rows) {",
      "  pm.test(\"shared settled: one row at route a's price\", function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    var row = rows[0];",
      "    pm.expect(row.job_status, dump).to.eql('done');",
      "    pm.expect(near(row.cost, 0.04), 'cost should be 0.04: ' + dump).to.be.true;",
      "    pm.expect(near(row.units, 4), 'units should be 4: ' + dump).to.be.true;",
      "    pm.expect(row.parent_log_id, dump).to.eql(pm.collectionVariables.get('relayGapJobAStart'));",
      "  });",
      "  // A second tracked job for route b would settle on Bifrost's own poll a few seconds later, so read again then.",
      "  setTimeout(function () { jobRows(pm.collectionVariables.get('relayGapJobA'), 2, function (later) { pm.test('shared settled: no second job settles later', function () { pm.expect(later.length, JSON.stringify(later)).to.eql(1); }); }, 45); }, 12000);",
      "});",
    ],
  }),
  item({
    name: "shared status check: route b's own job",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "b", "Content-Type": "application/json" },
    body: "{\"finish_after_ms\":0,\"pages\":4}",
    pre: [
      ...mint("g106"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'start');",
      "var jobId = json().id;",
      "pm.test('start: the upstream handed back a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayGapJobB', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayGapJobBStart', row.id);",
      "  pm.test('start: one billed call carrying the start fee and the job id', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true; pm.expect(row.job_id, dump).to.eql(jobId); pm.expect(row.job_status, dump).to.eql('started'); });",
      "});",
    ],
  }),
  item({
    name: "shared status check: route b's own job settles at its own price of 4 pages x $0.02",
    method: "GET",
    url: "{{baseUrl}}/health",
    helpers: true,
    test: [
      "jobRows(pm.collectionVariables.get('relayGapJobB'), 1, function (rows) {",
      "  pm.test(\"route b settled at its own price\", function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    var row = rows[0];",
      "    pm.expect(row.job_status, dump).to.eql('done');",
      "    pm.expect(near(row.cost, 0.08), 'cost should be 0.08: ' + dump).to.be.true;",
      "    pm.expect(near(row.units, 4), 'units should be 4: ' + dump).to.be.true;",
      "    pm.expect(row.parent_log_id, dump).to.eql(pm.collectionVariables.get('relayGapJobBStart'));",
      "  });",
      "});",
    ],
  }),
  item({
    name: "reused ids: a start with a caller-chosen id opens a job",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "reuse", "Content-Type": "application/json" },
    body: "{\"id\":\"{{relayGapReuseId}}\",\"finish_after_ms\":0,\"pages\":2}",
    pre: [
      ...mint("g107"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'start');",
      "var jobId = json().id;",
      "pm.test('start: the upstream handed back a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayGapJobReuse', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayGapJobReuseStart', row.id);",
      "  pm.test('start: one billed call carrying the start fee and the job id', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true; pm.expect(row.job_id, dump).to.eql(jobId); pm.expect(row.job_status, dump).to.eql('started'); });",
      "});",
    ],
  }),
  item({
    name: "reused ids: the first job settles at 2 pages",
    method: "GET",
    url: "{{baseUrl}}/health",
    helpers: true,
    test: [
      "jobRows(pm.collectionVariables.get('relayGapJobReuse'), 1, function (rows) {",
      "  pm.test(\"reuse first settled\", function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    var row = rows[0];",
      "    pm.expect(row.job_status, dump).to.eql('done');",
      "    pm.expect(near(row.cost, 0.1), 'cost should be 0.1: ' + dump).to.be.true;",
      "    pm.expect(near(row.units, 2), 'units should be 2: ' + dump).to.be.true;",
      "    pm.expect(row.parent_log_id, dump).to.eql(pm.collectionVariables.get('relayGapJobReuseStart'));",
      "  });",
      "});",
    ],
  }),
  item({
    name: "reused ids: with reused_id_is_new_job, the same id started again after it was charged is a new job",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "reuse", "Content-Type": "application/json" },
    body: "{\"id\": \"{{relayGapReuseId}}\", \"finish_after_ms\": 0, \"pages\": 5}",
    pre: [
      ...mint("g108"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'reuse again');",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayGapJobReuseStart2', row.id);",
      "  pm.test('reuse again: billed and tracked as a job again', function () { var dump = JSON.stringify(row); pm.expect(near(row.cost, 0.01), dump).to.be.true; pm.expect(row.job_status, dump).to.eql('started'); });",
      "});",
    ],
  }),
  item({
    name: "reused ids: the second run settles as a job row of its own at 5 pages",
    method: "GET",
    url: "{{baseUrl}}/health",
    helpers: true,
    test: [
      "jobRows(pm.collectionVariables.get('relayGapReuseId'), 2, function (rows) {",
      "  var dump = JSON.stringify(rows);",
      "  pm.test('reuse: two job rows, one per run', function () { pm.expect(rows.length, dump).to.eql(2); });",
      "  // Each start owns exactly one settlement, priced at its own page count.",
      "  [[pm.collectionVariables.get('relayGapJobReuseStart'), 0.1], [pm.collectionVariables.get('relayGapJobReuseStart2'), 0.25]].forEach(function (want, n) {",
      "    pm.test('reuse: run ' + (n + 1) + ' settles once against its own start at $' + want[1], function () {",
      "      pm.expect(want[0], 'start row id for run ' + (n + 1) + ' was saved').to.be.a('string').and.not.empty;",
      "      var mine = rows.filter(function (r) { return r.parent_log_id === want[0]; });",
      "      pm.expect(mine.length, dump).to.eql(1);",
      "      pm.expect(near(mine[0].cost, want[1]), 'cost should be ' + want[1] + ': ' + dump).to.be.true;",
      "    });",
      "  });",
      "});",
    ],
  }),
  item({
    name: "settlement fee: a job whose own usage sets cost_per_request opens",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "fee", "Content-Type": "application/json" },
    body: "{\"finish_after_ms\":0,\"pages\":2}",
    pre: [
      ...mint("g109"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'start');",
      "var jobId = json().id;",
      "pm.test('start: the upstream handed back a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayGapJobFee', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayGapJobFeeStart', row.id);",
      "  pm.test('start: one billed call carrying the start fee and the job id', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true; pm.expect(row.job_id, dump).to.eql(jobId); pm.expect(row.job_status, dump).to.eql('started'); });",
      "});",
    ],
  }),
  item({
    name: "settlement fee: the job charges its own fee plus pages at settlement, never the start fee again",
    method: "GET",
    url: "{{baseUrl}}/health",
    helpers: true,
    test: [
      "jobRows(pm.collectionVariables.get('relayGapJobFee'), 1, function (rows) {",
      "  pm.test(\"settlement fee: $0.5 + 2 x $0.05\", function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    var row = rows[0];",
      "    pm.expect(row.job_status, dump).to.eql('done');",
      "    pm.expect(near(row.cost, 0.6), 'cost should be 0.6: ' + dump).to.be.true;",
      "    pm.expect(near(row.units, 2), 'units should be 2: ' + dump).to.be.true;",
      "    pm.expect(row.parent_log_id, dump).to.eql(pm.collectionVariables.get('relayGapJobFeeStart'));",
      "  });",
      "});",
    ],
  }),
  item({
    name: "deadline: a job that never finishes, with a 12 second timeout, opens",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "never", "Content-Type": "application/json" },
    body: "{\"scenario\":\"never\"}",
    pre: [
      ...mint("g110"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'start');",
      "var jobId = json().id;",
      "pm.test('start: the upstream handed back a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayGapJobNever', jobId);",
      "relayLog(function (row) {",
      "  pm.collectionVariables.set('relayGapJobNeverStart', row.id);",
      "  pm.test('start: one billed call carrying the start fee and the job id', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true; pm.expect(row.job_id, dump).to.eql(jobId); pm.expect(row.job_status, dump).to.eql('started'); });",
      "});",
    ],
  }),
  item({
    name: "deadline: the job ends unpriced at its timeout, after its last poll still saw it running",
    method: "GET",
    url: "{{baseUrl}}/health",
    helpers: true,
    test: [
      "jobRows(pm.collectionVariables.get('relayGapJobNever'), 1, function (rows) {",
      "  pm.test('deadline: one unpriced row naming the timeout', function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    var row = rows[0];",
      "    pm.expect(row.cost === undefined || row.cost === null, 'no cost: ' + dump).to.be.true;",
      "    pm.expect(row.job_status, dump).to.eql('running');",
      "    pm.expect((row.job_debug || {}).outcome, dump).to.eql('unpriced');",
      "    pm.expect((row.error_details || {}).error.type, dump).to.eql('relay_job_timeout');",
      "    pm.expect((row.job_debug || {}).polls, dump).to.be.at.least(1);",
      "  });",
      "  // The 12 second timeout runs from the start; 1s of slack covers the start row's timestamp being taken just before the job.",
      "  api('GET', '/api/relay-logs/' + pm.collectionVariables.get('relayGapJobNeverStart'), undefined, function (err, res, start) {",
      "    pm.test('deadline: settled at or after the job\\'s 12 second deadline', function () {",
      "      pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200);",
      "      var settled = Date.parse((rows[0].job_debug || {}).settled_at), started = Date.parse(start.timestamp);",
      "      pm.expect(isNaN(settled) || isNaN(started), JSON.stringify({ settled_at: (rows[0].job_debug || {}).settled_at, start: start.timestamp })).to.be.false;",
      "      pm.expect(settled - started, 'ms from start to settlement').to.be.at.least(11000);",
      "    });",
      "  });",
      "  fixture('/__relay/jobs2?id=' + encodeURIComponent(pm.collectionVariables.get('relayGapJobNever')), function (f) { pm.test('deadline: the upstream saw at least one of Bifrost\\'s polls and none from a caller', function () { pm.expect(f.polls, JSON.stringify(f)).to.be.at.least(1); pm.expect(f.caller_polls, JSON.stringify(f)).to.eql(0); }); });",
      "});",
    ],
  }),
  item({
    name: "caller check right after start: a job that is already done opens, labelled x-bf-dim-region apac",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "path", "Content-Type": "application/json", "x-bf-dim-region": "apac" },
    body: "{\"finish_after_ms\":0,\"pages\":2}",
    pre: [
      ...mint("g111"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'start');",
      "var jobId = json().id;",
      "pm.test('start: the upstream handed back a job id', function () { pm.expect(jobId, pm.response.text()).to.be.a('string').and.not.empty; });",
      "pm.collectionVariables.set('relayGapJobNow', jobId);",
      "// The caller's check goes out the moment the job id is known, before any wait on the start row, so it can land ahead of that row.",
      "var checkId = ID + '-check';",
      "pm.collectionVariables.set('relayGapJobNowCheck', checkId);",
      "pm.sendRequest({ url: BASE + '/relay/' + pm.collectionVariables.get('relayGapJobs') + '/v1/jobs2/check/' + encodeURIComponent(jobId) + '?tag=' + encodeURIComponent(checkId), method: 'GET', header: { 'x-request-id': checkId } }, function (err, res) {",
      "  if (err) { return pm.test('immediate check: sent', function () { pm.expect.fail(String(err)); }); }",
      "  pm.test('immediate check: HTTP 200', function () { pm.expect(res.code, res.text()).to.eql(200); });",
      "  pm.test('immediate check: the upstream reports the job done', function () { var b = {}; try { b = res.json(); } catch (e) {} pm.expect(b.status, res.text()).to.eql('done'); });",
      "  // Only now wait for the start row, which the settlement row must name as its parent.",
      "  relayLog(function (row) {",
      "    pm.collectionVariables.set('relayGapJobNowStart', row.id);",
      "    pm.test('start: one billed call carrying the start fee and the job id', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(true); pm.expect(near(row.cost, 0.01), 'cost should be 0.01: ' + dump).to.be.true; pm.expect(row.job_id, dump).to.eql(jobId); pm.expect(row.job_status, dump).to.eql('started'); });",
      "  });",
      "});",
    ],
  }),
  item({
    name: "caller check right after start: the check is free even before the start row is written",
    method: "GET",
    url: "{{baseUrl}}/health",
    pre: [
      "// The check itself was sent by the previous case's script right after the start reply; this reads its Relay Logs row.",
      "pm.variables.set('relayReqId', pm.collectionVariables.get('relayGapJobNowCheck'));",
    ],
    helpers: true,
    test: [
      "relayLog(function (row) { pm.test('immediate check: relayed free, as a status check', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(false); pm.expect(row.cost === undefined || row.cost === null, 'no cost: ' + dump).to.be.true; }); });",
    ],
  }),
  item({
    name: "caller check right after start: the job settles exactly once at 2 pages",
    method: "GET",
    url: "{{baseUrl}}/health",
    helpers: true,
    test: [
      "jobRows(pm.collectionVariables.get('relayGapJobNow'), 1, function (rows) {",
      "  pm.test(\"immediate settle: one row at 2 pages\", function () {",
      "    var dump = JSON.stringify(rows);",
      "    pm.expect(rows.length, dump).to.eql(1);",
      "    var row = rows[0];",
      "    pm.expect(row.job_status, dump).to.eql('done');",
      "    pm.expect(near(row.cost, 0.1), 'cost should be 0.1: ' + dump).to.be.true;",
      "    pm.expect(near(row.units, 2), 'units should be 2: ' + dump).to.be.true;",
      "    pm.expect(row.parent_log_id, dump).to.eql(pm.collectionVariables.get('relayGapJobNowStart'));",
      "  });",
      "});",
    ],
  }),
  item({
    name: "a caller's check on a job that has already settled is still free",
    method: "GET",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/check/{{relayGapJobNow}}?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}" },
    pre: [
      ...mint("g113"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'settled check');",
      "relayLog(function (row) { pm.test('settled check: relayed free, as a status check', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(false); pm.expect(row.cost === undefined || row.cost === null, 'no cost: ' + dump).to.be.true; }); });",
      "// The sweeper runs every 10s and logs in batches, so wait past one sweep: a reopened job would be settled again by then.",
      "setTimeout(function () { jobRows(pm.collectionVariables.get('relayGapJobNow'), 1, function (rows) { pm.test('settled check: still one job row', function () { pm.expect(rows.length, JSON.stringify(rows)).to.eql(1); }); }); }, 13000);",
    ],
  }),
  item({
    name: "the settled job's charge reaches /metrics as relay cost carrying the start call's x-bf-dim-region label where that label is configured",
    method: "GET",
    url: "{{baseUrl}}/health",
    helpers: true,
    test: [
      "var RELAY = pm.collectionVariables.get('relayGapJobs');",
      "function scrape(attempt) {",
      "  metricLines('relay_name=\"' + RELAY + '\"', function (all) {",
      "    var lines = all.filter(function (l) { return l.indexOf('bifrost_relay_cost_total{') === 0 && l.indexOf('status_code=\"\"') !== -1; });",
      "    var labelled = lines.filter(function (l) { return l.indexOf('region=\"apac\"') !== -1; });",
      "    var hasRegion = regionRequired || all.some(function (l) { return l.indexOf('region=\"') !== -1; });",
      "    if ((!lines.length || (hasRegion && !labelled.length)) && attempt < 10) { setTimeout(function () { scrape(attempt + 1); }, 2000); return; }",
      "    pm.test('settlement cost series exist for the run-scoped relay', function () { pm.expect(lines.length, all.join('\\n')).to.be.above(0); });",
      "    // The region label exists only when it is a custom label: required when client_config.prometheus_labels names it.",
      "    if (hasRegion) { pm.test('the immediate job\\'s $0.1 carries region apac from its start call', function () { var sum = labelled.reduce(function (s, l) { return s + parseFloat(l.trim().split(' ').pop()); }, 0); pm.expect(near(sum, 0.1), labelled.join('\\n')).to.be.true; }); }",
      "  });",
      "}",
      "var regionRequired = false;",
      "api('GET', '/api/config', undefined, function (err, res, cfg) {",
      "  pm.test('GET /api/config answers 200', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200); });",
      "  regionRequired = ((cfg.client_config || {}).prometheus_labels || []).indexOf('region') !== -1;",
      "  scrape(0);",
      "});",
    ],
  }),
  item({
    name: "unsafe ids: a job id with a space is not tracked, so it is never polled",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/rest/jobs?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"id\":\"has space\"}",
    pre: [
      ...mint("g114"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'unsafe id');",
      "relayLog(function (row) { pm.test('unsafe id: billed its fee, with the row saying why the job was not tracked', function () { var dump = JSON.stringify(row); pm.expect(near(row.cost, 0.01), dump).to.be.true; pm.expect(row.job_status, dump).to.eql('untracked'); pm.expect(row.job_id === undefined || row.job_id === null, dump).to.be.true; pm.expect((row.job_debug || {}).outcome, dump).to.eql('untracked'); pm.expect((row.job_debug || {}).last_error || '', dump).to.include('not safe to poll'); }); });",
    ],
  }),
  item({
    name: "unsafe ids: a job id with ? is not tracked",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/rest/jobs?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"id\":\"job?x=1\"}",
    pre: [
      ...mint("g115"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'unsafe id');",
      "relayLog(function (row) { pm.test('unsafe id: billed its fee, with the row saying why the job was not tracked', function () { var dump = JSON.stringify(row); pm.expect(near(row.cost, 0.01), dump).to.be.true; pm.expect(row.job_status, dump).to.eql('untracked'); pm.expect(row.job_id === undefined || row.job_id === null, dump).to.be.true; pm.expect((row.job_debug || {}).outcome, dump).to.eql('untracked'); pm.expect((row.job_debug || {}).last_error || '', dump).to.include('not safe to poll'); }); });",
    ],
  }),
  item({
    name: "unsafe ids: a job id with # is not tracked",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/rest/jobs?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"id\":\"job#frag\"}",
    pre: [
      ...mint("g116"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'unsafe id');",
      "relayLog(function (row) { pm.test('unsafe id: billed its fee, with the row saying why the job was not tracked', function () { var dump = JSON.stringify(row); pm.expect(near(row.cost, 0.01), dump).to.be.true; pm.expect(row.job_status, dump).to.eql('untracked'); pm.expect(row.job_id === undefined || row.job_id === null, dump).to.be.true; pm.expect((row.job_debug || {}).outcome, dump).to.eql('untracked'); pm.expect((row.job_debug || {}).last_error || '', dump).to.include('not safe to poll'); }); });",
    ],
  }),
  item({
    name: "long ids: a job id of 600 bytes is tracked and settles, as the job tables have no length cap",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobs}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "path", "Content-Type": "application/json" },
    body: "{\"id\":\"{{relayLongId}}\",\"finish_after_ms\":0,\"pages\":2}",
    pre: [
      ...mint("g117"),
      "// The request id is random per run, so two runs in the same millisecond never share a job.",
      "pm.variables.set('relayLongId', ('j'.repeat(600) + pm.variables.get('relayReqId')).slice(-600));",
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'long id');",
      "relayLog(function (row) { pm.test('long id: billed its fee and opened the job under the full id', function () { var dump = JSON.stringify(row); pm.expect(near(row.cost, 0.01), dump).to.be.true; pm.expect(row.job_id, dump).to.eql(pm.variables.get('relayLongId')); pm.expect(row.job_status, dump).to.eql('started'); }); });",
      "jobRows(pm.variables.get('relayLongId'), 1, function (logs) { pm.test('long id: the job was saved and settled under the full id', function () { var dump = JSON.stringify(logs); pm.expect(logs.length, dump).to.eql(1); pm.expect(logs[0].job_id, dump).to.eql(pm.variables.get('relayLongId')); }); });",
    ],
  }),
  item({
    name: "forced fields: a start through a relay that forces a body field opens a job",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobsForced}}/v1/jobs2/start?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "x-kind": "json", "Content-Type": "application/json" },
    body: "{\"finish_after_ms\": 30000}",
    pre: [
      ...mint("g118"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'forced start');",
      "pm.test('forced start: the fixture returned a job id', function () { pm.expect(json().id, pm.response.text()).to.be.a('string'); });",
      "pm.sendRequest({ url: UPSTREAM + '/__relay/hits?tag=' + encodeURIComponent(ID), method: 'GET' }, function (err, res) {",
      "  pm.test('forced start: the forwarded start carries include_usage: true', function () {",
      "    pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200);",
      "    var h = res.json(), sent = {};",
      "    try { sent = JSON.parse(h.last_body || ''); } catch (e) {}",
      "    pm.expect(h.hits, res.text()).to.eql(1);",
      "    pm.expect(sent.include_usage, res.text()).to.eql(true);",
      "  });",
      "});",
      "pm.collectionVariables.set('relayGapJobForced', json().id);",
    ],
  }),
  item({
    name: "forced fields: a JSON status check still matches its template after the relay adds its forced field",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapJobsForced}}/v1/jobs2/check/status-j?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"JobId\": \"{{relayGapJobForced}}\"}",
    pre: [
      ...mint("g119"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'forced check');",
      "relayLog(function (row) { pm.test('forced check: relayed free, as a status check', function () { var dump = JSON.stringify(row); pm.expect(row.billable, dump).to.eql(false); pm.expect(row.cost === undefined || row.cost === null, 'no cost: ' + dump).to.be.true; }); });",
      "// The fixture keeps the last body each tag sent; Bifrost's own polls carry no tag, so this is the caller's check.",
      "pm.sendRequest({ url: UPSTREAM + '/__relay/hits?tag=' + encodeURIComponent(ID), method: 'GET' }, function (err, res) {",
      "  pm.test('forced check: the forwarded status check carries include_usage: true', function () {",
      "    pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200);",
      "    var h = res.json(), sent = {};",
      "    try { sent = JSON.parse(h.last_body || ''); } catch (e) {}",
      "    pm.expect(h.hits, res.text()).to.eql(1);",
      "    pm.expect(sent.include_usage, res.text()).to.eql(true);",
      "    pm.expect(sent.JobId, res.text()).to.eql(pm.collectionVariables.get('relayGapJobForced'));",
      "  });",
      "});",
    ],
  }),
  item({
    name: "[EXPECT-204] cleanup: delete the run-scoped jobs relays",
    method: "DELETE",
    url: "{{baseUrl}}/api/relays/{{relayGapJobs}}",
    headers: { "Content-Type": "application/json" },
    helpers: true,
    test: [
      "expectStatus(204, 'cleanup');",
      "api('DELETE', '/api/relays/' + pm.collectionVariables.get('relayGapJobsForced'), undefined, function (err, res) { pm.test('cleanup forced jobs relay: HTTP 204', function () { pm.expect(err ? String(err) : res.code, err ? String(err) : res.text()).to.eql(204); }); });",
    ],
  }),
]);
