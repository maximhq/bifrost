// Offline checks on the model router wiring generator: run with
//   node --test tests/e2e/api/runners/build-model-router-wiring.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url));
const GENERATOR = join(HERE, "build-model-router-wiring.mjs");

function generate() {
  const out = join(mkdtempSync(join(tmpdir(), "mr-wiring-")), "collection.json");
  execFileSync(process.execPath, [GENERATOR, "--out", out], { stdio: "ignore" });
  return { path: out, collection: JSON.parse(readFileSync(out, "utf8")) };
}

const { collection } = generate();
const scenarios = collection.item.filter((folder) => folder.id !== "setup-clear-providers");
// A create meant to succeed is judged by mutationTest, which accepts a list of statuses; a create
// sent to prove a refusal asserts its status instead and creates nothing to tear down.
const succeeds = (i) => (i.event || []).some((e) => e.listen === "test" && e.script.exec.some((line) => line.startsWith("var acceptable = ")));
const requestsOf = (folder) => folder.item.map((i) => ({ name: i.name, method: i.request.method, path: i.request.url.path.join("/"), body: i.request.body?.raw, headers: i.request.header || [], succeeds: succeeds(i) }));

// The longest e2e_seed_prefix the runner accepts, read from the runner so the two cannot differ.
const RUNNER = readFileSync(join(HERE, "individual", "run-newman-model-router-wiring-tests.sh"), "utf8");
const MAX_SEED_PREFIX = Number(RUNNER.match(/^MAX_SEED_PREFIX=(\d+)$/m)?.[1]);
assert.ok(MAX_SEED_PREFIX > 0, "the runner sets MAX_SEED_PREFIX");

test("every router id fits a router id's 255 characters with the longest run id the runner allows, and needs no encoding in a path", () => {
  // run_id is the seed prefix, an 8-character time and up to 4 random characters, joined by '-'
  // (collectionPrerequest).
  const longestRunID = `${"x".repeat(MAX_SEED_PREFIX)}-${"x".repeat(8)}-${"x".repeat(4)}`;
  for (const folder of scenarios) {
    for (const r of requestsOf(folder).filter((r) => r.method === "POST" && r.path === "api/routing/model-routers")) {
      const id = JSON.parse(r.body).id.replaceAll("{{run_id}}", longestRunID);
      assert.ok(id.length <= 255, `${folder.id}: router id ${id} is ${id.length} characters`);
      assert.match(id, /^[A-Za-z0-9_-]+$/, `${folder.id}: router id ${id} goes unencoded in request paths`);
    }
  }
});

test("every router a scenario creates reads its own run-scoped header, so it never takes another scenario's requests", () => {
  for (const folder of scenarios) {
    for (const r of requestsOf(folder).filter((r) => r.method === "POST" && r.path === "api/routing/model-routers")) {
      const body = JSON.parse(r.body);
      assert.ok(body.routing.cel_expression.startsWith(`headers["x-mr-case"] == "${folder.id}-{{run_id}}"`) || body.routing.cel_expression === "model ==",
        `${folder.id}: router ${body.id} reads ${body.routing.cel_expression}`);
    }
  }
});

test("every scenario tears down each router and provider it creates", () => {
  for (const folder of scenarios) {
    const requests = requestsOf(folder);
    const createdRouters = requests.filter((r) => r.method === "POST" && r.path === "api/routing/model-routers" && r.succeeds).map((r) => JSON.parse(r.body).id);
    const createdProviders = requests.filter((r) => r.method === "POST" && r.path === "api/providers").map((r) => JSON.parse(r.body).provider);
    const cleanups = requests.filter((r) => r.name.startsWith("cleanup:"));
    for (const id of createdRouters) assert.ok(cleanups.some((c) => c.method === "DELETE" && c.path === `api/routing/model-routers/${id}`), `${folder.id}: router ${id} is not torn down`);
    for (const name of createdProviders) assert.ok(cleanups.some((c) => c.method === "DELETE" && c.path === `api/providers/${name}`), `${folder.id}: provider ${name} is not torn down`);
    assert.ok(cleanups.length > 0 && folder.item.at(-1).name.startsWith("cleanup"), `${folder.id}: teardown is not last`);
  }
});

