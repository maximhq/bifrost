// Unit tests for the inline scripts in bifrost-api-management.postman_collection.json.
// Run directly: `node collection-scripts.test.mjs`.
// No test framework needed (the tests/e2e/api dir has no test runner configured).
//
// These cover the failure paths Newman hits when a request answers with an SPA
// fallback, a 401/403, or any other non-JSON body: a script that parses without a
// guard throws a script error instead of failing a named assertion, which aborts
// the capture and leaves every dependent request stranded.
import assert from "node:assert";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";
import { MAX_POLL_ATTEMPTS } from "../runners/lib/collection-builder.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const collection = JSON.parse(
  readFileSync(join(here, "bifrost-api-management.postman_collection.json"), "utf8"),
);

const guardsCollection = JSON.parse(
  readFileSync(join(here, "bifrost-v1-request-guards.postman_collection.json"), "utf8"),
);

const routingWiring = JSON.parse(
  readFileSync(join(here, "bifrost-routing-wiring.postman_collection.json"), "utf8"),
);

// Locate a request by "Folder / Request Name" and return one of its scripts.
function scriptFor(path, listen, source = collection) {
  const wanted = path.split(" / ");
  function walk(items, trail) {
    for (const item of items) {
      const here = [...trail, item.name];
      if (item.item) {
        const found = walk(item.item, here);
        if (found) return found;
        continue;
      }
      if (here.join(" / ") !== wanted.join(" / ")) continue;
      const event = (item.event || []).find((e) => e.listen === listen);
      assert.ok(event, `${path} has no ${listen} script`);
      return event.script.exec.join("\n");
    }
    return null;
  }
  const src = walk(source.item, []);
  assert.ok(src, `request not found: ${path}`);
  return src;
}

// Same lookup inside the request-guards collection.
function guardsScriptFor(path, listen) {
  return scriptFor(path, listen, guardsCollection);
}

// A no-op chai-style chain, so pm.expect(...) assertions neither throw nor pass
// judgement - these tests are about the code *outside* pm.test.
function expectChain() {
  const noop = () => chain;
  const chain = new Proxy(noop, {
    get: () => chain,
    apply: () => chain,
  });
  return chain;
}

// Minimal Newman-alike sandbox. pm.test swallows assertion failures the way the
// real runner does (a failed assertion is reported, it does not abort the script).
function sandbox({ responseBody = "", responseCode = 200, variables = {} } = {}) {
  const vars = { ...variables };
  const state = { skipped: false, tests: [] };
  const pm = {
    collectionVariables: {
      get: (key) => (key in vars ? vars[key] : undefined),
      set: (key, value) => {
        vars[key] = value;
      },
      unset: (key) => {
        delete vars[key];
      },
    },
    variables: {
      get: (key) => (key in vars ? vars[key] : undefined),
      replaceIn: (value) => value.replace(/\{\{([^{}]+)\}\}/g, (match, key) => Object.hasOwn(vars, key) ? String(vars[key]) : match),
    },
    response: {
      code: responseCode,
      text: () => responseBody,
      json: () => JSON.parse(responseBody),
    },
    request: { body: { mode: "raw", raw: "{}" } },
    test: (name, fn) => {
      try {
        fn();
        state.tests.push({ name, passed: true });
      } catch (err) {
        state.tests.push({ name, passed: false, err });
      }
    },
    expect: expectChain,
    execution: {
      skipRequest: () => {
        state.skipped = true;
      },
    },
  };
  return { pm, vars, state };
}

function run(src, options) {
  const ctx = sandbox(options);
  // eslint-disable-next-line no-new-func
  new Function("pm", src)(ctx.pm);
  return ctx;
}

let passed = 0;
let failed = 0;
function test(name, fn) {
  try {
    fn();
    passed++;
    console.log(`  ok - ${name}`);
  } catch (err) {
    failed++;
    console.log(`  FAIL - ${name}\n    ${err.message}`);
  }
}

const SPA_FALLBACK = "<!doctype html><html><body>bifrost</body></html>";

// ── Governance - Complexity Analyzer / Update Complexity Analyzer Config ──────
const complexityPrerequest = scriptFor(
  "Governance - Complexity Analyzer / Update Complexity Analyzer Config",
  "prerequest",
);

test("complexity prerequest skips when the config variable was never captured", () => {
  const ctx = run(complexityPrerequest, { variables: { complexity_config_json: "" } });
  assert.strictEqual(ctx.state.skipped, true, "expected skipRequest()");
});

test("complexity prerequest skips when the captured body is not JSON", () => {
  const ctx = run(complexityPrerequest, {
    variables: { complexity_config_json: SPA_FALLBACK },
  });
  assert.strictEqual(ctx.state.skipped, true, "expected skipRequest()");
});

test("complexity prerequest skips when the config has no keywords object", () => {
  const ctx = run(complexityPrerequest, {
    variables: { complexity_config_json: JSON.stringify({ tier_boundaries: {} }) },
  });
  assert.strictEqual(ctx.state.skipped, true, "expected skipRequest()");
});

test("complexity prerequest still injects e2eprobe into a valid config", () => {
  const ctx = run(complexityPrerequest, {
    variables: {
      complexity_config_json: JSON.stringify({
        tier_boundaries: { simple: 1 },
        keywords: { simple_keywords: ["hi"] },
      }),
    },
  });
  assert.strictEqual(ctx.state.skipped, false, "should not skip a valid config");
  const body = JSON.parse(ctx.pm.request.body.raw);
  assert.deepStrictEqual(body.keywords.simple_keywords, ["hi", "e2eprobe"]);
  assert.deepStrictEqual(body.tier_boundaries, { simple: 1 });
});

// ── Skills / Upload Skill File ────────────────────────────────────────────────
const uploadTest = scriptFor("Skills / Upload Skill File", "test");

test("upload capture defaults both keys to empty on a non-JSON response", () => {
  const ctx = run(uploadTest, { responseBody: SPA_FALLBACK });
  assert.strictEqual(ctx.vars.skill_upload_storage_key, "");
  assert.strictEqual(ctx.vars.skill_upload_blob_id, "");
});

test("upload capture still records a successful response", () => {
  const ctx = run(uploadTest, {
    responseBody: JSON.stringify({ upload_id: "u1", storage_key: "sk", blob_id: "bl" }),
  });
  assert.strictEqual(ctx.vars.skill_upload_storage_key, "sk");
  assert.strictEqual(ctx.vars.skill_upload_blob_id, "bl");
});

// ── Skills / Create Skill ─────────────────────────────────────────────────────
const createSkillTest = scriptFor("Skills / Create Skill", "test");

test("skill capture leaves skill_id unset on a non-JSON response", () => {
  const ctx = run(createSkillTest, { responseBody: SPA_FALLBACK });
  assert.ok(!ctx.vars.skill_id, "skill_id must stay unset");
});

test("skill capture leaves skill_id unset when the body has no skill", () => {
  const ctx = run(createSkillTest, {
    responseBody: JSON.stringify({ error: { message: "unauthorized" } }),
  });
  assert.ok(!ctx.vars.skill_id, "skill_id must stay unset");
});

test("skill capture still records the id on success", () => {
  const ctx = run(createSkillTest, {
    responseBody: JSON.stringify({ skill: { id: "sk-1", latest_version: "1.0.0" } }),
  });
  assert.strictEqual(ctx.vars.skill_id, "sk-1");
});

// ── Webhooks / Create Webhook Endpoint ────────────────────────────────────────
const createWebhookTest = scriptFor("Webhooks / Create Webhook Endpoint", "test");

test("webhook capture leaves webhook_id unset on a non-JSON response", () => {
  const ctx = run(createWebhookTest, { responseBody: SPA_FALLBACK });
  assert.ok(!ctx.vars.webhook_id, "webhook_id must stay unset");
});

test("webhook capture leaves webhook_id unset when the body has no endpoint", () => {
  const ctx = run(createWebhookTest, {
    responseBody: JSON.stringify({ error: { message: "forbidden" } }),
  });
  assert.ok(!ctx.vars.webhook_id, "webhook_id must stay unset");
});

test("webhook capture still records the id on success", () => {
  const ctx = run(createWebhookTest, {
    responseBody: JSON.stringify({ endpoint: { id: "wh-1" }, secret: "s3cret" }),
  });
  assert.strictEqual(ctx.vars.webhook_id, "wh-1");
});

// ── Providers / Add Provider and its dependents ───────────────────────────────
// The create sets a base URL, which the server only accepts from an admin
// session: the unauthenticated pass gets a 403 and the dependents must skip.
const addProviderTest = scriptFor("Providers / Add Provider", "test");

test("provider capture records provider_created only on a 2xx", () => {
  const refused = run(addProviderTest, {
    responseCode: 403,
    responseBody: JSON.stringify({ error: { message: "requires an authenticated admin session" } }),
  });
  assert.ok(!refused.vars.provider_created, "provider_created must stay unset on a 403");
  const created = run(addProviderTest, {
    responseCode: 200,
    responseBody: JSON.stringify({ name: "custom-123" }),
    variables: { admin_auth_header: "Bearer x" },
  });
  assert.strictEqual(created.vars.provider_created, "custom-123");
});

test("provider capture clears a stale provider_created before judging the response", () => {
  const ctx = run(addProviderTest, {
    responseCode: 403,
    responseBody: "{}",
    variables: { provider_created: "custom-123" },
  });
  assert.ok(!ctx.vars.provider_created, "a value from an earlier run must not survive a refusal");
});

for (const name of ["Get Provider (After Create)", "Update Provider", "Delete Provider"]) {
  const prerequest = scriptFor(`Providers / ${name}`, "prerequest");
  test(`${name} skips when the create was refused`, () => {
    assert.strictEqual(run(prerequest, { variables: { provider_created: "" } }).state.skipped, true);
    assert.strictEqual(run(prerequest, {}).state.skipped, true);
  });
  test(`${name} runs when the create succeeded`, () => {
    assert.strictEqual(run(prerequest, { variables: { provider_created: "custom-123" } }).state.skipped, false);
  });
}

// ── Proxy / Update Proxy Config and Get Proxy Config ──────────────────────────
const updateProxyPrerequest = scriptFor("Proxy / Update Proxy Config", "prerequest");

