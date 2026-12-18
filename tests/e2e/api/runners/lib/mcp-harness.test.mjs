// Checks for mcp-harness.mjs: the shapes other collection builders rely on.
//   node --test tests/e2e/api/runners/lib/mcp-harness.test.mjs

import { test } from "node:test";
import { fileURLToPath } from "node:url";
import assert from "node:assert/strict";
import { A, AUTH, CHAOS, MCP_ACCEPT, O, PU_FLOWS, asServer, clientState, consentAs, credKind, credStatus, displayLit, flowStart, folder, identityCalls, identityCallsAre, lit, locationEnds, mockPost, puConnect, request, rpc, rpcError, rpcResultEquals, schemasLack, statusIs, toolNamesAre, toolNamesInList, toolResultError, vkCreate } from "./mcp-harness.mjs";

test("request defaults to the base URL, the admin header and JSON bodies", () => {
  const item = request("T-01", "create a thing", "POST", "/api/things", { body: { a: 1 }, asserts: [A.status(200)] });
  assert.equal(item.name, "T-01 create a thing");
  assert.equal(item.request.url, "{{base_url}}/api/things");
  assert.deepEqual(item.request.header, [AUTH, { key: "Content-Type", value: "application/json" }]);
  assert.equal(item.request.body.raw, '{"a":1}');
  const exec = item.event.find((e) => e.listen === "test").script.exec;
  assert.equal(exec[0], 'pm.test("T-01 create a thing: status is 200", function () {');
  assert.equal(item.protocolProfileBehavior, undefined);
});

test("request takes another base, no auth, raw bodies, a prerequest and request behaviour", () => {
  const item = request("T-02", "probe", "GET", "/mcp", { base: "{{other_url}}", noAuth: true, raw: "{{body}}", pre: ["var x = 1;"], noRedirect: true, noCookies: true, headers: [MCP_ACCEPT] });
  assert.equal(item.request.url, "{{other_url}}/mcp");
  assert.deepEqual(item.request.header, [{ key: "Content-Type", value: "application/json" }, MCP_ACCEPT]);
  assert.equal(item.request.body.raw, "{{body}}");
  assert.deepEqual(item.event[0], { listen: "prerequest", script: { type: "text/javascript", exec: ["var x = 1;"] } });
  assert.deepEqual(item.protocolProfileBehavior, { followRedirects: false, disableCookies: true });
});

test("a skipped assertion is reported as skipped", () => {
  const exec = request("T-03", "known issue", "GET", "/x", { asserts: [A.skip(A.status(200))] }).event[0].script.exec;
  assert.equal(exec[0], 'pm.test.skip("T-03 known issue: status is 200 (skipped: known issue)", function () {');
});

test("rpc, mockPost and vkCreate address the gateway, the fleet and governance", () => {
  const r = rpc("T-04", "list tools", { jsonrpc: "2.0", id: 1, method: "tools/list" });
  assert.equal(r.request.url, "{{base_url}}/mcp");
  assert.ok(!r.request.header.includes(AUTH));
  const m = mockPost("T-04", "alpha", "faults", "slow alpha", { faults: { latency: "5s" } });
  assert.equal(m.request.url, `${CHAOS}/control/alpha/faults`);
  assert.ok(!m.request.header.includes(AUTH));
  const v = vkCreate("T-04", "create a key", { name: "k" }, "t04_key");
  const exec = v.event[0].script.exec.join("\n");
  assert.ok(exec.includes(`pm.collectionVariables.set("t04_key_id", pm.response.json().virtual_key.id);`));
  assert.ok(exec.includes(`pm.collectionVariables.set("t04_key", pm.response.json().virtual_key.value);`));
});

test("folder groups items under a name and description", () => {
  assert.deepEqual(folder("T-05 a test", "Setup: none.", []), { name: "T-05 a test", description: "Setup: none.", item: [] });
});

