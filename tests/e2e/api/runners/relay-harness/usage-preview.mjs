// Relay harness cases: the usage preview of saved and unsaved relay configs.
// build-relay-harness.mjs generates the collection from these; an item's name gets the " - relays-e2e" suffix.
import { folder, item, matrix, profileRelayId } from "../lib/relay-harness.mjs";

export const liveMatching = folder("Usage preview: matches a sample the way live traffic is matched",
  "The usage preview resolves . and .. in the sample path as the transport does, and recognizes a caller's status check for one of the relay's jobs, which is relayed free.", [
  item({
    name: "the preview resolves dot segments, so /w/a/../x matches the /w/x route",
    method: "POST",
    url: "{{baseUrl}}/api/relays/usage-preview",
    headers: { "Content-Type": "application/json" },
    body: {
      "config": {
        "name": "harness-preview-dots",
        "base_url": "https://api.example.com",
        "auth": {
          "type": "bearer"
        },
        "usage": {
          "cost_per_request": 0.002
        },
        "routes": [
          {
            "method": "POST",
            "path": "/w/x"
          }
        ]
      },
      "sample": {
        "method": "POST",
        "path": "/w/a/../x",
        "request_body": "{}"
      }
    },
    test: [
      "pm.test('preview dots: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var out = pm.response.json();",
      "pm.test('preview dots: the /w/x route matched and is priced', function () { var dump = JSON.stringify(out); pm.expect(out.route_index, dump).to.eql(0); pm.expect(out.route_allowed, dump).to.eql(true); pm.expect(Math.abs(out.cost - 0.002) < 1e-9, 'cost should be 0.002: ' + dump).to.be.true; });",
    ],
  }),
  item({
    name: "the preview shows a sample matching a job's status check as a free status check",
    method: "POST",
    url: "{{baseUrl}}/api/relays/usage-preview",
    headers: { "Content-Type": "application/json" },
    body: {
      "id": "{{relayJobsId}}",
      "sample": {
        "method": "POST",
        "path": "/v1/textract",
        "headers": {
          "X-Amz-Target": "Textract.GetDocumentAnalysis"
        },
        "request_body": "{\"JobId\":\"job-preview-1\"}",
        "response_body": "{\"JobStatus\":\"IN_PROGRESS\"}"
      }
    },
    pre: profileRelayId("harness-relay-jobs", "relayJobsId"),
    test: [
      "pm.test('preview status check: HTTP 200', function () { pm.expect(pm.response.code, 'expected 200, got: ' + pm.response.text()).to.eql(200); });",
      "var out = pm.response.json();",
      "pm.test('preview status check: allowed, flagged and free', function () { var dump = JSON.stringify(out); pm.expect(out.status_check, dump).to.eql(true); pm.expect(out.route_allowed, dump).to.eql(true); pm.expect(out.billable, dump).to.eql(false); pm.expect(out.cost, dump).to.eql(0); });",
    ],
  }),
]);

export const previewCases = folder("Usage preview: unsaved configs, header matchers, disabled and unmatched routes, blocks, SSE samples and refusals",
  "POST /api/relays/usage-preview prices a sample call against a relay config that is never saved (an unsaved one named harness-relay-gap-preview-unsaved is used throughout; nothing is created). It matches routes as live traffic does, header matchers included, reports a disabled or missing route as not allowed and a non-2xx as not counted, applies block size and minimum to request-side characters, reads an SSE sample's last usage, notes why a part came out empty, and refuses an invalid config, a sample with neither config nor name, an unknown saved relay and a non-JSON response with no content type. Its cases come from a table in runners/lib/relay-harness.mjs.", [
  ...matrix("preview"),
]);