test("unauthenticated proxy update attempts a loopback URL with a port stamped per run and records it", () => {
  const ctx = run(updateProxyPrerequest, {});
  const body = JSON.parse(ctx.pm.request.body.raw);
  assert.match(body.url, /^http:\/\/127\.0\.0\.1:2\d{4}$/);
  assert.notStrictEqual(body.url, "http://127.0.0.1:38080", "must differ from the fixed authenticated URL");
  assert.strictEqual(ctx.vars.proxy_attempted_url, body.url);
  assert.strictEqual(body.enabled, true);
});

test("authenticated proxy update sends the fixed URL the seeded-value check expects", () => {
  const ctx = run(updateProxyPrerequest, { variables: { admin_auth_header: "Bearer x" } });
  const body = JSON.parse(ctx.pm.request.body.raw);
  assert.strictEqual(body.url, "http://127.0.0.1:38080");
  assert.strictEqual(ctx.vars.proxy_attempted_url, body.url);
});

test("Get Proxy Config survives a non-JSON body without a script error", () => {
  const getProxyTest = scriptFor("Proxy / Get Proxy Config", "test");
  const ctx = run(getProxyTest, {
    responseBody: SPA_FALLBACK,
    variables: { proxy_attempted_url: "http://127.0.0.1:20001" },
  });
  assert.ok(ctx.state.tests.length > 0, "the script must reach its named assertions");
});

const disableProxyPrerequest = scriptFor("Proxy / Teardown - Disable Proxy Config", "prerequest");

test("proxy teardown is skipped in the unauthenticated pass, which stored nothing", () => {
  const ctx = run(disableProxyPrerequest, {});
  assert.strictEqual(ctx.state.skipped, true, "expected skipRequest()");
});

test("proxy teardown is skipped when no snapshot was taken, since the folder made no writes", () => {
  const ctx = run(disableProxyPrerequest, { variables: { admin_auth_header: "Bearer x" } });
  assert.strictEqual(ctx.state.skipped, true, "expected skipRequest() without proxy_original_config");
});

test("proxy teardown runs in the authenticated pass and disables the proxy for every surface", () => {
  const proxy_original_config = JSON.stringify({ enabled: false });
  for (const variables of [{ admin_auth_header: "Bearer x", proxy_original_config }, { setup_token: "t", proxy_original_config }]) {
    const ctx = run(disableProxyPrerequest, { variables });
    assert.strictEqual(ctx.state.skipped, false, `unexpected skipRequest() for ${JSON.stringify(variables)}`);
  }
  const proxyFolder = collection.item.find((f) => f.name === "Proxy");
  const teardown = proxyFolder.item.find((i) => i.name === "Teardown - Disable Proxy Config");
  const writes = proxyFolder.item.filter((i) => i.request.method === "PUT");
  assert.strictEqual(writes.at(-1).name, "Update Proxy Config (restore original)", "the restore must be the folder's last write");
  const body = JSON.parse(teardown.request.body.raw);
  assert.strictEqual(body.enabled, false);
  assert.strictEqual(body.enable_for_inference, false);
  assert.strictEqual(body.enable_for_api, false);
});

// GET answers "<redacted>" for a stored password, and PUT takes that marker as "keep the
// stored password" while an absent one stores an empty password. The restore can only put
// back the password if no earlier write in the folder replaced it.
test("every proxy write in the authenticated pass keeps the stored password", () => {
  const proxyFolder = collection.item.find((f) => f.name === "Proxy");
  const snapshot = JSON.stringify({ enabled: true, type: "http", url: "http://corp:3128", username: "u", password: "<redacted>", timeout: 30, enable_for_scim: false, enable_for_inference: true, enable_for_api: true });
  for (const item of proxyFolder.item.filter((i) => i.request.method === "PUT")) {
    const ctx = sandbox({ variables: { admin_auth_header: "Bearer x", proxy_original_config: snapshot } });
    ctx.pm.request.body.raw = item.request.body.raw;
    const prerequest = (item.event || []).find((e) => e.listen === "prerequest");
    if (prerequest) new Function("pm", prerequest.script.exec.join("\n"))(ctx.pm);
    const body = JSON.parse(ctx.pm.request.body.raw.replace(/\{\{[^}]+\}\}/g, "x"));
    assert.strictEqual(body.password, "<redacted>", `${item.name} does not keep the stored password: ${ctx.pm.request.body.raw}`);
  }
});

// ── Governance - VK Allow All Providers / per-provider catalog counts ─────────
function modelsBody(provider, n) {
  const models = Array.from({ length: n }, (_, i) => ({ name: `${provider}-m${i}`, provider }));
  return JSON.stringify({ models, total: n });
}

test("allow-all baselines store each provider's filtered count, not a share of one capped page", () => {
  for (const provider of ["anthropic", "openai"]) {
    const src = scriptFor(`Governance - VK Allow All Providers / Baseline - ${provider} catalog size with no VK`, "test");
    const ctx = run(src, { responseBody: modelsBody(provider, 26) });
    assert.strictEqual(ctx.vars[`vkall_base_${provider}`], "26");
  }
});

test("allow-all baselines and VK checks survive a non-JSON body without a script error", () => {
  for (const name of [
    "Baseline - anthropic catalog size with no VK",
    "Baseline - openai catalog size with no VK",
    "/api/models/details - unnamed provider is granted in full",
    "/api/models/details - overridden provider stays narrowed",
  ]) {
    const ctx = run(scriptFor(`Governance - VK Allow All Providers / ${name}`, "test"), {
      responseBody: SPA_FALLBACK,
      variables: { vkall_base_anthropic: "26", vkall_base_openai: "163" },
    });
    assert.ok(ctx.state.tests.length > 0, `${name} must reach its named assertions`);
  }
});

test("allow-all VK checks query one provider each", () => {
  const folder = collection.item.find((f) => f.name === "Governance - VK Allow All Providers");
  for (const [name, provider] of [
    ["Baseline - anthropic catalog size with no VK", "anthropic"],
    ["Baseline - openai catalog size with no VK", "openai"],
    ["/api/models/details - unnamed provider is granted in full", "anthropic"],
    ["/api/models/details - overridden provider stays narrowed", "openai"],
  ]) {
    const item = folder.item.find((i) => i.name === name);
    assert.ok(item, `request not found: ${name}`);
    const q = Object.fromEntries(item.request.url.query.map((p) => [p.key, p.value]));
    assert.strictEqual(q.provider, provider, `${name} must filter by provider`);
  }
});

// ── Request guards / cases the OSS setup lock must refuse ─────────────────────
test("request-guard lock cases drop the setup token and expect the lock's 401", () => {
  for (const name of [
    "MCP client registration / A target host that does not resolve is refused without a setup token",
    "MCP client registration / A loopback target is refused without a setup token",
    "Provider endpoint changes / Changing the proxy URL is refused without a setup token",
    "Provider endpoint changes / A custom provider with a base URL is refused without a setup token",
    "Provider endpoint changes / A provider key carrying an endpoint is refused without a setup token",
    "Webhook delivery test gate / A test delivery is refused without a setup token",
    "Dashboard auth update / Re-enabling auth without a setup token is refused",
    "Dashboard auth update / Re-enabling auth with a wrong current_password and no setup token is refused",
  ]) {
    const pre = guardsScriptFor(name, "prerequest");
    assert.match(pre, /pm\.request\.headers\.remove\('X-Bifrost-Setup-Token'\)/, `${name} must send no setup token`);
    const post = guardsScriptFor(name, "test");
    assert.match(post, /to\.eql\(401\)/, `${name} must expect the lock's 401`);
  }
});

// ── MCP Clients / Add MCP Client and its dependents ───────────────────────────
const addMCPClientTest = scriptFor("MCP Clients / Add MCP Client", "test");

test("MCP client capture records mcp_client_registered only on a 2xx", () => {
  const refused = run(addMCPClientTest, {
    responseCode: 403,
    responseBody: JSON.stringify({ error: { message: "loopback, private-network, or link-local" } }),
    variables: { mcp_client_id: "test_mcp_123", mcp_client_registered: "stale" },
  });
  assert.ok(!refused.vars.mcp_client_registered, "must stay unset on a 403 (and clear a stale value)");
  const connected = run(addMCPClientTest, {
    responseCode: 200,
    responseBody: JSON.stringify({ message: "MCP client connected successfully", status: "success" }),
    variables: { mcp_client_id: "test_mcp_123", admin_auth_header: "Bearer x" },
  });
  assert.strictEqual(connected.vars.mcp_client_registered, "test_mcp_123");
});

for (const name of ["Reconnect MCP Client", "Update MCP Client", "Delete MCP Client"]) {
  const prerequest = scriptFor(`MCP Clients / ${name}`, "prerequest");
  test(`${name} skips when the registration was refused and runs when it succeeded`, () => {
    assert.strictEqual(run(prerequest, {}).state.skipped, true);
    assert.strictEqual(run(prerequest, { variables: { mcp_client_registered: "test_mcp_123" } }).state.skipped, false);
  });
}

// ── Virtual MCPs folder prerequest ────────────────────────────────────────────
// Folder-level scripts are not reachable through scriptFor (it walks requests).
function folderScript(name, listen) {
  const f = collection.item.find((i) => i.name === name);
  assert.ok(f, `folder not found: ${name}`);
  const event = (f.event || []).find((e) => e.listen === listen);
  assert.ok(event, `${name} has no folder-level ${listen} script`);
  return event.script.exec.join("\n");
}

test("Virtual MCPs skips only the requests that need the setup client", () => {
  const src = folderScript("Virtual MCPs", "prerequest");
  const runNamed = (requestName, variables) => {
    const ctx = sandbox({ variables });
    ctx.pm.info = { requestName };
    // eslint-disable-next-line no-new-func
    new Function("pm", src)(ctx.pm);
    return ctx.state.skipped;
  };
  assert.strictEqual(runNamed("Create MCP Client (vMCP setup)", {}), false, "the setup request itself always runs");
  assert.strictEqual(runNamed("Get Virtual MCP Invalid Id (Coverage Probe)", {}), false, "independent probes run unauthenticated");
  assert.strictEqual(runNamed("Create Virtual MCP", {}), true, "a dependent skips when the setup client was refused");
  assert.strictEqual(runNamed("Delete MCP Client (vMCP cleanup)", {}), true);
  assert.strictEqual(runNamed("Create Virtual MCP", { vmcp_client_registered: "vmcp_client_1" }), false, "dependents run once the client exists");
});

