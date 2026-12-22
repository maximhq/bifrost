// Checks for relay-harness.mjs and the collection build-relay-harness.mjs writes from it.
//   node --test tests/e2e/api/runners/lib/relay-harness.test.mjs
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { routeScriptCallsThroughSetupToken } from "./setup-token.mjs";
import { COLLECTION_TEST, FIXTURE_PORT, HELPERS, MISSING_RELAY_ID, PREVIEW_CASES, RELAY_MATRIX_BLOCKS, SUFFIX, VALIDATION_RULES, buildBlock, folder, item, keepRelayId, matrix, profileRelayId, retargetFixture, sq } from "./relay-harness.mjs";

const BUILD = new URL("../build-relay-harness.mjs", import.meta.url).pathname;
const requests = (items, out = []) => {
  for (const i of items) i.item ? requests(i.item, out) : out.push(i);
  return out;
};
const testScript = (req) => req.event.find((e) => e.listen === "test").script.exec;

// Builds the collection into a temp file and returns it parsed.
function build(args = [], env = {}) {
  const dir = fs.mkdtempSync(path.join(tmpdir(), "relay-harness-"));
  try {
    const out = path.join(dir, "relay-harness.json");
    execFileSync("node", [BUILD, "--out", out, ...args], { stdio: "pipe", env: { ...process.env, ...env } });
    return JSON.parse(fs.readFileSync(out, "utf8"));
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

const built = build();

test("every request is named with the suffix, and names are unique", () => {
  const names = requests(built.item).map((r) => r.name);
  for (const n of names) assert.ok(n.endsWith(SUFFIX), n);
  assert.equal(new Set(names).size, names.length);
});

test("each table block is in the collection once, in its order", () => {
  const names = requests(built.item).map((r) => r.name);
  for (const b of RELAY_MATRIX_BLOCKS) {
    const rows = buildBlock(b).map((r) => r.name);
    const at = names.indexOf(rows[0]);
    assert.ok(at >= 0, `block ${b.tag} missing`);
    assert.deepEqual(names.slice(at, at + rows.length), rows, `block ${b.tag} is split or reordered`);
  }
  const folderOf = (tag) => built.item.find((f) => f.item.some((i) => i.name === matrix(tag)[0].name));
  assert.equal(folderOf("invalid").item.length, VALIDATION_RULES.length);
  assert.equal(folderOf("preview").item.length, PREVIEW_CASES.length);
});

test("the collection carries its own status gate, setup token and variables", () => {
  assert.deepEqual(built.event.map((e) => e.listen), ["prerequest", "test"]);
  assert.match(built.event[0].script.exec.join("\n"), /X-Bifrost-Setup-Token/);
  assert.deepEqual(built.event[1].script.exec, COLLECTION_TEST);
  assert.deepEqual(built.variable.map((v) => v.key), ["baseUrl", "setupToken"]);
});

test("item puts the helpers on top only when asked, and builds the url and body", () => {
  const plain = item({ name: "a", method: "POST", url: "{{baseUrl}}/relay/r/v1/echo?tag={{relayReqId}}", headers: { "x-request-id": "{{relayReqId}}" }, body: { q: 1 }, test: ["x();"] });
  assert.equal(plain.name, "a" + SUFFIX);
  assert.deepEqual(testScript(plain), ["x();"]);
  assert.deepEqual(plain.request.url.path, ["relay", "r", "v1", "echo"]);
  assert.deepEqual(plain.request.url.query, [{ key: "tag", value: "{{relayReqId}}" }]);
  assert.equal(plain.request.body.raw, '{\n  "q": 1\n}');
  assert.equal(plain.event.length, 1, "no prerequest without pre lines");
  const helped = item({ name: "b", method: "GET", url: "{{baseUrl}}/health", pre: ["p();"], test: ["x();"], helpers: true, noRedirect: true });
  assert.deepEqual(testScript(helped), [...HELPERS, "x();"]);
  assert.deepEqual(helped.protocolProfileBehavior, { followRedirects: false });
  assert.deepEqual(folder("f", "d", [plain]), { name: "f", description: "d", item: [plain] });
});

test("the helpers' own calls still get the setup token", () => {
  const c = { item: [item({ name: "a", method: "GET", url: "{{baseUrl}}/health", test: ["relayLog(function () {});"], helpers: true })] };
  routeScriptCallsThroughSetupToken(c, "setupToken");
  const src = testScript(c.item[0]).join("\n");
  assert.ok(!/(^|[^.\w])pm\.sendRequest\(\{ url: BASE/m.test(src), "helper calls were not routed");
  assert.match(src, /__bfSend\(\{ url: BASE \+ '\/api\/relay-logs/);
});

test("every script parses, and no table row skips its assertions on an error status", () => {
  for (const req of requests(built.item)) for (const e of req.event) assert.doesNotThrow(() => new Function("pm", e.script.exec.join("\n")), req.name);
  for (const b of RELAY_MATRIX_BLOCKS) {
    for (const req of buildBlock(b)) {
      const src = testScript(req).join("\n");
      assert.ok(!/if \([^)]*pm\.response\.code[^)]*\)\s*\{\s*return/.test(src), `early return in ${req.name}`);
      // A fixture-client row checks the relay's status inside its callback.
      assert.match(src, /expectStatus\(\d{3}, |pm\.expect\(out\.status, .*?\)\.to\.eql\(200\)/, req.name);
    }
  }
});

test("a table row's [EXPECT-NNN] tag matches the status it asserts", () => {
  for (const b of RELAY_MATRIX_BLOCKS) {
    for (const req of buildBlock(b)) {
      const tag = req.name.match(/^\[EXPECT-(\d{3})\]/);
      const asserted = testScript(req).join("\n").match(/expectStatus\((\d{3}), /);
      if (!asserted) continue; // a fixture-client row asserts inside its callback
      assert.equal(tag ? tag[1] : "200", asserted[1], req.name);
    }
  }
});

test("each validation rule posts JSON that differs from the valid base", () => {
  const bodies = matrix("invalid").map((r) => r.request.body.raw);
  for (const raw of bodies) assert.doesNotThrow(() => JSON.parse(raw.replace(/\b1e400\b/, "1")));
  assert.equal(new Set(bodies).size, bodies.length);
  assert.ok(bodies.some((b) => /"n": 1e400/.test(b)), "the out-of-range number is written bare");
});

// Text holding every character a quoted script string or an inline script can read specially.
const TRICKY = "it's \\ </script> \"q\" a\u2028b\u2029c\nd";

// Runs one generated test script against a stand-in pm that answers every call at once, and
// returns the pm.test titles and the values passed to pm.expect(...).to.include / .to.eql.
function runScript(src) {
  const titles = [];
  const values = [];
  const chain = { to: { include: (v) => values.push(v), eql: (v) => values.push(v), equal: (v) => values.push(v), be: { true: true, a: () => {} }, not: { include: () => {} } } };
  const res = { code: 200, text: () => "{}", json: () => ({ logs: [{ kind: "call" }], hits: 0 }) };
  const expect = () => chain;
  expect.fail = () => {};
  const pm = {
    test: (title, fn) => {
      titles.push(title);
      // As in Postman, a callback that throws fails its own test and the script goes on.
      try {
        fn();
      } catch {}
    },
    expect,
    response: { code: 200, text: () => "{}", json: () => ({}), headers: { get: () => undefined } },
    variables: { get: () => "", set: () => {} },
    collectionVariables: { get: () => "" },
    sendRequest: (_req, cb) => cb(null, res),
  };
  new Function("pm", "setTimeout", src)(pm, (fn) => fn());
  return { titles, values };
}

// The row with every text a table block writes into its scripts replaced by TRICKY.
function trickyRow(row) {
  if (Array.isArray(row)) return [row[0], row[1], TRICKY];
  const r = { ...row };
  if (r.label !== undefined) r.label = TRICKY;
  for (const k of ["route", "upstreamPath", "refused"]) if (r[k] !== undefined) r[k] = TRICKY;
  if (r.error) r.error = typeof r.error === "string" ? TRICKY : [r.error[0], TRICKY];
  return r;
}

test("sq writes a single-quoted literal that evaluates to the same text and holds no script-special character", () => {
  for (const s of [TRICKY, "plain", "", "'", "\\", "<!--", "\u2028\u2029"]) {
    const out = sq(s);
    assert.equal(new Function(`return ${out};`)(), s, out);
    assert.ok(!/[<\u2028\u2029\n\r]/.test(out), out);
  }
  assert.equal(sq("route ids"), "'route ids'");
});

test("a table row's labels and expected texts reach its script as the same values, whatever characters they hold", () => {
  for (const b of RELAY_MATRIX_BLOCKS) {
    for (const [i, row] of b.rows.entries()) {
      for (const req of [b.build(trickyRow(row), `${b.tag}${i + 1}`, i)]) {
        const src = testScript(req).join("\n");
        assert.ok(!src.includes("</script") && !/[\u2028\u2029]/.test(src), `${req.name}: raw script-special text`);
        const { titles, values } = runScript(src);
        if (row.label !== undefined) assert.ok(titles.some((t) => t.startsWith(`${TRICKY}: `)), `${req.name}: ${JSON.stringify(titles)}`);
        if (Array.isArray(row) || row.refused || row.error) assert.ok(values.includes(TRICKY), `${req.name}: ${JSON.stringify(values)}`);
        if (row.route) assert.ok(titles.includes(`${TRICKY}: the ${TRICKY} route priced the call`), `${req.name}: ${JSON.stringify(titles)}`);
      }
    }
  }
});

test("a row whose status, cost or units is not a number fails the generator, naming the row and field", () => {
  const pricing = RELAY_MATRIX_BLOCKS.find((b) => b.tag === "price");
  const routing = RELAY_MATRIX_BLOCKS.find((b) => b.tag === "route");
  const preview = RELAY_MATRIX_BLOCKS.find((b) => b.tag === "preview");
  const priced = pricing.rows.find((r) => r.cost !== undefined && r.units !== undefined);
  const bad = [
    [pricing, { ...priced, cost: "0.01); pm.test('x'" }, /has cost "0\.01\); pm\.test\('x'", which must be a finite number/],
    [pricing, { ...priced, units: "2" }, /has units "2"/],
    [pricing, { ...priced, status: "200" }, /has status "200", which must be an HTTP status code/],
    [routing, { ...routing.rows.find((r) => r.status), status: 4040 }, /has status 4040/],
    [routing, { ...routing.rows.find((r) => r.route), cost: Infinity }, /has cost Infinity/],
    [preview, { ...preview.rows[0], status: null }, /has status null/],
  ];
  for (const [block, row, want] of bad) assert.throws(() => buildBlock({ ...block, rows: [row] }), want, `${block.tag}: ${row.name}`);
  // null cost and units mean none is expected, and stay accepted.
  assert.doesNotThrow(() => buildBlock({ ...pricing, rows: [{ ...priced, cost: null, units: null }] }));
});

test("another fixture port moves every case, and the default changes nothing", () => {
  assert.equal(retargetFixture(built, FIXTURE_PORT), built);
  const moved = build(["--fixture-port", "8799"]);
  const text = JSON.stringify(moved);
  assert.ok(!text.includes(`127.0.0.1:${FIXTURE_PORT}`));
  assert.equal(text.split("127.0.0.1:8799").length, JSON.stringify(built).split(`127.0.0.1:${FIXTURE_PORT}`).length);
});

// The one request that sends a relay's name where the management API takes its id, to show it finds nothing.
const NAME_IN_PLACE_OF_ID = "[EXPECT-404] the relay's name in place of its id finds no relay" + SUFFIX;

test("every management call names a relay by its id, and every grant written names it by relay_id", () => {
  for (const req of requests(built.item)) {
    const segment = (req.request.url.raw.match(/\/api\/relays\/([^?]+)/) || [])[1];
    if (segment && !["usage-preview", "openapi-spec"].includes(segment) && req.name !== NAME_IN_PLACE_OF_ID) {
      assert.ok(/^\{\{\w+Id\}\}$/.test(segment) || segment === MISSING_RELAY_ID, `${req.name}: /api/relays/${segment}`);
    }
    const text = [req.request.body?.raw || "", ...req.event.flatMap((e) => e.script.exec)].join("\n");
    for (const [, target] of text.matchAll(/'\/api\/relays\/' \+ ([^,]*)/g)) assert.match(target, /Id\b|\.id\b|\bRID\b/, `${req.name}: a script call to /api/relays/ + ${target}`);
    assert.ok(!/[{,]\s*"?relay_name"?\s*:/.test(text), `${req.name}: writes a grant by relay_name`);
  }
  assert.ok(requests(built.item).some((r) => r.name === NAME_IN_PLACE_OF_ID));
});

// Runs pre-request lines against a stand-in pm whose list call answers with relays, and returns
// the URLs it was asked for and the collection variables it ends with.
function runLookup(lines, relays, vars = {}) {
  const urls = [];
  const pm = {
    variables: { get: (k) => (k === "baseUrl" ? "http://gw" : undefined) },
    collectionVariables: { get: (k) => vars[k], set: (k, v) => (vars[k] = v) },
    sendRequest: (req, cb) => {
      urls.push(req.url);
      cb(null, { code: 200, text: () => "", json: () => ({ relays }) });
    },
    test: (_title, fn) => fn(),
    expect: () => ({ to: { be: { a: () => ({ and: { not: { empty: true } } }) } } }),
  };
  new Function("pm", lines.join("\n"))(pm);
  return { urls, vars };
}

test("a relay of the config profile is looked up once, by its exact name among the search matches", () => {
  const lines = profileRelayId("harness-relay-routes", "relayRoutesId");
  const near = { name: "harness-relay-routes-copy", id: "id-copy" };
  const exact = { name: "harness-relay-routes", id: "id-exact" };
  const first = runLookup(lines, [near, exact]);
  assert.deepEqual(first.urls, ["http://gw/api/relays?search=harness-relay-routes"]);
  assert.equal(first.vars.relayRoutesId, "id-exact");
  const again = runLookup(lines, [exact], { relayRoutesId: "id-kept" });
  assert.deepEqual(again.urls, [], "a kept id is not looked up again");
  assert.equal(again.vars.relayRoutesId, "id-kept");
  assert.equal(runLookup(lines, [near]).vars.relayRoutesId, undefined, "no exact match keeps nothing");
});

test("a relay create keeps the id only its 201 answer carries", () => {
  const run = (code, body) => {
    const vars = {};
    new Function("pm", keepRelayId("relayXId"))({ response: { code, json: () => body }, collectionVariables: { set: (k, v) => (vars[k] = v) } });
    return vars;
  };
  assert.deepEqual(run(201, { id: "abc" }), { relayXId: "abc" });
  assert.deepEqual(run(409, { id: "abc" }), {});
});

test("FOLDERS keeps only the named folders and refuses an unknown one", () => {
  const some = build([], { FOLDERS: "Access|Routing" });
  assert.deepEqual(some.item.map((f) => f.name.split(":")[0]), ["Access", "Routing"]);
  assert.throws(() => build([], { FOLDERS: "No such folder" }));
});
