// Tests for set-raw-override-config.mjs against a loopback fake gateway.
// Run directly: `node raw-override-config.test.mjs`. No Bifrost, no credentials.
//
// Assumed interface: `set-raw-override-config.mjs check` reads
// client_config.allow_per_request_raw_override with GET /api/config, exits 0 when it is on,
// and otherwise exits non-zero with a message naming the setting and the API call that
// enables it. It never writes the config. `enable` and `disable` keep their behaviour.
import assert from "node:assert";
import { spawn } from "node:child_process";
import { readFileSync } from "node:fs";
import { createServer } from "node:http";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url));
const SCRIPT = join(HERE, "..", "set-raw-override-config.mjs");
const MAKEFILE = join(HERE, "../../../../../Makefile");

let passed = 0;
let failed = 0;
async function test(name, fn) {
  try {
    await fn();
    passed++;
    console.log(`  ok - ${name}`);
  } catch (err) {
    failed++;
    console.log(`  not ok - ${name}\n    ${String(err && err.message).split("\n")[0]}`);
  }
}

// startGateway serves /api/config from an in-memory record and records every
// request it receives. requireAuth makes it answer 401 without Authorization.
async function startGateway({ rawOverride, requireAuth = false }) {
  const state = {
    requests: [],
    config: {
      client_config: { allow_per_request_raw_override: rawOverride, log_retention_days: 7 },
      framework_config: {},
    },
  };
  const server = createServer((req, res) => {
    let body = "";
    req.on("data", (c) => (body += c));
    req.on("end", () => {
      state.requests.push({ method: req.method, url: req.url, auth: req.headers.authorization || "" });
      if (requireAuth && !req.headers.authorization) {
        res.writeHead(401, { "content-type": "application/json" });
        res.end('{"error":"unauthorized"}');
        return;
      }
      if (req.url === "/api/config" && req.method === "GET") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify(state.config));
        return;
      }
      if (req.url === "/api/config" && req.method === "PUT") {
        state.config = { ...state.config, ...JSON.parse(body) };
        res.writeHead(200, { "content-type": "application/json" });
        res.end("{}");
        return;
      }
      res.writeHead(404);
      res.end();
    });
  });
  await new Promise((r) => server.listen(0, "127.0.0.1", r));
  const { port } = server.address();
  return { state, url: `http://127.0.0.1:${port}`, close: () => new Promise((r) => server.close(r)) };
}

// run executes the helper with a mode against the gateway and returns its exit
// code and combined output.
function run(mode, gw, extraEnv = {}) {
  return new Promise((resolve) => {
    const child = spawn(process.execPath, [SCRIPT, mode], {
      env: { PATH: process.env.PATH, BIFROST_BASE_URL: gw.url, ...extraEnv },
    });
    let out = "";
    child.stdout.on("data", (d) => (out += d));
    child.stderr.on("data", (d) => (out += d));
    const timer = setTimeout(() => child.kill("SIGKILL"), 15000);
    child.on("close", (code) => {
      clearTimeout(timer);
      resolve({ code, out });
    });
  });
}

const writes = (gw) => gw.state.requests.filter((r) => r.method !== "GET");

await test("check passes on a gateway with the setting on and writes nothing", async () => {
  const gw = await startGateway({ rawOverride: true });
  try {
    const r = await run("check", gw);
    assert.strictEqual(r.code, 0, r.out);
    assert.deepStrictEqual(writes(gw), []);
  } finally {
    await gw.close();
  }
});

await test("check stops on a gateway with the setting off, names it, and writes nothing", async () => {
  const gw = await startGateway({ rawOverride: false });
  try {
    const r = await run("check", gw);
    assert.notStrictEqual(r.code, 0, `check passed with the setting off: ${r.out}`);
    assert.match(r.out, /allow_per_request_raw_override/);
    assert.match(r.out, /PUT \/api\/config|\/api\/config/);
    assert.doesNotMatch(r.out, /^Usage:/m, "check must be a known mode");
    assert.deepStrictEqual(writes(gw), [], "check must not change a shared gateway");
    assert.strictEqual(gw.state.config.client_config.allow_per_request_raw_override, false);
  } finally {
    await gw.close();
  }
});