test("the upstream OAuth helpers address the mock's consent, Bifrost's per-user flows and the identity counters", () => {
  const c = consentAs("T-06", "consent as alice", "srv", "alice");
  assert.equal(c.request.url, "{{srv_au}}&login_hint=alice");
  assert.deepEqual(c.protocolProfileBehavior, { followRedirects: false, disableCookies: true });
  assert.ok(c.event[0].script.exec.includes("pm.collectionVariables.set('srv_cb', pm.response.headers.get('Location'));"));
  const f = flowStart("T-06", "start the flow", "f1");
  assert.equal(f.request.url, `{{base_url}}${PU_FLOWS}{{f1}}/start`);
  const connect = puConnect("T-06", "srv");
  assert.deepEqual(connect.map((i) => i.name.replace("T-06 ", "")).slice(-4), [
    "setup: create the per-user OAuth client",
    "setup: consent for the per-user OAuth client as admin",
    "setup: follow the callback for the per-user OAuth client",
    "setup: complete the per-user OAuth client",
  ]);
  assert.equal(identityCalls("alice", 2).title, "calls_by_identity[alice] is 2");
});

// runAssertion runs an assertion's ES5 lines against a tools/list answer, with an expect that supports the
// chains these lines use (property, an, not.property); a failed expectation throws.
const runAssertion = (assertion, tools) => {
  const expect = (value, msg) => {
    const fail = (what) => { throw new Error(`${msg}: ${what}`); };
    const has = (k) => value !== null && typeof value === "object" && Object.prototype.hasOwnProperty.call(value, k);
    return { to: {
      have: { property: (k) => { if (!has(k)) fail(`missing ${k}`); } },
      be: { an: (type) => { if (type !== "object" || value === null || typeof value !== "object" || Array.isArray(value)) fail(`not an ${type}`); } },
      not: { have: { property: (k) => { if (has(k)) fail(`has ${k}`); } } },
    } };
  };
  const pm = { expect, response: { json: () => ({ result: { tools } }) } };
  new Function("pm", assertion.body.join("\n"))(pm);
};

test("schemasLack fails when a named tool or its schema is missing, not only when it takes the argument", () => {
  const check = schemasLack(["chat", "responses"], ["stream", "stream_options"]);
  const tool = (name, properties) => ({ name, inputSchema: { type: "object", properties } });
  runAssertion(check, [tool("chat", { model: {} }), tool("responses", undefined)]);
  assert.throws(() => runAssertion(check, [tool("chat", { model: {} })]), /responses.*missing responses/);
  assert.throws(() => runAssertion(check, [tool("chat", { model: {} }), { name: "responses" }]), /responses inputSchema: not an object/);
  assert.throws(() => runAssertion(check, [tool("chat", { stream: {} }), tool("responses", {})]), /chat: has stream/);
  assert.throws(() => runAssertion(check, [tool("chat", {}), tool("responses", { stream_options: {} })]), /responses: has stream_options/);
});

// Characters a JSON string may hold raw but that script source can read specially: "<" (an HTML
// parser can end a script at "</script"), and the line and paragraph separators U+2028 and U+2029.
const SCRIPT_SPECIAL = ["<", "\u2028", "\u2029"];

test("lit leaves no raw angle bracket or line or paragraph separator in a script literal", () => {
  const values = [];
  for (const ch of SCRIPT_SPECIAL) {
    values.push(ch, `a${ch}b`, `</script>${ch}`, [ch, [`x${ch}`]], { k: ch, nested: { list: [ch] } }, { [`key${ch}`]: 1 });
  }
  const raw = [];
  for (const v of values) {
    const out = lit(v);
    for (const ch of SCRIPT_SPECIAL) {
      if (out.includes(ch)) raw.push(`U+${ch.codePointAt(0).toString(16).toUpperCase().padStart(4, "0")} in ${JSON.stringify(out)}`);
    }
  }
  assert.deepEqual(raw, []);
});

test("lit output parses back to the same value", () => {
  const values = [
    "plain",
    'quote " and backslash \\ and both \\"',
    "</script><!-- \u2028 \u2029 -->",
    "",
    0,
    -1.5,
    true,
    null,
    [],
    {},
    [1, "two", [3, { four: "<4>" }], null],
    { "a\"b": { "c\\d": ["<", "\u2028", "\u2029"] }, "<k>": "\u2028\u2029", e: { f: { g: [true, false] } } },
  ];
  for (const v of values) assert.deepEqual(JSON.parse(lit(v)), v, `round trip of ${JSON.stringify(v)}`);
});

