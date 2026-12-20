// Relay harness cases: streamed relay replies.
// build-relay-harness.mjs generates the collection from these; an item's name gets the " - relays-e2e" suffix.
import { folder, item, mint } from "../lib/relay-harness.mjs";

export const streaming = folder("Streaming: auto, never and always-stream paths, size-priced streams, idle timeout and heartbeats",
  "A run-scoped relay under /v1/program priced at a $0.001 fee plus usage.n x $0.01, with timeout_seconds 3 and stream_idle_timeout_in_seconds 2, streaming.paths [/always/**], and routes left on Auto, set to stream: false, and forced to stream with body_bytes or body_chars pricing. The fixture's events and chunks options write SSE events or plain chunks with pauses. The caller cannot choose streaming (Accept or a stream flag change nothing); a stream is billed when it ends from the last event carrying usage, or by the bytes or characters forwarded; a plain stream is passed through unread; an SSE stream gets comment heartbeats while the upstream is quiet and is cut when it stays quiet past the idle timeout.", [
  item({
    name: "[EXPECT-201] setup: create a run-scoped streaming relay with short timeouts",
    method: "POST",
    url: "{{baseUrl}}/api/relays",
    headers: { "Content-Type": "application/json" },
    body: {
      "name": "{{relayGapStream}}",
      "description": "Created and deleted by the relays-e2e harness",
      "base_url": "http://127.0.0.1:8783/v1/program",
      "credential": {
        "value": "sk-harness-relay-stream"
      },
      "usage": {
        "cost_per_request": 0.001,
        "units_path": "usage.n",
        "cost_per_unit": 0.01
      },
      "network": {
        "timeout_seconds": 3,
        "stream_idle_timeout_in_seconds": 2
      },
      "streaming": {
        "paths": [
          "/always/**"
        ]
      },
      "routes": [
        {
          "method": "POST",
          "path": "/auto"
        },
        {
          "method": "POST",
          "path": "/never",
          "stream": false
        },
        {
          "method": "POST",
          "path": "/always/json"
        },
        {
          "method": "POST",
          "path": "/bytes",
          "stream": true,
          "usage": {
            "units_measure": "body_bytes",
            "cost_per_unit": 0.0001
          }
        },
        {
          "method": "POST",
          "path": "/chars",
          "stream": true,
          "usage": {
            "units_measure": "body_chars",
            "cost_per_unit": 0.0001
          }
        }
      ]
    },
    pre: [
      "pm.collectionVariables.set('relayGapStream', 'harness-relay-gap-stream-' + Date.now());",
    ],
    helpers: true,
    test: [
      "expectStatus(201, 'create');",
    ],
  }),
  item({
    name: "auto streams an upstream event stream, billed from the last event that carries usage, and logs the streamed body",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapStream}}/auto?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"__reply\":{\"events\":[{\"data\":{\"usage\":{\"n\":1}}},{\"data\":{\"delta\":\"x\"},\"delay_ms\":50},{\"data\":{\"usage\":{\"n\":4}}},{\"data\":{\"delta\":\"y\"},\"delay_ms\":50}]}}",
    pre: [
      ...mint("g60"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'auto sse');",
      "pm.test('auto sse: a stream carries Cache-Control no-cache and X-Accel-Buffering no', function () { pm.expect(pm.response.headers.get('Cache-Control')).to.eql('no-cache'); pm.expect(pm.response.headers.get('X-Accel-Buffering')).to.eql('no'); });",
      "pm.test('auto sse: the caller gets Content-Type text/event-stream', function () { pm.expect(pm.response.headers.get('Content-Type') || '').to.include('text/event-stream'); });",
      "var text = pm.response.text();",
      "// The four events as complete frames, each ending in its blank line, in order; SSE comment lines are dropped first.",
      "var sent = ['{\"usage\":{\"n\":1}}', '{\"delta\":\"x\"}', '{\"usage\":{\"n\":4}}', '{\"delta\":\"y\"}'];",
      "pm.test('auto sse: every event reached the caller whole and in order', function () { var framed = text.split('\\n').filter(function (l) { return l.charAt(0) !== ':'; }).join('\\n'); var want = sent.map(function (d) { return 'data: ' + d + '\\n\\n'; }).join(''); pm.expect(framed, text).to.eql(want); });",
      "relayLog(function (row) { pm.test('auto sse: Relay Logs row', function () { var dump = JSON.stringify(row);",
      "  pm.expect(row.streamed, dump).to.eql(true);",
      "  pm.expect(near(row.units, 4), 'units should be 4: ' + dump).to.be.true;",
      "  pm.expect(near(row.cost, 0.041), 'cost should be 0.041: ' + dump).to.be.true;",
      "}); });",
      "relayLog(function (row) { api('GET', '/api/relay-logs/' + row.id, undefined, function (err, res, detail) { pm.test('auto sse: the row details keep the streamed body as sent', function () { pm.expect(err ? String(err) : res.code).to.eql(200); pm.expect(detail.response_body, res.text()).to.eql(text); }); }); });",
    ],
  }),
  item({
    name: "stream false buffers an event stream, which is not JSON, so only the fee is charged",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapStream}}/never?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"__reply\":{\"events\":[{\"data\":{\"usage\":{\"n\":5}}}]}}",
    pre: [
      ...mint("g61"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'never');",
      "pm.test('never: the event arrived whole', function () { pm.expect(pm.response.text()).to.eql('data: {\"usage\":{\"n\":5}}\\n\\n'); });",
      "relayLog(function (row) { pm.test('never: Relay Logs row', function () { var dump = JSON.stringify(row);",
      "  pm.expect(row.streamed, dump).to.eql(false);",
      "  pm.expect(near(row.cost, 0.001), 'cost should be 0.001: ' + dump).to.be.true;",
      "}); });",
    ],
  }),
  item({
    name: "an always-stream path streams a JSON reply unread, so only the fee is charged",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapStream}}/always/json?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"__reply\":{\"body\":{\"usage\":{\"n\":2},\"data\":[]}}}",
    pre: [
      ...mint("g62"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'always path');",
      "pm.test('always path: a stream carries Cache-Control no-cache and X-Accel-Buffering no', function () { pm.expect(pm.response.headers.get('Cache-Control')).to.eql('no-cache'); pm.expect(pm.response.headers.get('X-Accel-Buffering')).to.eql('no'); });",
      "pm.test('always path: the JSON arrived unchanged', function () { pm.expect(json().usage.n, pm.response.text()).to.eql(2); });",
      "relayLog(function (row) { pm.test('always path: Relay Logs row', function () { var dump = JSON.stringify(row);",
      "  pm.expect(row.streamed, dump).to.eql(true);",
      "  pm.expect(near(row.cost, 0.001), 'cost should be 0.001: ' + dump).to.be.true;",
      "  pm.expect(row.units === undefined || row.units === null, dump).to.be.true;",
      "}); });",
    ],
  }),
  item({
    name: "a caller asking for a stream with Accept and a stream flag still gets a JSON reply buffered and priced",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapStream}}/auto?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json", "Accept": "text/event-stream" },
    body: "{\"stream\":true,\"__reply\":{\"body\":{\"usage\":{\"n\":2},\"data\":[]}}}",
    pre: [
      ...mint("g63"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'caller asks to stream');",
      "relayLog(function (row) { pm.test('caller asks to stream: Relay Logs row', function () { var dump = JSON.stringify(row);",
      "  pm.expect(row.streamed, dump).to.eql(false);",
      "  pm.expect(near(row.cost, 0.021), 'cost should be 0.021: ' + dump).to.be.true;",
      "}); });",
    ],
  }),
  item({
    name: "a forced stream priced by body_bytes bills the 20 bytes it forwarded",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapStream}}/bytes?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"__reply\":{\"body\":\"0123456789abcdefghij\",\"content_type\":\"audio/mpeg\"}}",
    pre: [
      ...mint("g64"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'stream bytes');",
      "pm.test('stream bytes: the caller received the 20 bytes the fixture sent', function () { pm.expect(pm.response.text()).to.eql('0123456789abcdefghij'); });",
      "relayLog(function (row) { pm.test('stream bytes: Relay Logs row', function () { var dump = JSON.stringify(row);",
      "  pm.expect(row.streamed, dump).to.eql(true);",
      "  pm.expect(near(row.units, 20), 'units should be 20: ' + dump).to.be.true;",
      "  pm.expect(near(row.cost, 0.003), 'cost should be 0.003: ' + dump).to.be.true;",
      "}); });",
    ],
  }),
  item({
    name: "a 3 MiB stream priced by body_bytes is forwarded and billed whole while its row keeps only the first MiB",
    method: "GET",
    url: "{{baseUrl}}/health",
    pre: [
      ...mint("g64big"),
    ],
    helpers: true,
    test: [
      "// Three 1 MiB chunks; summary mode keeps the reply out of the report.",
      "var MIB = new Array(1048577).join('q');",
      "var spec = { url: BASE + '/relay/' + pm.collectionVariables.get('relayGapStream') + '/bytes?tag=' + encodeURIComponent(ID), headers: { 'Content-Type': 'application/json', 'x-request-id': ID }, json: { __reply: { content_type: 'audio/mpeg', chunks: [{ data: MIB, repeat: 3 }] } }, summary: true };",
      "pm.sendRequest({ url: UPSTREAM + '/__relay/send', method: 'POST', header: { 'Content-Type': 'application/json' }, body: { mode: 'raw', raw: JSON.stringify(spec) } }, function (err, res) {",
      "  pm.test('3 MiB stream: the fixture client answered 200', function () { pm.expect(err ? String(err) : res.code, err ? '' : res.text()).to.eql(200); });",
      "  if (err || res.code !== 200) { return; }",
      "  var out = res.json();",
      "  pm.test('3 MiB stream: the caller received every byte', function () { pm.expect(out.status, JSON.stringify(out)).to.eql(200); pm.expect(out.bytes, JSON.stringify(out)).to.eql(3145728); });",
      "  relayLog(function (row) {",
      "    var body = row.response_body || '';",
      "    var dump = JSON.stringify({ streamed: row.streamed, units: row.units, bytes_out: row.bytes_out, response_body_bytes: body.length, head: body.slice(0, 80), tail: body.slice(-200) });",
      "    pm.test('3 MiB stream: every byte is metered', function () { pm.expect(row.streamed, dump).to.eql(true); pm.expect(near(row.units, 3145728), 'units should be 3145728: ' + dump).to.be.true; pm.expect(row.bytes_out, dump).to.eql(3145728); });",
      "    pm.test('3 MiB stream: the row keeps the first MiB of the body and notes the rest was cut', function () { pm.expect(body.length, dump).to.be.at.most(1048576 + 256); pm.expect(body.slice(0, 1048576) === MIB, 'the first MiB is not the reply: ' + dump).to.be.true; pm.expect(body.slice(1048576), dump).to.eql('\\n<response truncated: first 1048576 of 3145728 bytes kept>'); });",
      "  });",
      "});",
    ],
  }),
  item({
    name: "a plain audio stream priced by body_chars counts characters, not bytes: 10 characters in 12 bytes",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapStream}}/chars?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"__reply\":{\"content_type\":\"audio/mpeg\",\"chunks\":[{\"data\":\"héllo\"},{\"data\":\"wörld\",\"delay_ms\":100}]}}",
    pre: [
      ...mint("g65"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'stream chars');",
      "relayLog(function (row) { pm.test('stream chars: Relay Logs row', function () { var dump = JSON.stringify(row);",
      "  pm.expect(row.streamed, dump).to.eql(true);",
      "  pm.expect(near(row.units, 10), 'units should be 10: ' + dump).to.be.true;",
      "  pm.expect(row.bytes_out, dump).to.eql(12);",
      "  pm.expect(near(row.cost, 0.002), 'cost should be 0.002: ' + dump).to.be.true;",
      "}); });",
    ],
  }),
  item({
    name: "an event stream that pauses within the idle timeout ends normally, with SSE heartbeat comments filling the pauses",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapStream}}/auto?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"__reply\":{\"events\":[{\"data\":{\"delta\":\"a\"}},{\"data\":{\"usage\":{\"n\":2}},\"delay_ms\":1500},{\"data\":{\"usage\":{\"n\":3}},\"delay_ms\":1500}]}}",
    pre: [
      ...mint("g66"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'heartbeat');",
      "var text = pm.response.text();",
      "pm.test('heartbeat: a comment line kept the quiet stream alive between events', function () { var firstEnd = text.indexOf('\\n', text.indexOf('data: ')); var hb = text.indexOf(': heartbeat\\n', firstEnd); pm.expect(firstEnd > 0 && hb > firstEnd && hb < text.lastIndexOf('data: '), text).to.be.true; pm.expect(text.split('data: ').length - 1, text).to.eql(3); });",
      "relayLog(function (row) { pm.test('heartbeat: Relay Logs row', function () { var dump = JSON.stringify(row);",
      "  pm.expect(row.status, dump).to.eql('success');",
      "  pm.expect(near(row.cost, 0.031), 'cost should be 0.031: ' + dump).to.be.true;",
      "}); });",
    ],
  }),
  item({
    name: "a plain JSON stream never gets heartbeat comments, so its bytes stay valid JSON",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapStream}}/always/json?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"__reply\":{\"chunks\":[{\"data\":\"{\\\"data\\\":[],\\\"usage\\\":\"},{\"data\":\"{\\\"n\\\":2}}\",\"delay_ms\":1500}]}}",
    pre: [
      ...mint("g67"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'no heartbeat');",
      "pm.test('no heartbeat: the reply is exactly the two chunks', function () { pm.expect(pm.response.text()).to.eql('{\"data\":[],\"usage\":{\"n\":2}}'); });",
      "relayLog(function (row) { pm.test('no heartbeat: the Relay Logs row says the reply was streamed', function () { pm.expect(row.streamed, JSON.stringify(row)).to.eql(true); }); });",
    ],
  }),
  item({
    name: "an event stream quiet past stream_idle_timeout_in_seconds is cut, logged as an error naming the setting, and billed for what it reported",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapStream}}/auto?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"__reply\":{\"events\":[{\"data\":{\"usage\":{\"n\":1}}},{\"data\":{\"usage\":{\"n\":2}},\"delay_ms\":2500}]}}",
    pre: [
      ...mint("g68"),
    ],
    helpers: true,
    test: [
      "expectStatus(200, 'idle timeout');",
      "pm.test('idle timeout: the caller got the first event and not the late one', function () { var text = pm.response.text(); pm.expect(text, text).to.include('\"n\":1'); pm.expect(text, text).to.not.include('\"n\":2'); });",
      "relayLog(function (row) { pm.test('idle timeout: Relay Logs row', function () { var dump = JSON.stringify(row);",
      "  pm.expect(row.status, dump).to.eql('error');",
      "  pm.expect(row.streamed, dump).to.eql(true);",
      "  pm.expect(((row.error_details || {}).error || {}).message || '', dump).to.include('stream_idle_timeout_in_seconds');",
      "  pm.expect(near(row.cost, 0.011), 'cost should be 0.011: ' + dump).to.be.true;",
      "}); });",
    ],
  }),
  item({
    name: "[EXPECT-504] a stream whose upstream takes longer than timeout_seconds to start is refused with that setting's message",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapStream}}/auto?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"__reply\":{\"delay_ms\":4000,\"events\":[{\"data\":{\"usage\":{\"n\":1}}}]}}",
    pre: [
      ...mint("g69"),
    ],
    helpers: true,
    test: [
      "expectStatus(504, 'slow start');",
      "pm.test('slow start: the message names timeout_seconds and its value', function () { pm.expect(errMsg(), pm.response.text()).to.include('did not answer within 3 seconds; raise timeout_seconds'); });",
    ],
  }),
  item({
    name: "[EXPECT-500] an upstream error on an event stream is streamed as sent, logged as an error and not charged",
    method: "POST",
    url: "{{baseUrl}}/relay/{{relayGapStream}}/auto?tag={{relayReqId}}",
    headers: { "x-request-id": "{{relayReqId}}", "Content-Type": "application/json" },
    body: "{\"__reply\":{\"status\":500,\"events\":[{\"data\":{\"usage\":{\"n\":5}}}]}}",
    pre: [
      ...mint("g70"),
    ],
    helpers: true,
    test: [
      "expectStatus(500, 'error stream');",
      "pm.test('error stream: the caller received the error event as sent', function () { pm.expect(pm.response.text()).to.eql('data: {\"usage\":{\"n\":5}}\\n\\n'); });",
      "relayLog(function (row) { pm.test('error stream: Relay Logs row', function () { var dump = JSON.stringify(row);",
      "  pm.expect(row.streamed, dump).to.eql(true);",
      "  pm.expect(row.status, dump).to.eql('error');",
      "  pm.expect(row.cost === undefined || row.cost === null, 'no cost: ' + dump).to.be.true;",
      "}); });",
    ],
  }),
  item({
    name: "[EXPECT-204] cleanup: delete the run-scoped streaming relay",
    method: "DELETE",
    url: "{{baseUrl}}/api/relays/{{relayGapStream}}",
    headers: { "Content-Type": "application/json" },
    helpers: true,
    test: [
      "expectStatus(204, 'cleanup');",
    ],
  }),
]);