test("vMCP setup capture records vmcp_client_registered only on a 2xx", () => {
  const setupTest = scriptFor("Virtual MCPs / Create MCP Client (vMCP setup)", "test");
  const refused = run(setupTest, {
    responseCode: 403,
    responseBody: SPA_FALLBACK,
    variables: { vmcp_client_id: "vmcp_client_1", vmcp_client_registered: "stale" },
  });
  assert.ok(!refused.vars.vmcp_client_registered, "must stay unset on a refusal, even with a non-JSON body");
  const connected = run(setupTest, {
    responseCode: 200,
    responseBody: JSON.stringify({ message: "MCP client connected successfully" }),
    variables: { vmcp_client_id: "vmcp_client_1", admin_auth_header: "Bearer x" },
  });
  assert.strictEqual(connected.vars.vmcp_client_registered, "vmcp_client_1");
});

// ── Governance / Virtual key budget override ──────────────────────────────────
// These two requests mutate a real budget, so they must not run against fallback
// placeholder ids. A non-empty collection-variable default defeats a `!get(...)`
// skip guard, which would send the override to a made-up budget instead of skipping.
function collectionVariable(key) {
  const entry = (collection.variable || []).find((v) => v.key === key);
  assert.ok(entry, `collection variable not declared: ${key}`);
  return entry.value;
}

for (const key of ["vk_budget_id", "vk_budget_max_limit"]) {
  test(`${key} defaults to empty so the skip guard can fire`, () => {
    assert.strictEqual(
      collectionVariable(key),
      "",
      "a non-empty default makes the guard's truthiness check always pass",
    );
  });
}

const OVERRIDE_REQUESTS = [
  "Governance - Virtual Keys / Set Virtual Key Budget Override",
  "Governance - Virtual Keys / Remove Virtual Key Budget Override",
];

for (const path of OVERRIDE_REQUESTS) {
  const prerequest = scriptFor(path, "prerequest");
  const captured = {
    vk_id: "vk-real",
    vk_budget_id: "budget-real",
    vk_budget_max_limit: "100",
  };

  for (const missing of ["vk_id", "vk_budget_id", "vk_budget_max_limit"]) {
    test(`${path.split(" / ")[1]} skips when ${missing} was not captured`, () => {
      const ctx = run(prerequest, {
        variables: { ...captured, [missing]: "" },
      });
      assert.strictEqual(ctx.state.skipped, true, `expected skipRequest() with no ${missing}`);
    });
  }

  test(`${path.split(" / ")[1]} runs when every id was captured`, () => {
    const ctx = run(prerequest, { variables: { ...captured } });
    assert.strictEqual(ctx.state.skipped, false, "should not skip a fully captured run");
  });
}

test("Set Virtual Key Budget Override still builds its request body", () => {
  const ctx = run(scriptFor(OVERRIDE_REQUESTS[0], "prerequest"), {
    variables: { vk_id: "vk-real", vk_budget_id: "budget-real", vk_budget_max_limit: "100" },
  });
  assert.deepStrictEqual(JSON.parse(ctx.pm.request.body.raw), { amount: 7.5, mode: "forever" });
  assert.strictEqual(ctx.vars.vk_override_amount, "7.5");
});

// ── Collection-level status gate ──────────────────────────────────────────────
// README.md documents which statuses this gate lets through, including the named
// requests that are allowed a non-2xx without a "(Coverage Probe)" suffix. Pin
// that documented behaviour here so the prose cannot drift away from the script.
//
// Only the status-gate region is evaluated: the surrounding script logs the
// request and then runs ~45k of per-handler structure assertions that are not
// what the README paragraph describes.
function statusGateSource() {
  const src = collection.event.find((e) => e.listen === "test").script.exec.join("\n");
  const start = src.indexOf("var code = pm.response.code;");
  const endAnchor = "pm.test('Status is 2xx or expected 4xx'";
  const end = src.indexOf(endAnchor);
  assert.ok(start !== -1 && end > start, "status gate region not found in collection script");
  // requestName is declared above the logging block the slice skips over.
  const nameDecl = src.match(/^var requestName = .*$/m);
  assert.ok(nameDecl, "requestName declaration not found in collection script");
  return `${nameDecl[0]}\n${src.slice(start, src.indexOf("\n", end))}`;
}
const gateSource = statusGateSource();

// Runs the boolean assertion used by the status gate and the bounded polls.
function booleanExpect(value, message) {
  return {
    to: {
      be: {
        get true() {
          assert.strictEqual(value, true, message);
          return true;
        },
      },
    },
  };
}

// Returns true when the gate would let this response through.
function runGate({ requestName, code, body = "", variables = {} }) {
  let accepted = null;
  const pm = {
    info: { requestName },
    request: { method: "GET", url: { toString: () => "http://local/api/x" }, body: null },
    response: {
      code,
      status: String(code),
      text: () => body,
      json: () => JSON.parse(body),
    },
    variables: { get: (key) => variables[key] },
    expect: booleanExpect,
    test: (name, fn) => {
      try {
        fn();
        accepted = true;
      } catch {
        accepted = false;
      }
    },
  };
  // eslint-disable-next-line no-new-func
  new Function("pm", gateSource)(pm);
  assert.notStrictEqual(accepted, null, "gate never ran its status assertion");
  return accepted;
}

test("gate accepts any 2xx", () => {
  assert.strictEqual(runGate({ requestName: "List Providers", code: 200 }), true);
  assert.strictEqual(runGate({ requestName: "Create Provider", code: 201 }), true);
  assert.strictEqual(runGate({ requestName: "Delete Provider", code: 204 }), true);
});

test("gate rejects a plain 4xx/5xx on an ordinary request", () => {
  assert.strictEqual(runGate({ requestName: "List Providers", code: 404, body: "{}" }), false);
  assert.strictEqual(runGate({ requestName: "List Providers", code: 500, body: "{}" }), false);
});

test("coverage probes are accepted on 4xx and 5xx but not on 3xx", () => {
  assert.strictEqual(runGate({ requestName: "Do Thing (Coverage Probe)", code: 404 }), true);
  assert.strictEqual(runGate({ requestName: "Do Thing (Coverage Probe)", code: 503 }), true);
  assert.strictEqual(
    runGate({ requestName: "Do Thing (Coverage Probe)", code: 302 }),
    false,
    "README claims probes do not pass on a 3xx",
  );
});

test("before-create requests are allowed a 404", () => {
  for (const name of [
    "Get Customer (Before Create)",
    "Get Team (Before Create)",
    "Get Virtual Key (Before Create)",
    "Get Routing Rule (Before Create)",
    "Get Model Config (Before Create)",
    "Get Plugin (Before Create)",
  ]) {
    assert.strictEqual(runGate({ requestName: name, code: 404, body: "{}" }), true, name);
  }
});

test("MCP client requests are allowed a 404", () => {
  for (const name of [
    "Add MCP Client",
    "Reconnect MCP Client",
    "Update MCP Client",
    "Delete MCP Client",
  ]) {
    assert.strictEqual(runGate({ requestName: name, code: 404, body: "{}" }), true, name);
  }
});

test("plugin requests are allowed a 404 only with a plugin-load message", () => {
  const loadFailure = JSON.stringify({ error: { message: "plugin not found on disk" } });
  assert.strictEqual(
    runGate({ requestName: "Create Plugin", code: 404, body: loadFailure }),
    true,
  );
  assert.strictEqual(
    runGate({ requestName: "Create Plugin", code: 404, body: JSON.stringify({ error: { message: "nope" } }) }),
    false,
    "an unrelated 404 must still fail",
  );
});

test("plugin requests are allowed a 403 only in the unauthenticated pass", () => {
  const authError = JSON.stringify({
    error: { message: "this route requires genuine admin authentication" },
  });
  assert.strictEqual(
    runGate({ requestName: "Update Plugin", code: 403, body: authError }),
    true,
  );
  assert.strictEqual(
    runGate({
      requestName: "Update Plugin",
      code: 403,
      body: authError,
      variables: { admin_auth_header: "Bearer x" },
    }),
    false,
    "with admin auth configured the 403 is a real failure",
  );
});

test("dial-target writes are allowed a 403 only in the unauthenticated pass", () => {
  const refusal = JSON.stringify({
    error: { message: "Setting a provider's base URL or allow_private_network requires an authenticated admin session; dashboard auth is currently disabled or unconfigured." },
  });
  for (const name of ["Add Provider", "Update Proxy Config"]) {
    assert.strictEqual(runGate({ requestName: name, code: 403, body: refusal }), true, name);
    assert.strictEqual(
      runGate({ requestName: name, code: 403, body: refusal, variables: { admin_auth_header: "Bearer x" } }),
      false,
      `${name}: with admin auth configured the 403 is a real failure`,
    );
    assert.strictEqual(
      runGate({ requestName: name, code: 403, body: JSON.stringify({ error: { message: "forbidden" } }) }),
      false,
      `${name}: a 403 without the admin-session wording must still fail`,
    );
    assert.strictEqual(
      runGate({ requestName: name, code: 401, body: refusal }),
      false,
      `${name}: only the 403 refusal is expected`,
    );
  }
  assert.strictEqual(
    runGate({ requestName: "Update Provider", code: 403, body: refusal }),
    false,
    "the allowance is per named request, not a blanket 403 rule",
  );
});

test("MCP client registrations are allowed a 403 only in the unauthenticated pass", () => {
  const loopback = JSON.stringify({
    error: { message: "unauthenticated callers cannot register MCP clients that connect to loopback, private-network, or link-local addresses; set an admin password to allow this" },
  });
  const unresolvable = JSON.stringify({
    error: { message: 'could not resolve MCP target host "mcp.e2e-unresolvable.invalid"; unauthenticated callers can only register MCP clients whose target resolves to a public address' },
  });
  for (const [name, body] of [
    ["Add MCP Client", loopback],
    ["Create MCP Client (vMCP setup)", loopback],
    ["Add MCP Client (unresolvable host)", unresolvable],
  ]) {
    assert.strictEqual(runGate({ requestName: name, code: 403, body }), true, name);
    assert.strictEqual(
      runGate({ requestName: name, code: 403, body, variables: { admin_auth_header: "Bearer x" } }),
      false,
      `${name}: with admin auth configured the 403 is a real failure`,
    );
  }
  assert.strictEqual(
    runGate({ requestName: "Add MCP Client", code: 403, body: unresolvable }),
    false,
    "the loopback request must carry the loopback wording, not any 403",
  );
});