await test("check stops when the gateway needs auth and none is given, and writes nothing", async () => {
  const gw = await startGateway({ rawOverride: true, requireAuth: true });
  try {
    const r = await run("check", gw);
    assert.notStrictEqual(r.code, 0, r.out);
    assert.match(r.out, /401/);
    assert.doesNotMatch(r.out, /^Usage:/m, "check must be a known mode");
    assert.deepStrictEqual(writes(gw), []);
  } finally {
    await gw.close();
  }
});

await test("check sends the auth header when one is given", async () => {
  const gw = await startGateway({ rawOverride: true, requireAuth: true });
  try {
    const r = await run("check", gw, { BIFROST_E2E_AUTH_HEADER: "Basic ZmFrZTpmYWtl" });
    assert.strictEqual(r.code, 0, r.out);
    assert.strictEqual(gw.state.requests[0].auth, "Basic ZmFrZTpmYWtl");
  } finally {
    await gw.close();
  }
});

// Regression: enable still turns the setting on for a gateway the harness starts.
await test("enable still turns the setting on", async () => {
  const gw = await startGateway({ rawOverride: false });
  try {
    const r = await run("enable", gw);
    assert.strictEqual(r.code, 0, r.out);
    assert.strictEqual(gw.state.config.client_config.allow_per_request_raw_override, true);
  } finally {
    await gw.close();
  }
});

await test("enable leaves a gateway that already has the setting untouched", async () => {
  const gw = await startGateway({ rawOverride: true });
  try {
    const r = await run("enable", gw);
    assert.strictEqual(r.code, 0, r.out);
    assert.deepStrictEqual(writes(gw), []);
  } finally {
    await gw.close();
  }
});

// The provider harness recipe never writes a gateway's config: a gateway it
// starts gets the setting from its config.json, and any gateway is only read.
await test("the harness recipe only reads the setting", () => {
  const text = readFileSync(MAKEFILE, "utf8");
  const calls = text.split("\n").filter((l) => l.includes("set-raw-override-config.mjs"));
  assert.ok(calls.length > 0, "the harness no longer calls the helper");
  for (const l of calls) {
    assert.match(l, /set-raw-override-config\.mjs check\b/, `a call that can write the config: ${l.trim()}`);
    assert.match(l, /BIFROST_BASE_URL="\$\$BASE_URL_VAL"/, `the check is not pointed at the URL newman uses: ${l.trim()}`);
  }
});

// The URL the recipe checks is the one newman uses; a second variable in the
// environment must not send the check elsewhere.
await test("check reads only BIFROST_BASE_URL", async () => {
  const gw = await startGateway({ rawOverride: true });
  const other = await startGateway({ rawOverride: false });
  try {
    const r = await run("check", gw, { BIFROST_E2E_BASE_URL: other.url });
    assert.strictEqual(r.code, 0, r.out);
    assert.deepStrictEqual(other.state.requests, [], "the check went to BIFROST_E2E_BASE_URL");
  } finally {
    await gw.close();
    await other.close();
  }
});

// The check's output is shared with whoever reads the run's log: it names the
// setting and the status, never the gateway URL, an error text or a response body.
await test("check output carries no URL, error text or response body", async () => {
  const gw = await startGateway({ rawOverride: true, requireAuth: true });
  try {
    const r = await run("check", gw);
    assert.notStrictEqual(r.code, 0);
    assert.ok(!r.out.includes(gw.url), `the output names the gateway URL: ${r.out}`);
    assert.ok(!r.out.includes("unauthorized"), `the output quotes the response body: ${r.out}`);
  } finally {
    await gw.close();
  }
  const off = await startGateway({ rawOverride: false });
  try {
    const r = await run("check", off);
    assert.ok(!r.out.includes(off.url), `the output names the gateway URL: ${r.out}`);
  } finally {
    await off.close();
  }
});

console.log(`\n${passed} passed, ${failed} failed`);
process.exitCode = failed ? 1 : 0;