test("lit of undefined stays undefined", () => {
  assert.equal(lit(undefined), undefined);
});

test("displayLit keeps title text as written while the script literal of the title escapes it", () => {
  assert.equal(displayLit("a<b"), '"a<b"');
  const item = request("T-09", `name ${displayLit("<x>")}`, "GET", "/x", { asserts: [A.custom(`shows ${displayLit("<y>")}`, ["pm.expect(1).to.equal(1);"])] });
  assert.equal(item.name, 'T-09 name "<x>"');
  const exec = item.event.find((e) => e.listen === "test").script.exec;
  assert.equal(exec[0], 'pm.test("T-09 name \\"\\u003cx>\\": shows \\"\\u003cy>\\"", function () {');
  assert.equal(JSON.parse(exec[0].slice("pm.test(".length, -", function () {".length)), 'T-09 name "<x>": shows "<y>"');
});

test("assertion titles and request names show their values as JSON text, quotes, backslashes and angle brackets included", () => {
  const v = 'say "hi" \\ <b>&</b>';
  const j = JSON.stringify(v);
  const titles = [
    [A.msgEquals(v), `error message is ${j}`],
    [A.msgContains(v), `error message contains ${j}`],
    [A.msgNotContains(v), `error message does not contain ${j}`],
    [A.msgStartsWith(v), `error message starts with ${j}`],
    [A.jsonEquals("field", v), `field is ${j}`],
    [A.jsonMessage(v), `message is ${j}`],
    [O.error(v), `error is ${j}`],
    [O.desc(v), `error_description contains ${j}`],
    [O.descEquals(v), `error_description is ${j}`],
    [toolNamesAre([v, "x"]), `tools are ${JSON.stringify([v, "x"])}`],
    [toolNamesInList([v]), `tools/list names are exactly ${JSON.stringify([v])}`],
    [clientState(v), `state is ${j}`],
    [rpcResultEquals({ k: v }), `result is ${JSON.stringify({ k: v })}`],
    [rpcError(-32000, v), `error.code -32000, message ${j}`],
    [toolResultError(v, v), `isError true, text starts ${j}, text contains ${j}`],
    [identityCallsAre({ [v]: 1 }), `calls_by_identity is ${JSON.stringify({ [v]: 1 })}`],
    [locationEnds(v), `Location ends ${j}`],
    [statusIs(v), `status is ${j}`],
    [credStatus(v), `credential status is ${j}`],
    [credKind(v), `credential kind is ${j}`],
  ];
  for (const [assertion, want] of titles) {
    assert.equal(assertion.title, want);
    const exec = request("T-10", "titled", "GET", "/x", { asserts: [assertion] }).event[0].script.exec;
    assert.equal(JSON.parse(exec[0].slice("pm.test(".length, -", function () {".length)), `T-10 titled: ${want}`);
  }
  const cfg = { issuer: v };
  const named = asServer("T-10", "srv", cfg).at(-1);
  assert.equal(named.name, `T-10 setup: srv is an OAuth protected resource with its own authorization server (${JSON.stringify(cfg)})`);
});

// The JavaScript twin check: build the whole harness, then every folder with a step that runs or reads Starlark code
// mode must hold that step's JavaScript copy (a step named "<ID> javascript: ...", which twinFolder only builds when
// every Starlark step it clones translates), or JS_ABSENT must name the folder. The JavaScript folders themselves
// (INF-90 to INF-98, SET-38 to SET-40) send Starlark on purpose, to check what a script in the other language gets.
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { JS_ABSENT, TWIN_OF, hasStarlark, twinFolder } from "./codemode-twins.mjs";

const JAVASCRIPT_FOLDERS = /^(INF-9[0-8]|INF-101|SET-3[89]|SET-40)$/;