test("MCP registration input errors are allowed exactly as the server reports them", () => {
  assert.strictEqual(
    runGate({ requestName: "Add MCP Client (unsupported connection_type)", code: 400, body: "{}" }),
    true,
  );
  assert.strictEqual(
    runGate({ requestName: "Add MCP Client (unsupported connection_type)", code: 403, body: "{}" }),
    false,
    "only the 400 validation answer is expected",
  );
  const connectFailure = JSON.stringify({ error: { message: "Failed to connect MCP client: context deadline exceeded" } });
  assert.strictEqual(
    runGate({ requestName: "Add MCP Client (unresolvable host)", code: 500, body: connectFailure, variables: { admin_auth_header: "Bearer x" } }),
    true,
    "an admin may register the target; the connect failure is the expected outcome",
  );
  assert.strictEqual(
    runGate({ requestName: "Add MCP Client (unresolvable host)", code: 500, body: connectFailure }),
    false,
    "unauthenticated the registration must be refused, never attempted",
  );
  assert.strictEqual(
    runGate({ requestName: "Add MCP Client", code: 500, body: connectFailure, variables: { admin_auth_header: "Bearer x" } }),
    false,
    "the 500 allowance is only for the unresolvable-host request",
  );
});

test("the webhook test delivery is allowed a 403 only in the unauthenticated pass", () => {
  const refusal = JSON.stringify({
    error: { message: "unauthenticated callers cannot test webhook endpoints that allow private-network delivery; set an admin password to allow this" },
  });
  assert.strictEqual(runGate({ requestName: "Test Webhook Endpoint", code: 403, body: refusal }), true);
  assert.strictEqual(
    runGate({ requestName: "Test Webhook Endpoint", code: 403, body: refusal, variables: { admin_auth_header: "Bearer x" } }),
    false,
    "with admin auth configured the 403 is a real failure",
  );
  assert.strictEqual(
    runGate({ requestName: "Test Webhook Endpoint", code: 502, body: "{}" }),
    false,
    "without the probe suffix a receiver error is no longer tolerated",
  );
});

test("the two cache probes are allowed a 405", () => {
  assert.strictEqual(
    runGate({ requestName: "Clear Cache by Cache ID (Coverage Probe)", code: 405 }),
    true,
  );
  assert.strictEqual(
    runGate({ requestName: "Clear Cache by Key (Coverage Probe)", code: 405 }),
    true,
  );
});


