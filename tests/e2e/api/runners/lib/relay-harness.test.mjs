// Checks for relay-harness.mjs and the collection build-relay-harness.mjs writes from it.
//   node --test tests/e2e/api/runners/lib/relay-harness.test.mjs
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { routeScriptCallsThroughSetupToken } from "./setup-token.mjs";
import { COLLECTION_TEST, FIXTURE_PORT, HELPERS, PREVIEW_CASES, RELAY_MATRIX_BLOCKS, SUFFIX, VALIDATION_RULES, buildBlock, folder, item, matrix, retargetFixture } from "./relay-harness.mjs";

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

test("another fixture port moves every case, and the default changes nothing", () => {
  assert.equal(retargetFixture(built, FIXTURE_PORT), built);
  const moved = build(["--fixture-port", "8799"]);
  const text = JSON.stringify(moved);
  assert.ok(!text.includes(`127.0.0.1:${FIXTURE_PORT}`));
  assert.equal(text.split("127.0.0.1:8799").length, JSON.stringify(built).split(`127.0.0.1:${FIXTURE_PORT}`).length);
});

test("FOLDERS keeps only the named folders and refuses an unknown one", () => {
  const some = build([], { FOLDERS: "Access|Routing" });
  assert.deepEqual(some.item.map((f) => f.name.split(":")[0]), ["Access", "Routing"]);
  assert.throws(() => build([], { FOLDERS: "No such folder" }));
});