// buildHarness runs the builder into a temporary file and returns the collection. A builder failure fails the test
// with the builder's own error output, so a syntax error in the builder is never hidden.
function buildHarness() {
  const dir = mkdtempSync(join(tmpdir(), "mcp-harness-"));
  try {
    const out = join(dir, "mcp-harness.json");
    try {
      execFileSync(process.execPath, [fileURLToPath(new URL("../build-mcp-harness.mjs", import.meta.url)), "--out", out], { stdio: ["ignore", "ignore", "pipe"] });
    } catch (err) {
      throw new Error(`the harness builder failed:\n${err.stderr ? err.stderr.toString() : err.message}`);
    }
    return JSON.parse(readFileSync(out, "utf8"));
  } finally {
    // A cleanup failure is logged, never thrown over the builder's result or error.
    try {
      rmSync(dir, { recursive: true, force: true });
    } catch (err) {
      console.error(`could not remove ${dir}: ${err.message}`);
    }
  }
}

test("every Starlark code mode step has its JavaScript copy or a JS_ABSENT reason", () => {
  const collection = buildHarness();
  const names = new Set();
  const twinned = new Set();
  for (const section of collection.item) {
    for (const f of section.item) {
      for (const item of f.item) {
        names.add(item.name);
        if (typeof item.description === "string" && item.description.startsWith(TWIN_OF)) twinned.add(item.description.slice(TWIN_OF.length));
      }
    }
  }
  const missing = [];
  const stale = [];
  for (const section of collection.item) {
    for (const f of section.item) {
      const id = f.name.split(" ")[0];
      if (JAVASCRIPT_FOLDERS.test(id)) continue;
      const starlark = f.item.filter((item) => !item.name.startsWith(`${id} javascript: `) && hasStarlark(JSON.stringify(item)));
      const absent = JS_ABSENT[id];
      if (absent) {
        const held = starlark.map((item) => item.name.slice(id.length + 1)).sort();
        const listed = [...absent.steps].sort();
        if (JSON.stringify(held) !== JSON.stringify(listed)) {
          stale.push(`${id}: Starlark steps ${JSON.stringify(held)}, JS_ABSENT lists ${JSON.stringify(listed)}`);
        }
        continue;
      }
      for (const item of starlark) {
        if (!twinned.has(item.name) && !JS_ABSENT[item.name]) missing.push(item.name);
      }
    }
  }
  assert.deepEqual(missing, [], "Starlark code mode steps with no JavaScript copy; twin them with twinFolder or name them in JS_ABSENT");
  assert.deepEqual(stale, [], "a folder JS_ABSENT names holds other Starlark steps than it lists; twin the new ones or update its steps and reason");
  const unnamed = [];
  for (const [key, entry] of Object.entries(JS_ABSENT)) {
    const reason = typeof entry === "string" ? entry : entry.reason;
    const nearest = /nearest: (.+)$/.exec(reason);
    if ((reason.startsWith("not twinned yet") || typeof entry === "string") && !(nearest && names.has(nearest[1]))) unnamed.push(key);
  }
  assert.deepEqual(unnamed, [], "JS_ABSENT reasons must end with \"nearest: <a JavaScript step the harness holds>\"");
});

test("twinFolder translates every Starlark step and refuses one it cannot", () => {
  const step = (name, code) => request("T-90", name, "POST", "/v1/mcp/tool/execute", { body: { function: { name: "executeToolCode", arguments: JSON.stringify({ code }) } } });
  const f = folder("T-90 twin", "", [request("T-90", "setup: a", "GET", "/x"), step("run", "result = 1"), request("T-90", "teardown: delete", "DELETE", "/x")]);
  const on = [request("T-90", "on", "GET", "/on")];
  const off = request("T-90", "off", "GET", "/off");
  const twinned = twinFolder(f, { id: "T-90", on, off, code: [["result = 1", "return 1"]] });
  assert.deepEqual(twinned.item.map((i) => i.name), ["T-90 setup: a", "T-90 run", "T-90 on", "T-90 javascript: run", "T-90 teardown: delete", "T-90 off"]);
  assert.ok(twinned.item[3].request.body.raw.includes("return 1"));
  assert.throws(() => twinFolder(f, { id: "T-90", on, off }), /still holds Starlark/);
});