test("only the removed-routes scenario calls the routing rule and Complexity Router routes", () => {
  for (const folder of scenarios) {
    for (const r of requestsOf(folder)) {
      const old = /(^api\/routing\/rules)|(^api\/governance\/routing-rules)|complexity-analyzer/.test(r.path);
      assert.equal(old, folder.id === "removed-routes" && old, `${folder.id}: ${r.method} ${r.path}`);
    }
  }
});

test("every inference request carries the scenario's header unless it is sent to prove a router passes it", () => {
  for (const folder of scenarios) {
    for (const r of requestsOf(folder).filter((r) => r.path.startsWith("v1/"))) {
      const gate = r.headers.find((h) => h.key === "x-mr-case");
      // A request that proves another value is not taken carries one no other scenario's router reads.
      if (gate && /another value of the header/.test(r.name)) assert.equal(gate.value, `${folder.id}-another-value-{{run_id}}`, `${folder.id}: ${r.name}`);
      else if (gate) assert.equal(gate.value, `${folder.id}-{{run_id}}`, `${folder.id}: ${r.name}`);
      else assert.match(r.name, /without the header/, `${folder.id}: ${r.name} sends no x-mr-case header`);
    }
  }
});

test("every generated script parses", () => {
  const walk = (items) => items.flatMap((i) => (i.item ? walk(i.item) : (i.event || []).map((e) => ({ name: i.name, listen: e.listen, source: e.script.exec.join("\n") }))));
  for (const script of [...walk(collection.item), ...(collection.event || []).map((e) => ({ name: "collection", listen: e.listen, source: e.script.exec.join("\n") }))]) {
    assert.doesNotThrow(() => new Function(script.source), `${script.name} (${script.listen})`);
  }
});

test("a hits read with since: last judges only the attempts after the previous read", () => {
  const folder = scenarios.find((f) => f.id === "billing-503-rotation");
  assert.ok(folder, "the billing-503-rotation scenario is generated");
  const script = (name) => {
    const item = folder.item.find((i) => i.name.startsWith(name));
    assert.ok(item, `an item named ${name}`);
    return item.event.find((e) => e.listen === "test").script.exec.join("\n");
  };
  const baseline = script("read the fixture's counts before the first request");
  const perRequest = script("chat request 1: k3 served once");
  const runID = "r1";
  const model = (kind, key) => `upstream-${kind}~billing-503-rotation-${key}-${runID}`;
  const vars = new Map();
  // Runs one read against the fixture's cumulative counts and reports its outcome.
  const read = (source, hits) => {
    const results = [];
    let next = null;
    const pm = {
      response: { json: () => ({ data: [{ hits }] }) },
      collectionVariables: { get: (k) => vars.get(k), set: (k, v) => vars.set(k, v) },
      variables: { get: (k) => (k === "run_id" ? runID : undefined), replaceIn: (s) => s.replaceAll("{{run_id}}", runID) },
      test: (name, fn) => { try { fn(); results.push(true); } catch { results.push(false); } },
      execution: { setNextRequest: (n) => { next = n; } },
    };
    new Function("pm", source)(pm);
    return { passed: results.every(Boolean), next };
  };

  // Counts left by earlier requests are the baseline, not this request's attempts.
  assert.deepEqual(read(baseline, { [model("billing-503", "a-k1")]: 7 }), { passed: true, next: null });
  // One request: k1 tried once, k2 never (an absent count is 0), k3 served once.
  let r = read(perRequest, { [model("billing-503", "a-k1")]: 8, [model("ok", "a-k3")]: 1 });
  assert.deepEqual(r, { passed: true, next: null }, "a valid request passes");
  // The next read compares with the previous one, not with the baseline: k1 at 9 is one more attempt.
  r = read(perRequest, { [model("billing-503", "a-k1")]: 9, [model("billing-503", "a-k2")]: 1, [model("ok", "a-k3")]: 2 });
  assert.deepEqual(r, { passed: true, next: null }, "consecutive reads take differences");
  // A request that tried k1 twice fails and goes to cleanup, though the totals stay small.
  r = read(perRequest, { [model("billing-503", "a-k1")]: 11, [model("billing-503", "a-k2")]: 1, [model("ok", "a-k3")]: 3 });
  assert.equal(r.passed, false, "one billing key tried twice in a request fails");
  assert.match(r.next || "", /^cleanup/, "a failed read selects cleanup");
});