// ── Provider Secret Redaction ────────────────────────────────────────────────
const redactionFolder = collection.item.find((item) => item.name === "Provider Secret Redaction");
assert.ok(redactionFolder, "provider secret redaction coverage is missing");
const redactionScript = redactionFolder.event.find((e) => e.listen === "test").script.exec.join("\n");
function redactionFixture(item) {
  let fixture;
  const pm = { variables: { set(name, value) {
    assert.strictEqual(name, "secret_redaction_fixture");
    fixture = JSON.parse(value);
  } } };
  new Function("pm", item.event.find((e) => e.listen === "prerequest").script.exec.join("\n"))(pm);
  return fixture;
}
const redactionFixtures = redactionFolder.item.map(redactionFixture);
const schemaSource = readFileSync(join(here, "../../../../core/schemas/bifrost.go"), "utf8");
const accountSource = readFileSync(join(here, "../../../../core/schemas/account.go"), "utf8");
const providerConstants = new Map([...schemaSource.matchAll(/(\w+)\s+ModelProvider\s*=\s*"([^"]+)"/g)].map((m) => [m[1], m[2]]));
const standardBlock = schemaSource.match(/var StandardProviders = \[\]ModelProvider\{([\s\S]*?)\n\}/)[1];
const standardProviders = [...standardBlock.matchAll(/^\s*(\w+),/gm)].map((m) => providerConstants.get(m[1]));
const redactionRef = "env.BIFROST_SECRET_REDACTION_CANARY";
const redactionCanary = "synthetic-secretvar-harness-canary-0123456789";
const redactionMask = "synt" + "*".repeat(24) + "6789";
// Key server URLs are validated as http(s) URLs once resolved, so they use a URL canary.
const redactionUrlRef = "env.BIFROST_SECRET_REDACTION_URL_CANARY";
const redactionUrlMask = "http" + "*".repeat(24) + "6789";
const redactionUrlFields = new Set(["OllamaKeyConfig.url", "SGLKeyConfig.url", "VLLMKeyConfig.url"]);

test("redaction folder authenticates the initial request as well as callback requests", () => {
  let header;
  const pm = {
    variables: { get: () => "Bearer synthetic-admin" },
    request: { headers: { upsert: (value) => { header = value; } } },
  };
  const source = redactionFolder.event.find((e) => e.listen === "prerequest").script.exec.join("\n");
  new Function("pm", source)(pm);
  assert.deepStrictEqual(header, { key: "Authorization", value: "Bearer synthetic-admin" });
});

test("redaction matrix covers every standard provider exactly once", () => {
  assert.deepStrictEqual(redactionFixtures.map((f) => f.provider).sort(), [...standardProviders].sort());
  for (const fixture of redactionFixtures) {
    assert.strictEqual(fixture.key.enabled, false);
    assert.strictEqual(fixture.key.value, redactionRef);
    assert.strictEqual(fixture.key.aliases.probe.region, redactionRef);
    assert.strictEqual(fixture.key.aliases.probe.project_id, redactionRef);
  }
});

function structBody(name) {
  const match = accountSource.match(new RegExp("type " + name + " struct \\{([\\s\\S]*?)\\n\\}"));
  assert.ok(match, `schema ${name} not found`);
  return match[1];
}
function secretFields(name) {
  return [...structBody(name).matchAll(/\w+\s+\*?SecretVar\s+`json:"([^",]+)[^"]*"`/g)]
    .map((match) => match[1]).filter((field) => field !== "-");
}

test("redaction matrix covers every provider-specific SecretVar field", () => {
  for (const match of structBody("Key").matchAll(/\w+\s+\*(\w+KeyConfig)\s+`json:"([^",]+)[^"]*"`/g)) {
    const [, type, property] = match;
    const fields = secretFields(type);
    if (!fields.length) continue; // Replicate has no secret-bearing key config.
    const fixture = redactionFixtures.find((f) => f.key[property]);
    assert.ok(fixture, `no fixture covers ${type}`);
    for (const field of fields) {
      const ref = redactionUrlFields.has(`${type}.${field}`) ? redactionUrlRef : redactionRef;
      assert.strictEqual(fixture.key[property][field], ref, `${type}.${field}`);
    }
    const endpoints = structBody(type).match(/\*(\w+Endpoints)\s+`json:"endpoints[,"]/);
    if (endpoints) {
      for (const field of secretFields(endpoints[1])) {
        assert.strictEqual(fixture.key[property].endpoints?.[field], redactionRef, `${type}.endpoints.${field}`);
      }
    }
  }
  for (const [provider, type] of [["azure", "AzureAliasCfg"], ["vertex", "VertexAliasCfg"], ["bedrock", "BedrockAliasCfg"], ["baseten", "BasetenAliasCfg"]]) {
    const fixture = redactionFixtures.find((f) => f.provider === provider);
    for (const field of secretFields(type)) assert.strictEqual(fixture.key.aliases.probe[field], redactionRef, `${type}.${field}`);
  }
});

// Unlike the generic script sandbox above, these assertions must really fail:
// otherwise a broken no-leak assertion could manufacture a passing regression.
function redactionExpect(actual, message) {
  function chain(negated = false) {
    const c = {};
    c.to = c.be = c;
    Object.defineProperty(c, "not", { get: () => chain(!negated) });
    c.equal = (expected) => negated ? assert.notStrictEqual(actual, expected, message) : assert.strictEqual(actual, expected, message);
    c.include = (expected) => assert.strictEqual(actual.includes(expected), !negated, message);
    c.an = (type) => assert.strictEqual(type === "array" ? Array.isArray(actual) : actual !== null && typeof actual === type, true, message);
    return c;
  }
  return chain();
}
function simulateRedaction(fixture, mode = "masked", existing = false, auth = false) {
  let savedKey = null;
  let providerExists = existing;
  const state = { failures: [], assertions: [], calls: [] };
  const response = (body, code = 200) => ({ code, json: () => body, text: () => JSON.stringify(body) });
  const providerResponse = () => ({ name: fixture.provider });
  function wire(value) {
    if (value === redactionRef || (value && value.ref === redactionRef)) {
      return { ref: redactionRef, type: "env", value: redactionMask };
    }
    if (value === redactionUrlRef || (value && value.ref === redactionUrlRef)) {
      return { ref: redactionUrlRef, type: "env", value: redactionUrlMask };
    }
    if (Array.isArray(value)) return value.map(wire);
    if (value && typeof value === "object") return Object.fromEntries(Object.entries(value).map(([key, val]) => [key, wire(val)]));
    return value;
  }
  function keyResponse() {
    const body = wire(savedKey);
    body.aliases.literal.region = { value: "us-east-1", type: "plain_text" };
    body.aliases.literal.project_id = { value: "literal-project", type: "plain_text" };
    return body;
  }
  const pm = {
    variables: {
      get: (name) => name === "secret_redaction_fixture" ? JSON.stringify(fixture) : name === "admin_auth_header" && auth ? "Bearer synthetic-admin" : name === "setup_token" && !auth ? "synthetic-setup-token" : undefined,
      replaceIn: (value) => value === "{{$guid}}" ? "unique-test-id" : "http://local",
    },
    response: response({ providers: existing ? [providerResponse()] : [] }),
    expect: redactionExpect,
    test: (name, fn) => {
      state.assertions.push(name);
      try { fn(); } catch (err) { state.failures.push({ name, message: err.message }); }
    },
    sendRequest: (req, callback) => {
      state.calls.push(req);
      if (auth) assert.strictEqual(req.header.Authorization, "Bearer synthetic-admin");
      // pm.sendRequest skips the collection-level prerequest, so the script must add the setup token itself.
      else assert.strictEqual(req.header["X-Bifrost-Setup-Token"], "synthetic-setup-token");
      const path = req.url.slice("http://local".length);
      const providerPath = "/api/providers/" + fixture.provider;
      if (req.method === "POST" && path === "/api/providers") {
        providerExists = true;
        callback(null, response(providerResponse()));
      } else if (req.method === "POST" && path.endsWith("/keys")) {
        savedKey = JSON.parse(req.body.raw);
        callback(null, response(keyResponse()));
      } else if (req.method === "PUT") {
        const update = JSON.parse(req.body.raw);
        assert.strictEqual(update.value.value, redactionMask, "update must echo the masked wire response");
        assert.strictEqual(update.value.ref, redactionRef);
        savedKey = update;
        callback(null, response(keyResponse()));
      } else if (req.method === "DELETE" && path.includes("/keys/")) {
        if (mode === "cleanup-error") { callback(null, response({}, 500)); return; }
        const deleted = keyResponse(); savedKey = null;
        callback(null, response(deleted));
      } else if (req.method === "DELETE") {
        assert.strictEqual(existing, false, "must never delete an existing provider");
        providerExists = false;
        callback(null, response({}));
      } else if (path.includes("/keys/")) {
        if (!savedKey) { callback(null, response({}, 404)); return; }
        if (mode === "http-error") { callback(null, response({}, 403)); return; }
        if (mode === "transport-error") { callback(new Error("connection failed")); return; }
        if (mode === "non-json") { callback(null, { code: 200, json() { throw new Error("invalid JSON"); }, text: () => SPA_FALLBACK }); return; }
        const body = keyResponse();
        if (mode === "leaked") body.aliases.probe.region.value = redactionCanary;
        if (mode === "unset") body.aliases.probe.region.value = "";
        if (mode === "missing") delete body.aliases.probe.region;
        if (mode === "missing-ref") delete body.aliases.probe.region.ref;
        callback(null, response(body));
      } else if (path.endsWith("/keys")) {
        callback(null, response({ keys: [keyResponse()] }));
      } else if (path === "/api/providers") {
        callback(null, response({ providers: [providerResponse()] }));
      } else {
        callback(null, response(providerExists ? providerResponse() : {}, providerExists ? 200 : 404));
      }
    },
  };
  new Function("pm", redactionScript)(pm);
  assert.ok(state.calls.some((r) => r.method === "DELETE" && r.url.includes("/keys/")), "must attempt key cleanup");
  if (mode !== "cleanup-error") assert.strictEqual(savedKey, null, "test key must be removed");
  assert.strictEqual(providerExists, existing, "original provider state must be preserved");
  return state;
}

for (const fixture of redactionFixtures) {
  test(`${fixture.provider}: masked API responses pass with new and existing providers, with and without auth`, () => {
    for (const existing of [false, true]) {
      for (const auth of [false, true]) {
        const state = simulateRedaction(fixture, "masked", existing, auth);
        assert.deepStrictEqual(state.failures, []);
        for (const operation of ["key create", "key get", "key list", "key update", "key delete", "provider get", "provider list"]) {
          assert.ok(state.assertions.some((name) => name.includes(operation)), `missing ${operation} assertion`);
        }
      }
    }
  });
}
for (const mode of ["leaked", "unset", "missing", "missing-ref", "http-error", "transport-error", "non-json", "cleanup-error"]) {
  test(`redaction assertions reject ${mode} and still attempt cleanup`, () => {
    const state = simulateRedaction(redactionFixtures[0], mode);
    assert.ok(state.failures.length > 0, `${mode} was falsely accepted`);
  });
}
// ── Request guards - restore steps for a stored rejected value ───────────────
// The guards assert that a refused proxy change or catalog URL was not persisted. If a
// guard regresses and the value is stored, the check fails loudly and a skip-gated PUT
// must put the earlier config back, the same way the leaked MCP client / provider / key
// cleanups do, so the suites after this one do not run against a changed gateway.
const catalogRead = guardsScriptFor("Catalog URL validation / Read the stored catalog URLs", "test");
const catalogCheck = guardsScriptFor("Catalog URL validation / The stored catalog URLs are unchanged", "test");
const catalogRestorePre = guardsScriptFor("Catalog URL validation / Cleanup: restore the stored catalog URLs", "prerequest");
const catalogBefore = JSON.stringify({
  client_config: { log_retention_days: 0, compat: { should_drop_params: true } },
  framework_config: {
    pricing_url: "https://example.com/pricing.json",
    model_parameters_url: "https://example.com/params.json",
    mcp_library_url: "https://example.com/mcp",
    pricing_sync_interval: 86400,
  },
});

test("catalog read stores a restore payload holding exactly the three earlier catalog URLs", () => {
  const { vars } = run(catalogRead, { responseBody: catalogBefore });
  // client_config rides along verbatim (with the write-rejected log_retention_days 0 patched to 1)
  // so the handler sees an unchanged compat block and never reloads or removes the compat plugin.
  assert.strictEqual(
    vars.rg_catalog_restore_raw,
    '{"client_config":{"log_retention_days":1,"compat":{"should_drop_params":true}},"framework_config":{"pricing_url":"https://example.com/pricing.json","model_parameters_url":"https://example.com/params.json","mcp_library_url":"https://example.com/mcp"}}',
  );
});

test("catalog read leaves the restore payload empty when the config read has no client_config object", () => {
  const { vars } = run(catalogRead, { responseBody: catalogBefore.replace('"client_config":{"log_retention_days":0,"compat":{"should_drop_params":true}},', "") });
  assert.strictEqual(vars.rg_catalog_restore_raw, "");
});

test("catalog read leaves the restore payload empty on a non-200 so the restore can never send a placeholder", () => {
  const { vars } = run(catalogRead, { responseBody: SPA_FALLBACK, responseCode: 503, variables: { rg_catalog_restore_raw: "stale" } });
  assert.strictEqual(vars.rg_catalog_restore_raw, "");
});

test("catalog check flags a leak only when a stored catalog URL differs from the earlier value", () => {
  const before = {
    rg_pricing_url: "https://example.com/pricing.json",
    rg_model_parameters_url: "https://example.com/params.json",
    rg_mcp_library_url: "https://example.com/mcp",
  };
  const same = run(catalogCheck, { responseBody: catalogBefore, variables: { ...before, rg_catalog_leaked: "1" } });
  assert.strictEqual(same.vars.rg_catalog_leaked, "", "unchanged URLs clear a stale flag");
  const leakedBody = catalogBefore.replace("https://example.com/mcp", "file:///etc/hostname");
  const leaked = run(catalogCheck, { responseBody: leakedBody, variables: before });
  assert.strictEqual(leaked.vars.rg_catalog_leaked, "1", "a stored file:// URL sets the flag");
});

test("catalog restore skips unless a leak was flagged and a restore payload exists", () => {
  assert.strictEqual(run(catalogRestorePre, { variables: { rg_catalog_leaked: "", rg_catalog_restore_raw: "{}" } }).state.skipped, true);
  assert.strictEqual(run(catalogRestorePre, { variables: { rg_catalog_leaked: "1", rg_catalog_restore_raw: "" } }).state.skipped, true);
  const live = run(catalogRestorePre, { variables: { rg_catalog_leaked: "1", rg_catalog_restore_raw: '{"framework_config":{"pricing_url":"x"}}' } });
  assert.strictEqual(live.state.skipped, false);
  assert.strictEqual(live.pm.request.body.raw, '{"framework_config":{"pricing_url":"x"}}', "the earlier URLs are resent verbatim");
});

const proxyRead = guardsScriptFor("Provider endpoint changes / Read the stored proxy config", "test");
const proxyCheck = guardsScriptFor("Provider endpoint changes / The proxy config is unchanged", "test");
const proxyRestorePre = guardsScriptFor("Provider endpoint changes / Cleanup: restore the stored proxy config", "prerequest");
const proxyBefore = '{"enabled":false,"type":"http","url":"","timeout":0,"enable_for_scim":false,"enable_for_inference":false,"enable_for_api":false}';

test("proxy read stores the raw response text for a verbatim restore", () => {
  const { vars } = run(proxyRead, { responseBody: proxyBefore });
  assert.strictEqual(vars.rg_proxy_before_raw, proxyBefore);
  const bad = run(proxyRead, { responseBody: SPA_FALLBACK, responseCode: 503, variables: { rg_proxy_before_raw: "stale" } });
  assert.strictEqual(bad.vars.rg_proxy_before_raw, "", "a failed read never leaves a stale snapshot behind");
});

test("proxy check flags a leak only when enabled, type or url moved from the earlier value", () => {
  const before = { rg_proxy_before: JSON.stringify({ enabled: false, type: "http", url: "" }) };
  const same = run(proxyCheck, { responseBody: proxyBefore, variables: { ...before, rg_proxy_leaked: "1" } });
  assert.strictEqual(same.vars.rg_proxy_leaked, "", "an unchanged config clears a stale flag");
  const leakedBody = proxyBefore.replace('"enabled":false,"type":"http","url":""', '"enabled":true,"type":"http","url":"http://proxy.example.com:3128"');
  const leaked = run(proxyCheck, { responseBody: leakedBody, variables: before });
  assert.strictEqual(leaked.vars.rg_proxy_leaked, "1", "a stored rejected URL sets the flag");
});

test("proxy restore skips unless a leak was flagged and a raw snapshot exists", () => {
  assert.strictEqual(run(proxyRestorePre, { variables: { rg_proxy_leaked: "", rg_proxy_before_raw: proxyBefore } }).state.skipped, true);
  assert.strictEqual(run(proxyRestorePre, { variables: { rg_proxy_leaked: "1", rg_proxy_before_raw: "" } }).state.skipped, true);
  const live = run(proxyRestorePre, { variables: { rg_proxy_leaked: "1", rg_proxy_before_raw: proxyBefore } });
  assert.strictEqual(live.state.skipped, false);
  assert.strictEqual(live.pm.request.body.raw, proxyBefore, "the earlier config is resent byte for byte");
});

// requestsIn lists the requests of the routing-wiring scenario folder whose name starts with title.
function requestsIn(title) {
  const folder = routingWiring.item.find((item) => item.name.startsWith(title));
  assert.ok(folder, `no routing-wiring scenario named ${title}`);
  return folder.item.filter((item) => !item.item);
}

for (const [title, path, ruleSelected] of [
  ["Stream fallback with an unconfigured primary", "v1/chat/completions", false],
  ["A routing rule rewrites the primary model before a streamed fallback", "v1/chat/completions", true],
  ["A routing rule rewrites the primary model before a streamed fallback", "openai/v1/chat/completions", true],
  ["A routing rule rewrites the primary model before a streamed fallback", "v1/responses", true],
]) {
  test(`routing-wiring: ${title} on /${path} checks the routing headers and every SSE chunk`, () => checkStreamedFallback(title, path, ruleSelected));
}

function checkStreamedFallback(title, path, ruleSelected) {
  const requests = requestsIn(title);
  const request = requests.find((item) => item.request.url.path.join("/") === path);
  assert.ok(request, "missing /" + path);
  const body = JSON.parse(request.request.body.raw);
  assert.equal(body.stream, true);
  const responses = path === "v1/responses";
  if (responses) {
    assert.equal(typeof body.input, "string");
    assert.ok(body.max_output_tokens >= 16);
    assert.equal(body.messages, undefined);
  }
  const runId = "test";
  const expand = (s) => s.replaceAll("{{run_id}}", runId);
  const [requestedProvider, requestedModel] = expand(body.model).split("/");
  let primaryProvider = requestedProvider, primaryModel = requestedModel, fallbacks = body.fallbacks;
  if (ruleSelected) {
    assert.equal(fallbacks, undefined, "only the rule supplies the fallback");
    const rule = JSON.parse(expand(requests.find((item) => item.request.method === "POST" && item.request.url.path.at(-1) === "routing-rules").request.body.raw));
    assert.equal(rule.cel_expression, `model == '${requestedModel}'`);
    ({ provider: primaryProvider, model: primaryModel } = rule.targets[0]);
    assert.notEqual(primaryModel, requestedModel);
    fallbacks = rule.fallbacks;
  } else {
    assert.equal(body.model, "anthropic/claude-haiku-4-5");
  }
  const [fallbackProvider, fallbackModel] = expand(fallbacks[0]).split("/");
  assert.notEqual(primaryProvider, fallbackProvider);
  assert.notEqual(primaryModel, fallbackModel);
  const keyRequest = requests.find((item) => item.request.method === "POST" && item.request.url.path.at(-1) === "keys");
  const keyName = expand(JSON.parse(keyRequest.request.body.raw).name);
  const routingInfo = {
    provider: fallbackProvider,
    model: fallbackModel,
    key: keyName,
    requested_provider: requestedProvider,
    requested_model: requestedModel,
    primary_provider: primaryProvider,
    primary_model: primaryModel,
    is_fallback: true,
  };
  const headers = Object.fromEntries(Object.entries(routingInfo).map(([field, value]) =>
    ["x-bifrost-routing-info-" + field.replaceAll("_", "-"), String(value)]
  ));
  headers["content-type"] = "text/event-stream";
  const responseEvent = (type, payload, route = routingInfo, originalModel = routingInfo.primary_model) =>
    `event: ${type}\r\ndata: ${JSON.stringify({ type, ...payload, extra_fields: { routing_info: route, original_model_requested: originalModel } })}\r\n\r\n`;
  const frame = (route, originalModel = routingInfo.primary_model) => responses
    ? responseEvent("response.output_text.delta", { delta: "ok" }, route, originalModel)
    : `data: ${JSON.stringify({ choices: [{ delta: { content: "ok" } }], extra_fields: { routing_info: route, original_model_requested: originalModel } })}\r\n\r\n`;
  const chatFrame = (fields) => "data: " + JSON.stringify({ ...fields, extra_fields: { routing_info: routingInfo, original_model_requested: routingInfo.primary_model } }) + "\r\n\r\n";
  const chunk = frame(routingInfo);
  const done = responses ? responseEvent("response.completed", { response: { status: "completed" } }) : "data: [DONE]\r\n\r\n";
  const cleanupName = ruleSelected ? "cleanup: find routing rule [stream-rule-fallback]" : "cleanup: delete provider [stream-fallback-unconfigured-primary]";
  const source = listenScript(request, "test");
  for (const tc of [
    { body: chunk + done },
    { body: chunk + done, headers: { ...headers, "content-type": "Text/Event-Stream; charset=utf-8" } },
    { body: chunk + done, headers: { ...headers, "content-type": "text/plain" }, failure: /content-type/i },
    { body: chunk + done, headers: { ...headers, "content-type": undefined }, failure: /content-type/i },
    { body: (chunk + done).replaceAll("\r\n", "\n") },
    { body: (chunk + done).replaceAll("\r\n", "\r") },
    { body: ": keepalive\r\n\r\n" + chunk.replace(',"extra_fields"', ',\r\ndata: "extra_fields"') + done },
    { body: chunk + done.trimEnd(), failure: /incomplete SSE event/ },
    { body: chunk + done.trimEnd() + "\r\n", failure: /incomplete SSE event/ },
    { body: chunk + done + "data: extra", failure: /incomplete SSE event/ },
    { body: chunk + done + "data\n: keepalive\n", failure: /incomplete SSE event/ },
    { body: chunk + done, status: 502, failure: /route status 502/ },
    {
      body: chunk + done,
      headers: { ...headers, "x-bifrost-routing-info-primary-provider": "openai" },
      failure: /primary-provider=.*disagrees with chunk/,
    },
    { body: chunk + frame({ ...routingInfo, primary_provider: undefined }) + done, failure: /primary_provider=/ },
    { body: chunk + frame({ ...routingInfo, primary_model: fallbackModel }) + done, failure: /primary_model=/ },
    { body: chunk + frame({ ...routingInfo, key: undefined }) + done, failure: /routing_info.key=/ },
    { body: chunk + frame({ ...routingInfo, key: "other" }) + done, failure: /routing_info.key=/ },
    { body: chunk + done, headers: { ...headers, "x-bifrost-routing-info-key": "wrong" }, failure: /routing-info-key=.*disagrees/ },
    { body: chunk + frame({ ...routingInfo, requested_model: fallbackModel }) + done, failure: /requested_model=/ },
    { body: chunk + frame(routingInfo, "edited") + done, failure: /original_model_requested disagrees/ },
    { body: chunk + frame({ ...routingInfo, is_fallback: "true" }) + done, failure: /is_fallback=/ },
    { body: chunk + 'event: error\r\ndata: {"error":"upstream failure"}\r\n\r\n' + done, failure: /SSE error/ },
    { body: chunk, failure: responses ? /response.completed/ : /followed by \[DONE\]/ },
    ...(responses ? [
      { body: chunk + done.replace("event: response.completed", "event: response.created"), failure: /event type/ },
      { body: chunk + responseEvent("response.failed", { response: { status: "failed" } }) + done, failure: /response.failed/ },
      { body: chunk + responseEvent("response.incomplete", { response: { status: "incomplete" } }) + done, failure: /response.incomplete/ },
      { body: chunk + responseEvent("response.completed", { response: { status: "incomplete" } }), failure: /status/ },
      { body: chunk + done + chunk, failure: /after response.completed/ },
      { body: chunk + responseEvent("response.completed", { response: { status: "completed" } }, { ...routingInfo, key: "wrong" }), failure: /routing_info.key=/ },
      { body: chunk + "data: [DONE]\r\n\r\n", failure: /unexpected \[DONE\]/ },
    ] : [
      { body: chunk + "event: error\r\n" + done, failure: /SSE error/ },
      { body: chunk + chatFrame({ usage: {}, choices: [] }) + done },
      { body: chatFrame({ usage: {}, choices: [] }) + done, failure: /no choices/ },
      { body: chunk + chatFrame({}) + done, failure: /choices must be an array/ },
      { body: chunk + chatFrame({ choices: {} }) + done, failure: /choices must be an array/ },
    ]),
  ]) {
    const { pm, state } = sandbox({ responseBody: tc.body, responseCode: tc.status, variables: { run_id: runId } });
    pm.response.headers = { get: (name) => (tc.headers || headers)[name] };
    pm.execution.setNextRequest = (name) => { state.nextRequest = name; };
    new Function("pm", source)(pm);
    assert.equal(state.tests.length, 1);
    if (tc.failure) {
      assert.equal(state.tests[0].passed, false);
      assert.match(state.tests[0].err.message, tc.failure);
      assert.equal(state.nextRequest, cleanupName);
    } else {
      assert.equal(state.tests[0].passed, true, state.tests[0].err?.message);
      assert.equal(state.nextRequest, undefined);
    }
  }
}

test("routing-wiring: each rule-selected stream checks its own fallback log before the next request", () => {
  const requests = requestsIn("A routing rule rewrites the primary model before a streamed fallback");
  const routes = requests.filter((item) => item.request.body && JSON.parse(item.request.body.raw).stream);
  assert.equal(routes.length, 3);
  const ids = new Set();
  for (const route of routes) {
    const { pm, vars } = sandbox({ variables: { run_id: "log-test" } });
    let header;
    pm.request.headers = { upsert: (value) => { header = value; } };
    new Function("pm", listenScript(route, "prerequest"))(pm);
    const log = requests[requests.indexOf(route) + 1];
    assert.equal(log.request.url.path.join("/"), "api/logs");
    const filter = log.request.url.query.find((p) => p.key === "parent_request_id");
    assert.ok(filter);
    const id = pm.variables.replaceIn(filter.value);
    assert.equal(id, vars["reqid_stream-rule-fallback"]);
    assert.deepEqual(header, { key: "x-request-id", value: id });
    ids.add(id);
    const row = { provider: "catwiring-rt-stream-rule-fallback-b-log-test", model: "gpt-4o-mini", status: "success", fallback_index: 1, selected_key_name: "catwiring-rt-stream-rule-fallback-kgood-log-test" };
    for (const override of [{}, { provider: "primary" }, { model: "wrong" }, { status: "error" }, { fallback_index: 0 }, { selected_key_name: "wrong" }, { selected_key_name: undefined }]) {
      const { pm, state } = sandbox({ responseBody: JSON.stringify({ logs: [{ ...row, ...override }] }),
        variables: { run_id: "log-test", ["__poll_" + log.name]: String(MAX_POLL_ATTEMPTS) } });
      pm.info = { requestName: log.name };
      pm.expect = booleanExpect;
      pm.execution.setNextRequest = (name) => { state.nextRequest = name; };
      new Function("pm", listenScript(log, "test"))(pm);
      assert.equal(state.tests.length, 1);
      const ready = Object.keys(override).length === 0;
      assert.equal(state.tests[0].passed, ready, state.tests[0].err?.message);
      assert.equal(state.nextRequest, ready ? undefined : "cleanup: find routing rule [stream-rule-fallback]");
    }
  }
  assert.equal(ids.size, routes.length);
});

test("routing-wiring: cleanup can recover a saved rule by its exact run-scoped name", () => {
  const folder = routingWiring.item.find((item) => item.name === "A routing rule rewrites the primary model before a streamed fallback");
  const create = folder.item.find((item) => item.request?.method === "POST" && item.request.url.path.at(-1) === "routing-rules");
  const [find, remove, next] = folder.item.at(-1).item;
  const name = JSON.parse(create.request.body.raw).name.replace("{{run_id}}", "cleanup-test");
  const id = "ruleid_stream-rule-fallback";
  assert.equal(find.request.method, "GET");
  assert.equal(find.request.url.path.join("/"), "api/governance/routing-rules");
  assert.equal(remove.request.method, "DELETE");
  assert.equal(remove.request.url.path.at(-1), "{{" + id + "}}");
  assert.match(next.name, /^cleanup: delete provider/);
  const runStep = (item, listen, status, body, variables = {}) => {
    const { pm, state, vars } = sandbox({ responseCode: status, responseBody: JSON.stringify(body), variables: { run_id: "cleanup-test", ...variables } });
    pm.execution.setNextRequest = (name) => { state.nextRequest = name; };
    new Function("pm", listenScript(item, listen))(pm);
    return { state, vars };
  };
  assert.equal(runStep(folder.item[0], "prerequest", 0, {}, { [id]: "old-id" }).vars[id], undefined);
  const saved = runStep(create, "test", 201, { rule: { id: "saved-id" } });
  assert.deepEqual(saved.state.tests, [{ name: create.name, passed: true }]);
  assert.equal(saved.vars[id], "saved-id");
  assert.equal(runStep(find, "prerequest", 0, {}, saved.vars).state.skipped, true);
  for (const [status, body] of [[500, { error: "reload failed" }], [201, { rule: {} }]]) {
    const failed = runStep(create, "test", status, body);
    assert.equal(failed.state.tests.length, 1);
    assert.equal(failed.state.tests[0].passed, false);
    assert.equal(failed.state.nextRequest, find.name);
    assert.equal(runStep(find, "prerequest", 0, {}, failed.vars).state.skipped, false);
  }
  for (const found of [true, false]) {
    const rules = [{ name: name + "-other", id: "another-run" }];
    if (found) rules.push({ name, id: "saved-id" });
    const lookup = runStep(find, "test", 200, { rules });
    assert.deepEqual(lookup.state.tests, [{ name: find.name, passed: true }]);
    assert.equal(lookup.vars[id], found ? "saved-id" : undefined);
    assert.equal(lookup.state.nextRequest, undefined);
    assert.equal(runStep(remove, "prerequest", 0, {}, lookup.vars).state.skipped, !found);
  }
  const lookupFailure = runStep(find, "test", 503, { error: "database unavailable" });
  assert.equal(lookupFailure.state.tests.length, 1);
  assert.equal(lookupFailure.state.tests[0].passed, false);
  assert.match(lookupFailure.state.tests[0].err.message, /503.*database unavailable/);
});

test("routing-wiring: fallback catalog and log polls distinguish ready, incomplete and failed reads", () => {
  const requests = requestsIn("Stream fallback with an unconfigured primary");
  const runId = "poll-test";
  const catalog = requests.find((item) => item.request.url.path.join("/") === "api/models");
  const provider = catalog.request.url.query.find((param) => param.key === "provider").value.replace("{{run_id}}", runId);
  const model = "gpt-4o-mini";
  for (const path of ["api/models", "api/logs"]) {
    const item = requests.find((request) => request.request.url.path.join("/") === path);
    const script = listenScript(item, "test");
    const catalogRead = path === "api/models";
    const ready = catalogRead
      ? { models: [{ provider, name: model }] }
      : { logs: [{ provider, model, fallback_index: 1, status: "success", selected_key_name: "catwiring-rt-stream-fallback-unconfigured-primary-kgood-" + runId }] };
    const incomplete = catalogRead
      ? { models: [{ provider, name: "other" }, { provider: "other", name: model }] }
      : { logs: [{ provider, model, fallback_index: 0, status: "success" }] };
    const key = "__poll_" + item.name;
    const check = (status, body, attempt = 0) => {
      const { pm, state, vars } = sandbox({ responseCode: status, responseBody: body, variables: { run_id: runId, [key]: String(attempt) } });
      pm.info = { requestName: item.name };
      pm.expect = booleanExpect;
      pm.execution.setNextRequest = (name) => { state.nextRequest = name; };
      new Function("pm", script)(pm);
      return { ...state, attempt: vars[key] };
    };
    const success = check(200, JSON.stringify(ready), 1);
    assert.deepEqual(success.tests, [{ name: item.name, passed: true }], path);
    assert.equal(success.nextRequest, undefined);
    assert.equal(success.attempt, "0");
    if (!catalogRead) {
      for (const selected_key_name of [undefined, "wrong"]) {
        const body = { logs: [{ ...ready.logs[0], selected_key_name }] };
        const failure = check(200, JSON.stringify(body), MAX_POLL_ATTEMPTS);
        assert.equal(failure.tests[0].passed, false);
        assert.match(failure.tests[0].err.message, /selected_key_name=/);
        assert.equal(failure.nextRequest, "cleanup: delete provider [stream-fallback-unconfigured-primary]");
      }
    }
    const retry = check(200, JSON.stringify(incomplete));
    assert.deepEqual(retry.tests, []);
    assert.equal(retry.nextRequest, item.name);
    assert.equal(retry.attempt, "1");
    const exhausted = check(200, JSON.stringify(incomplete), MAX_POLL_ATTEMPTS);
    assert.equal(exhausted.tests.length, 1);
    assert.equal(exhausted.tests[0].passed, false);
    assert.match(exhausted.tests[0].err.message, catalogRead ? /catalog does not list gpt-4o-mini/ : /no fallback attempt/);
    assert.equal(exhausted.nextRequest, "cleanup: delete provider [stream-fallback-unconfigured-primary]");
    for (const status of [401, 429, 500]) {
      const failure = check(status, "upstream read failed");
      assert.equal(failure.tests.length, 1);
      assert.equal(failure.tests[0].passed, false);
      assert.match(failure.tests[0].err.message, new RegExp(`HTTP ${status}: upstream read failed`));
      assert.equal(failure.nextRequest, "cleanup: delete provider [stream-fallback-unconfigured-primary]");
    }
  }
});

test("routing-wiring: cleanup reports the gateway response for unexpected statuses", () => {
  const source = scriptFor("Stream fallback with an unconfigured primary / Cleanup / cleanup: delete provider [stream-fallback-unconfigured-primary]", "test", routingWiring);
  for (const status of [200, 204, 404, 503]) {
    const { pm, state } = sandbox({ responseCode: status, responseBody: "database unavailable" });
    pm.expect = (actual, message) => ({ to: { include: (expected) => assert.ok(actual.includes(expected), message) } });
    new Function("pm", source)(pm);
    assert.equal(state.tests.length, 1);
    if (status === 503) {
      assert.equal(state.tests[0].passed, false);
      assert.match(state.tests[0].err.message, /503.*database unavailable/);
    } else {
      assert.equal(state.tests[0].passed, true);
    }
  }
});

// Each key's alias target is checked on a request pinned to that key: an unpinned request picks its
// key at random, so a check that needs both keys to serve fails whenever every sample lands on one.
test("routing-wiring: the alias-collision case checks each key's alias target on a pinned request", () => {
  const checks = requestsIn("An alias defined on two keys").filter((item) =>
    (item.event || []).some((e) => e.script.exec.join("\n").includes("resolved_key_alias")),
  );
  assert.ok(checks.length > 0, "no request checks the resolved alias");
  const pinned = new Set();
  for (const item of checks) {
    const pin = (item.request.header || []).find((h) => h.key === "x-bf-api-key-id");
    assert.ok(pin, `${item.name} checks the resolved alias on an unpinned request`);
    pinned.add(pin.value);
  }
  assert.deepStrictEqual([...pinned].sort(), ["k1-{{run_id}}", "k2-{{run_id}}"]);
});

// With two equal keys, n samples all land on one key one run in 2^(n-1): 8 samples fail one run in
// 128, 24 about one in eight million.
test("routing-wiring: the weighted key split takes enough samples that a fair split shows both keys", () => {
  const samples = requestsIn("Both keys serve under weighted key selection").filter((item) => / sample \d+\/\d+ /.test(item.name));
  assert.ok(samples.length >= 24, `only ${samples.length} samples`);
});

// routingWiringRequests lists every request of the routing-wiring collection, in order.
function routingWiringRequests() {
  const out = [];
  (function walk(items) {
    for (const item of items) {
      if (item.item) walk(item.item);
      else out.push(item);
    }
  })(routingWiring.item);
  return out;
}

// listenScript returns one of a request's scripts as source text.
function listenScript(item, listen) {
  const event = (item.event || []).find((e) => e.listen === listen);
  return event ? event.script.exec.join("\n") : "";
}

// A virtual key update's provider configs are written as object literals inside the one
// JSON.stringify that builds the body, never built up and changed field by field, so the payload's
// field order is fixed (the repository's rule for E2E payloads).
test("routing-wiring: a virtual key update builds its provider configs as literals", () => {
  const updates = routingWiringRequests().filter((item) => listenScript(item, "prerequest").includes("provider_configs"));
  assert.ok(updates.length > 0, "no virtual key update found");
  for (const item of updates) {
    const src = listenScript(item, "prerequest");
    assert.ok(!/\bcfg\.\w+\s*=[^=]/.test(src) && !/\.push\(/.test(src), `${item.name} builds its payload by mutation:\n${src}`);
    let body = null;
    const pm = {
      collectionVariables: { get: () => "{}" },
      variables: { get: () => "run", replaceIn: (v) => v },
      request: { body: { update: (raw) => { body = raw; } } },
    };
    new Function("pm", src)(pm);
    const configs = JSON.parse(body).provider_configs;
    assert.ok(Array.isArray(configs) && configs.length > 0, `${item.name} sent no provider configs: ${body}`);
    for (const cfg of configs) {
      const order = ["provider", "allowed_models", "key_ids", "id", "weight"];
      const keys = Object.keys(cfg);
      assert.deepStrictEqual(keys, order.filter((k) => keys.includes(k)), `${item.name} config fields out of order: ${JSON.stringify(cfg)}`);
    }
  }
});

// Every entry of a trail check's expectAbsent is resolved like its expectSubstrings, so an entry
// naming the run's resources ({{run_id}}) is checked against what the trail really says.
test("routing-wiring: a trail check resolves run variables in the lines it expects absent", () => {
  const check = routingWiringRequests().find((item) => /var absent = \[/.test(listenScript(item, "test")));
  assert.ok(check, "no trail check with expectAbsent found");
  let src = listenScript(check, "test");
  const body = src.slice(src.indexOf("function assertNow() {") + "function assertNow() {".length, src.indexOf("\n}\nvar ok = true"));
  const probe = body.replace(/var expected = \[[^\]]*\]/, "var expected = []").replace(/var absent = \[[^\]]*\]/, 'var absent = ["foo-{{run_id}}"]');
  const pm = {
    response: { code: 200, json: () => ({ routing_engine_logs: "picked foo-run7 for the request" }) },
    variables: { replaceIn: (v) => v.split("{{run_id}}").join("run7") },
  };
  assert.throws(() => new Function("pm", probe)(pm), /should not contain/, "an absent line naming {{run_id}} was not resolved before the check");
});

// Execute the collection's own folder scripts, not a copied implementation.
const registrationFolder = JSON.parse(readFileSync(join(here, "provider-harness.json"), "utf8")).item.find(
  (item) => item.name === "378. Management-created provider prefixes route immediately (provider-prefix-registration)",
);
assert.ok(registrationFolder, "provider-prefix-registration folder is missing");
function registrationSandbox({ failStep = -1, setupFailure = "http", fixtureEnabled = true, caseIndex = 0, failCleanupStep = -1, lingeringProvider = false } = {}) {
  const values = new Map([
    ["baseUrl", "http://gateway-fixture"], ["providerErrorFixture", fixtureEnabled ? "1" : "0"],
    ["providerErrorFixtureUrl", "http://upstream-fixture"], ["setupToken", "fixture-token"],
    ["admin_auth_header", "Bearer fixture-admin"],
  ]);
  const state = { calls: [], failures: [], headers: new Map(), skipped: false };
  let step = 0;
  let cleanupStep = 0;
  const pm = {
    info: { requestName: registrationFolder.item[caseIndex].name },
    variables: { get: (key) => values.get(key), set: (key, value) => values.set(key, value), unset: (key) => values.delete(key) },
    execution: { skipRequest: () => { state.skipped = true; } },
    request: { headers: { upsert: (header) => state.headers.set(header.key, header.value) } },
    expect: (actual, message) => ({ to: { eql: (expected) => assert.strictEqual(actual, expected, message) } }),
    test: (name, fn) => { try { fn(); } catch (error) { state.failures.push({ name, error }); } },
    sendRequest: (request, callback) => {
      state.calls.push(request);
      if (request.method === "GET") {
        // A provider lookup after cleanup: 404 once removed, 200 if DELETE silently left it in place.
        callback(null, { code: lingeringProvider ? 200 : 404, text: () => "{}", json: () => ({}) });
        return;
      }
      const fail = request.method !== "DELETE" && step++ === failStep;
      const networkError = fail && setupFailure === "network";
      const badJSON = fail && setupFailure === "json";
      const badCredential = fail && setupFailure === "credential";
      const cleanupFailure = request.method === "DELETE" && cleanupStep++ === failCleanupStep;
      const body = badJSON ? SPA_FALLBACK : JSON.stringify({ virtual_key: { id: "fixture-vk", value: badCredential ? undefined : "fixture-key" } });
      callback(networkError ? new Error("connection refused") : null, networkError ? null : {
        code: (fail && !badJSON && !badCredential) || cleanupFailure ? 500 : 200, text: () => body, json: () => JSON.parse(body),
      });
    },
    response: {
      code: registrationFolder.item[caseIndex].name.includes("[EXPECT-400]") ? 400 : 503,
      text: () => JSON.stringify(pm.response.json()),
      json: () => ({ error: { message: "service unavailable", type: "no_key_supports_model" }, extra_fields: { provider: values.get("registrationTarget") } }),
      headers: { get: () => null },
    },
  };
  const run = (listen) => new Function("pm", listenScript(registrationFolder, listen))(pm);
  return { pm, state, values, run };
}

test("provider-prefix-registration: only fixture-enabled runs create providers", () => {
  const ctx = registrationSandbox({ fixtureEnabled: false });
  ctx.run("prerequest");
  assert.strictEqual(ctx.state.skipped, true);
  assert.deepStrictEqual(ctx.state.calls, []);
});

test("provider-prefix-registration: every case creates a fresh target without discovery or inference warm-up", () => {
  for (let caseIndex = 0; caseIndex < registrationFolder.item.length; caseIndex++) {
    const ctx = registrationSandbox({ caseIndex });
    ctx.run("prerequest");
    assert.deepStrictEqual(ctx.state.failures, []);
    assert.deepStrictEqual(ctx.state.calls.map((call) => call.method), ["POST", "POST", "POST"]);
    const competitor = JSON.parse(ctx.state.calls[0].body.raw);
    const target = JSON.parse(ctx.state.calls[1].body.raw);
    assert.notStrictEqual(competitor.provider, target.provider);
    for (const body of [competitor, target]) {
      assert.strictEqual(body.network_config.base_url, "http://upstream-fixture");
      assert.ok(!body.custom_provider_config.allowed_requests.list_models, "discovery must not warm the target");
    }
    const keyed = registrationFolder.item[caseIndex].name.includes("[EXPECT-400]");
    assert.strictEqual(target.custom_provider_config.is_key_less, !keyed);
    const vk = JSON.parse(ctx.state.calls[2].body.raw);
    assert.strictEqual(vk.provider_configs[0].provider, target.provider);
    assert.strictEqual(vk.provider_configs[1].provider, competitor.provider);
    assert.strictEqual(vk.provider_configs[1].weight, 1);
    assert.strictEqual(ctx.state.headers.get("x-bf-vk"), "fixture-key");
    ctx.run("test");
    assert.deepStrictEqual(ctx.state.failures, []);
    const deletes = ctx.state.calls.filter((call) => call.method === "DELETE");
    assert.strictEqual(deletes.length, 3);
    assert.ok(deletes[0].url.includes("/virtual-keys/"), "remove references before providers");
    for (const call of ctx.state.calls) {
      assert.strictEqual(call.header["X-Bifrost-Setup-Token"], "fixture-token");
      assert.strictEqual(call.header.Authorization, "Bearer fixture-admin");
    }
  }
});

test("provider-prefix-registration: failed setup stops and cleans only successfully created resources", () => {
  for (const setupFailure of ["http", "network"]) {
    for (let failStep = 0; failStep < 3; failStep++) {
      const ctx = registrationSandbox({ failStep, setupFailure });
      ctx.run("prerequest");
      assert.strictEqual(ctx.state.failures.length, 1);
      assert.strictEqual(ctx.state.calls.length, failStep + 1);
      assert.ok(!ctx.state.headers.has("x-bf-vk"));
      ctx.run("test");
      const owned = JSON.parse(ctx.values.get("registrationProviders"));
      const deletes = ctx.state.calls.filter((call) => call.method === "DELETE");
      assert.strictEqual(deletes.length, owned.length);
      for (const call of deletes) assert.ok(owned.some((name) => call.url.endsWith(encodeURIComponent(name))));
    }
  }
  const ctx = registrationSandbox({ failStep: 2, setupFailure: "json" });
  ctx.run("prerequest");
  assert.strictEqual(ctx.state.failures.length, 1, "non-JSON VK responses must fail a named assertion, not throw");
  ctx.run("test");
  assert.strictEqual(ctx.state.calls.filter((call) => call.method === "DELETE").length, 2);
  const invalidCredential = registrationSandbox({ failStep: 2, setupFailure: "credential" });
  invalidCredential.run("prerequest");
  assert.strictEqual(invalidCredential.state.failures.length, 1);
  assert.ok(!invalidCredential.state.headers.has("x-bf-vk"));
  invalidCredential.run("test");
  assert.strictEqual(invalidCredential.state.calls.filter((call) => call.method === "DELETE").length, 3, "a returned VK id still belongs to this case");
});

test("provider-prefix-registration: failed cleanup is reported and remaining resources are still removed", () => {
  const ctx = registrationSandbox({ failCleanupStep: 0 });
  ctx.run("prerequest");
  ctx.run("test");
  assert.strictEqual(ctx.state.failures.length, 1);
  assert.ok(ctx.state.failures[0].name.includes("cleanup"));
  assert.strictEqual(ctx.state.calls.filter((call) => call.method === "DELETE").length, 3);
});

test("provider-prefix-registration: cleanup confirms each provider is gone, not only that DELETE answered 200", () => {
  const ctx = registrationSandbox();
  ctx.run("prerequest");
  ctx.run("test");
  assert.deepStrictEqual(ctx.state.failures, []);
  const lookups = ctx.state.calls.filter((call) => call.method === "GET");
  assert.strictEqual(lookups.length, 2, "each created provider is looked up after its DELETE");
  for (const call of lookups) assert.ok(call.url.includes("/api/providers/"));
  const lingering = registrationSandbox({ lingeringProvider: true });
  lingering.run("prerequest");
  lingering.run("test");
  assert.strictEqual(lingering.state.failures.length, 2, "a provider still present after a 200 DELETE must fail cleanup");
  for (const failure of lingering.state.failures) assert.ok(failure.name.includes("cleanup removed"));
});

test("provider-prefix-registration: wrong provider, unexpected status, and non-JSON replies fail and still clean up", () => {
  for (const failure of ["provider", "status", "json"]) {
    const ctx = registrationSandbox();
    ctx.run("prerequest");
    if (failure === "provider") ctx.pm.response.json = () => ({ error: { message: "service unavailable" }, extra_fields: { provider: "wrong-provider" } });
    if (failure === "status") ctx.pm.response.code = 200;
    if (failure === "json") {
      ctx.pm.response.text = () => SPA_FALLBACK;
      ctx.pm.response.json = () => { throw new Error("not JSON"); };
    }
    ctx.run("test");
    assert.ok(ctx.state.failures.length > 0, `${failure} silently passed`);
    assert.strictEqual(ctx.state.calls.filter((call) => call.method === "DELETE").length, 3);
  }
});

console.log(`\n${passed} passed, ${failed} failed`);
process.exit(failed === 0 ? 0 : 1);
