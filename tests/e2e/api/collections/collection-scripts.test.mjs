// Unit tests for the inline scripts in the API management and provider collections.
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

const catalogWiring = JSON.parse(
  readFileSync(join(here, "bifrost-model-catalog-wiring.postman_collection.json"), "utf8"),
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
// strictExpectChain is pm.expect for a test that must tell a failing check from a passing one:
// to.equal compares and throws on a mismatch, and every other chained word is accepted unchecked.
function strictExpectChain(actual, message) {
  const chain = new Proxy(() => chain, {
    get: (_, prop) =>
      prop === "equal"
        ? (want) => {
            if (actual !== want) throw new Error(`${message || "expected"}: ${JSON.stringify(actual)} !== ${JSON.stringify(want)}`);
            return chain;
          }
        : chain,
    apply: () => chain,
  });
  return chain;
}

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
function sandbox({ responseBody = "", responseCode = 200, variables = {}, strictExpect = false } = {}) {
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
    variables: { get: (key) => (key in vars ? vars[key] : undefined) },
    environment: { get: () => undefined },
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
    expect: strictExpect ? strictExpectChain : expectChain,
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

test("model-catalog wiring leaves existing providers in place", () => {
  assert.ok(!catalogWiring.item.some((item) => item.id === "setup-clear-providers"));
});

test("model-catalog wiring runs the standard vLLM scenario only with a fixture URL", () => {
  const folder = catalogWiring.item.find((item) => item.name === "vLLM configured served model names (#10831)");
  const script = folder.event.find((event) => event.listen === "prerequest").script.exec.join("\n");
  assert.strictEqual(run(script, { variables: { vllm_fixture_url: "" } }).state.skipped, true);
  assert.strictEqual(run(script, { variables: { vllm_fixture_url: "http://127.0.0.1:8123" } }).state.skipped, false);
});

const SPA_FALLBACK = "<!doctype html><html><body>bifrost</body></html>";

// ── Routing - Model Routers ───────────────────────────────────────────────────
const routerFolder = collection.item.find((f) => f.name === "Routing - Model Routers");
const routerRequest = (name) => routerFolder.item.find((i) => i.name === name);
const routerStampPrerequest = scriptFor("Routing - Model Routers / Get Model Router (Before Create)", "prerequest");
const routerCreateTest = scriptFor("Routing - Model Routers / Create Model Router", "test");

// withVariables fills a raw body's {{name}} placeholders, as the runner does before it sends it.
function withVariables(raw, vars) {
  return raw.replace(/\{\{([^}]+)\}\}/g, (_, name) => vars[name]);
}

test("model router run values are stamped before the first request that reads the router", () => {
  const { vars } = run(routerStampPrerequest);
  assert.match(vars.router_id, /^e2e-model-router-\d+$/);
  assert.match(vars.router_expected_name, /^TestModelRouter-\d+$/);
  assert.strictEqual(Number(vars.router_priority_next), Number(vars.router_priority) + 1);
  const order = routerFolder.item.map((i) => i.name);
  assert.ok(order.indexOf("Get Model Router (Before Create)") < order.indexOf("Create Model Router"), "the stamp runs before the create");
  const read = withVariables(routerRequest("Get Model Router (Before Create)").request.url.raw, { ...vars, base_url: "http://gw" });
  const create = JSON.parse(withVariables(routerRequest("Create Model Router").request.body.raw, vars));
  assert.strictEqual(read, `http://gw/api/routing/model-routers/${create.id}`, "the read before the create looks up the id the create sends");
});

test("model router create and routing update send the stamped values from their body templates", () => {
  const { vars } = run(routerStampPrerequest);
  const create = JSON.parse(withVariables(routerRequest("Create Model Router").request.body.raw, vars));
  assert.strictEqual(create.id, vars.router_id);
  assert.strictEqual(create.name, vars.router_expected_name);
  assert.strictEqual(create.routing.priority, Number(vars.router_priority));
  assert.strictEqual(create.mode, "conditional");
  const update = JSON.parse(withVariables(routerRequest("Update Model Router Routing").request.body.raw, vars));
  assert.deepStrictEqual(update, { enabled: false, priority: Number(vars.router_priority) + 1 });
  for (const name of ["Create Model Router", "Update Model Router Routing"]) {
    assert.ok(!(routerRequest(name).event || []).some((e) => e.listen === "prerequest"), `${name} rewrites its body in a prerequest`);
  }
});

test("model router create fails on an id other than the one it sent, and keeps the stamped id either way", () => {
  const variables = { router_id: "e2e-model-router-1" };
  const other = run(routerCreateTest, { responseBody: JSON.stringify({ id: "server-picked" }), variables, strictExpect: true });
  assert.deepStrictEqual(other.state.tests.map((t) => t.passed), [false], "an id the server picked fails the create");
  assert.strictEqual(other.vars.router_id, "e2e-model-router-1");
  const same = run(routerCreateTest, { responseBody: JSON.stringify({ id: "e2e-model-router-1" }), variables, strictExpect: true });
  assert.deepStrictEqual(same.state.tests.map((t) => t.passed), [true], "the id it sent passes");
  assert.strictEqual(same.vars.router_id, "e2e-model-router-1");
});

test("model router folder reads the router back after its updates, before it deletes it", () => {
  const order = routerFolder.item.map((i) => i.name);
  const readBack = order.indexOf("Get Model Router (After Update)");
  assert.ok(readBack > order.indexOf("Update Model Router Targets") && readBack < order.indexOf("Delete Model Router"), JSON.stringify(order));
  assert.strictEqual(routerRequest("Get Model Router (After Update)").request.method, "GET");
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

// The sliced region asserts exactly once, as `pm.expect(pass).to.be.true`.
function gateExpect(value) {
  return {
    to: {
      be: {
        get true() {
          assert.strictEqual(value, true, "gate rejected the response");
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
    expect: gateExpect,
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
    "Get Model Router (Before Create)",
    "Get Model Config (Before Create)",
    "Get Plugin (Before Create)",
  ]) {
    assert.strictEqual(runGate({ requestName: name, code: 404, body: "{}" }), true, name);
  }
});

test("a read of the model router the folder deleted is allowed a 404, and only that", () => {
  assert.strictEqual(runGate({ requestName: "Get Model Router (After Delete)", code: 404, body: "{}" }), true);
  assert.strictEqual(runGate({ requestName: "Get Model Router (After Delete)", code: 500, body: "{}" }), false);
  assert.strictEqual(runGate({ requestName: "Get Model Router (After Create)", code: 404, body: "{}" }), false);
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

const semanticWiring = JSON.parse(readFileSync(join(here, "bifrost-semantic-cache-wiring.postman_collection.json"), "utf8"));

test("wiring: validate the whole provider list before scheduling a purge", () => {
  for (const collection of [routingWiring, semanticWiring]) {
    const check = new Function("pm", listenScript(collection.item[0].item[0], "test"));
    const verify = (providers, disposable, responseCode = 200) => {
      const { pm, state, vars } = sandbox({ responseBody: JSON.stringify({ providers }), responseCode });
      pm.expect = (actual) => ({ to: { equal: (expected) => assert.equal(actual, expected) } });
      pm.environment = { get: () => disposable };
      pm.execution.setNextRequest = (name) => { state.next = name; };
      return { run: () => check(pm), state, vars };
    };
    for (const invalid of [null, {}, { name: " " }, { name: 12 }, { name: ".." }]) {
      const result = verify([{ name: "gnani" }, invalid], "1");
      assert.throws(result.run, /provider name/);
      assert.equal(result.state.next, null);
      assert.equal(result.vars.__purge_target, undefined);
    }
    const empty = verify([]);
    empty.run();
    assert.strictEqual(empty.state.next, undefined);
    const external = verify([{ name: "gnani" }]);
    external.run();
    assert.strictEqual(external.state.next, null);
    assert.equal(external.state.tests.at(-1).passed, false);
    const failed = verify([{ name: "gnani" }], "1", 503);
    failed.run();
    assert.equal(failed.state.tests[0].passed, false);
    assert.equal(failed.state.next, null);
    assert.equal(failed.vars.__purge_target, undefined);
    const owned = verify([{ name: "gnani" }], "1");
    owned.run();
    assert.equal(owned.vars.__purge_target, "gnani");
    const encoded = verify([{ name: "test~provider" }, { name: "a,b #1" }], "1");
    encoded.run();
    assert.equal(encoded.vars.__purge_target, "test~provider");
    assert.equal(encoded.vars.__purge_queue, "a%2Cb%20%231");
  }
});

test("wiring: a lost list or delete response blocks scenario requests", () => {
  for (const collection of [routingWiring, semanticWiring]) {
    for (const step of collection.item[0].item) {
      const { pm, state } = sandbox({ variables: { run_id: "run7", __purge_target: "gnani" } });
      delete pm.response;
      pm.execution.setNextRequest = (name) => { state.next = name; };
      new Function("pm", listenScript(step, "prerequest"))(pm);
      assert.equal(state.skipped, false);
      new Function("pm", listenScript(collection, "prerequest"))(pm);
      assert.equal(state.skipped, true);
      assert.equal(state.next, null);
    }
  }
});

test("semantic cache: namespaces retain the runner's full cleanup seed independently of provider names", () => {
  const seed = "scw179700000012345";
  const { pm, vars } = sandbox({ variables: { e2e_seed_prefix: seed + "-weaviate" } });
  pm.variables.replaceIn = () => "12345678-1234-4567-8901-123456789abc";
  new Function("pm", listenScript(semanticWiring, "prerequest"))(pm);
  assert.ok(vars.run_id.length <= 12);
  assert.ok(vars.ns.startsWith(seed + "weaviate"));
  assert.match(vars.ns, /^[a-zA-Z0-9]+$/);
});

test("wiring: generated provider names fit the PostgreSQL column and stay distinct", () => {
  for (const collection of [catalogWiring, routingWiring]) {
    for (const seed of ["", "sqlstate-".repeat(40)]) {
      const { pm, vars } = sandbox({ variables: { e2e_seed_prefix: seed } });
      pm.environment = { get: () => undefined };
      pm.variables.replaceIn = (v) => v === "{{$guid}}" ? "12345678-1234-4567-8901-123456789abc" : v;
      pm.request.url = { getPath: () => "/v1" };
      new Function("pm", listenScript(collection, "prerequest"))(pm);
      const names = new Set();
      for (const { request } of wiringRequests(collection)) {
        if (request.method !== "POST" || !request.url.raw.endsWith("/api/providers")) continue;
        const name = JSON.parse(request.body.raw).provider;
        if (!name.includes("{{run_id}}")) continue;
        const resolved = name.replace("{{run_id}}", vars.run_id);
        assert.ok(resolved.length <= 50, resolved);
        assert.ok(!names.has(resolved), resolved);
        names.add(resolved);
      }
      assert.ok(names.size > 0);
    }
  }
});

test("catalog-wiring: the native model list includes exactly the supported alias and its target", () => {
  const folder = catalogWiring.item.find((item) => item.name.startsWith("Gnani lists concrete aliases"));
  const row = folder.item.find((item) => item.name.includes("provider expands only the alias"));
  const target = { id: "gnani/catalog-run7-evon", alias: "evon-V3.5" };
  for (const [data, valid] of [
    [[target], true],
    [[{ ...target, id: "gnani/catalog-other-evon" }], false],
    [[target, { id: "gnani/catalog-run7-unknown", alias: "unknown-v3.5" }], false],
    [[{ ...target, alias: "unknown-V3.5" }], false],
    [[{ ...target, alias: "evon-v3.5" }], false],
  ]) {
    const { pm, state } = sandbox({ responseBody: JSON.stringify({ data }), variables: { run_id: "run7" } });
    pm.variables.replaceIn = (s) => s.replace("{{run_id}}", pm.variables.get("run_id"));
    pm.expect = (actual) => ({ to: { have: { deep: { members: (expected) => assert.deepEqual(actual.toSorted(), expected.toSorted()) } } } });
    pm.execution.setNextRequest = (name) => { state.next = name; };
    new Function("pm", listenScript(row, "test"))(pm);
    assert.deepEqual(state.tests.map((test) => test.passed), [valid]);
    assert.equal(state.next, valid ? undefined : folder.item.at(-1).item[0].name);
  }
  const direct = folder.item.find((item) => item.name.includes("provider excludes the blacklisted alias"));
  for (const alias of [undefined, null, "", "evon-v3.5"]) {
    const data = [{ id: "gnani/evon-v3.5", alias }];
    const { pm, state } = sandbox({ responseBody: JSON.stringify({ data }) });
    pm.variables.replaceIn = (s) => s;
    pm.expect = (actual) => ({ to: { have: { deep: { members: (expected) => assert.deepStrictEqual(actual, expected) } } } });
    pm.execution.setNextRequest = (name) => { state.next = name; };
    new Function("pm", listenScript(direct, "test"))(pm);
    assert.strictEqual(state.tests[0].passed, alias == null, "alias " + JSON.stringify(alias));
    assert.equal(state.next, alias == null ? undefined : folder.item.at(-1).item[0].name);
  }
  const { pm, state } = sandbox({ responseCode: 502, responseBody: "gateway unavailable" });
  pm.execution.setNextRequest = (name) => { state.next = name; };
  new Function("pm", listenScript(row, "test"))(pm);
  assert.match(state.tests[0].err.message, /502.*gateway unavailable/);
  assert.equal(state.next, folder.item.at(-1).item[0].name);
});

test("catalog-wiring: Gnani mutations require the exact model list, including an explicit empty list", () => {
  for (const [label, expected] of [
    ["removing the provider clears its catalog entries", []],
    ["removing the provider clears its model details", []],
    ["model gone while disabled", []],
    ["details omit the disabled key", []],
    ["details restore the re-enabled key", ["evon-v3.5"]],
    ["catalog lists union of both keys' models", ["evon-v3.5", "catwiring-gnani-sibling-run7"]],
  ]) {
    const folder = catalogWiring.item.find((f) => f.item.some((r) => r.name.includes(label) && r.name.includes("[gnani-")));
    const row = folder.item.find((r) => r.name.includes(label));
    const models = expected.map((name) => ({ provider: "gnani", name }));
    for (const [body, valid] of [[{ models }, true], [{}, false], [{ models: null }, false],
      [{ models: [...models, { provider: "openai", name: "foreign" }] }, false],
      [{ models: [...models, { provider: "gnani", name: "unexpected" }] }, false]]) {
      const { pm, state } = sandbox({ responseBody: JSON.stringify(body) });
      pm.variables.replaceIn = (s) => s.replace("{{run_id}}", "run7");
      pm.info = { requestName: row.name };
      pm.collectionVariables.set("__poll_" + row.name, "99");
      pm.execution.setNextRequest = (name) => { state.next = name; };
      new Function("pm", listenScript(row, "test"))(pm);
      assert.deepEqual(state.tests.map((test) => test.passed), [valid], label);
      assert.equal(state.next, valid ? undefined : folder.item.at(-1).item[0].name);
    }
  }
});

test("catalog-wiring: custom provider details reject foreign rows even while disabled", () => {
  const folder = catalogWiring.item.find((item) => item.name.startsWith("Disabled key drops models, re-enable restores (openai)"));
  const details = folder.item.filter((item) => item.name.includes("details "));
  assert.equal(details.length, 2);
  for (const row of details) {
    const provider = JSON.parse(folder.item[0].request.body.raw).provider.replace("{{run_id}}", "run7");
    const expected = row.name.includes("restore") ? [{ provider, name: "gpt-4o" }] : [];
    for (const models of [expected, [...expected, { provider: "gemini", name: "foreign" }]]) {
      const { pm, state } = sandbox({ responseBody: JSON.stringify({ models }), variables: { run_id: "run7" } });
      pm.variables.replaceIn = (s) => s.replace("{{run_id}}", "run7");
      pm.info = { requestName: row.name };
      pm.collectionVariables.set("__poll_" + row.name, "99");
      pm.execution.setNextRequest = (name) => { state.next = name; };
      new Function("pm", listenScript(row, "test"))(pm);
      assert.deepEqual(state.tests.map((t) => t.passed), [models === expected], row.name);
      assert.equal(state.next, models === expected ? undefined : folder.item.at(-1).item[0].name);
    }
  }
});

test("routing-wiring: Gnani chat requires a nonempty choices array", () => {
  const folder = routingWiring.item.find((f) => f.name.startsWith("Gnani routes a concrete regex alias"));
  const row = folder.item.find((r) => r.name.includes("key serves the expanded alias (OpenAI chat)"));
  const routing_info = { provider: "gnani", key: "catwiring-rt-gnani-pattern-alias-route-k1-run7", resolved_key_alias: { model_id: "evon-v3.5" } };
  for (const choices of [[{}], [], {}, "invalid"]) {
    const responseBody = JSON.stringify({ choices, extra_fields: { routing_info } });
    const { pm, state } = sandbox({ responseBody, variables: { run_id: "run7" } });
    pm.execution.setNextRequest = () => {};
    new Function("pm", listenScript(row, "test"))(pm);
    assert.deepEqual(state.tests.map((t) => t.passed), [Array.isArray(choices) && choices.length > 0]);
  }
});

test("native provider teardown distinguishes a saved create from a rejected create", () => {
  for (const [collection, title] of [[catalogWiring, "Gnani lists concrete aliases"], [routingWiring, "Gnani routes a concrete regex alias"], [routingWiring, "Wildcard blacklist and key deletion"]]) {
    const folder = collection.item.find((item) => item.name.startsWith(title));
    const create = folder.item[0];
    const cleanup = folder.item.at(-1).item[0];
    for (const [responseCode, responseBody, saved, disposable] of [
      [200, "{}", true], [201, "{}", true], [409, "{}", false], [500, '{"error":{"code":"saved_not_applied"}}', true],
      [500, '{"error":{"code":"internal_error"}}', false], [500, "invalid JSON", false],
      [504, "", false], [504, "", true, "1"], [409, "{}", false, "1"],
      [null, "", false], [null, "", true, "1"],
    ]) {
      const owner = collection === catalogWiring ? "owns_provider_gnani-pattern-alias" : "owns_gnani";
      const variables = responseCode === 409 ? { [owner]: "1" } : {};
      const { pm, state } = sandbox({ responseCode, responseBody, variables });
      pm.environment = { get: (name) => name === "wiring_disposable_gateway" ? disposable : undefined };
      pm.expect = (allowed) => ({ to: { include: (code) => assert.ok(allowed.includes(code)) } });
      pm.execution.setNextRequest = (name) => { state.next = name; };
      new Function("pm", listenScript(create, "prerequest"))(pm);
      const created = responseCode === 200 || responseCode === 201;
      if (responseCode !== null) {
        new Function("pm", listenScript(create, "test"))(pm);
        assert.equal(state.tests[0].passed, created);
        assert.equal(state.next, created ? undefined : cleanup.name);
      }
      for (const mutation of folder.item.filter((row) => row !== create && row.request?.method !== "GET" && row.request?.url.raw.includes("/api/providers/"))) {
        state.skipped = false;
        state.next = undefined;
        new Function("pm", listenScript(mutation, "prerequest"))(pm);
        assert.equal(state.skipped, !created, mutation.name);
        assert.equal(state.next, created ? undefined : cleanup.name);
      }
      state.skipped = false;
      if (created) {
        pm.response.code = 400;
        new Function("pm", listenScript(folder.item[1], "test"))(pm);
        assert.equal(state.next, cleanup.name);
      }
      new Function("pm", listenScript(cleanup, "prerequest"))(pm);
      assert.equal(state.skipped, !saved);
    }
  }
});

test("realtime probes check the admission result and upstream calls before cleanup", () => {
  function verify(folder, label, result, valid, status = 200) {
    const row = folder.item.find((item) => item.name.includes(label));
    const { pm, state } = sandbox({ responseCode: status, responseBody: JSON.stringify(result) });
    pm.expect = (value) => ({ to: { equal: (expected) => assert.strictEqual(value, expected) } });
    pm.execution.setNextRequest = (name) => { state.next = name; };
    new Function("pm", listenScript(row, "test"))(pm);
    assert.deepStrictEqual(state.tests.map((t) => t.passed), [valid], label);
    assert.strictEqual(state.next, valid ? undefined : folder.item.at(-1).item[0].name);
  }
  const prisma = routingWiring.item.find((f) => f.name.startsWith("Prisma transcription checks"));
  const allowed = (model) => ({ dials: 1, selected: true, event: { type: "session.created", session: { audio: { input: { transcription: { model } } } } } });
  const ok = allowed("prisma-v3.0");
  const blocked = { dials: 0, selected: false, event: { type: "error", error: { type: "server_error", message: "Model 'prisma-v3.0' is not allowed" } } };
  verify(prisma, "Prisma opens", ok, true);
  verify(prisma, "Prisma opens", allowed("prisma-v2.5"), false);
  verify(prisma, "Prisma opens", { ...ok, selected: false }, false);
  verify(prisma, "Prisma opens", ok, false, 502);
  verify(prisma, "before dialing Prisma", blocked, true);
  verify(prisma, "before dialing Prisma", { ...blocked, dials: 1 }, false);
  verify(prisma, "before dialing Prisma", blocked, false, 504);

  const realtime = routingWiring.item.find((f) => f.name.startsWith("Realtime query and WebRTC"));
  const error = { type: "invalid_request_error", message: "no keys found for provider: openai and model: gpt-realtime" };
  for (const [name, opened, denied] of [
    ["query", { type: "session.created", session: { model: "gpt-realtime" } }, { type: "error", error }],
    ["SDP", { status: 403, error: { ...error, message: "fixture received SDP" } }, { status: 400, error }],
  ]) {
    verify(realtime, name + " opens", { ...ok, event: opened }, true);
    verify(realtime, name + " opens", { ...ok, event: opened, selected: false }, false);
    verify(realtime, name + " refused", { ...blocked, event: denied }, true);
    verify(realtime, name + " refused", { ...blocked, event: denied, dials: 1 }, false);
  }
});

test("Prisma wiring sends its virtual key only to a local fixture on a disposable gateway", () => {
  const folder = routingWiring.item.find((item) => item.name.startsWith("Prisma transcription checks"));
  const local = "http://127.0.0.1:18432";
  for (const [marker, fixture, gateway, skip] of [
    ["1", local, local, false], ["0", local, local, true], [undefined, local, local, true],
    ["1", "https://example.com", local, true], ["1", local, "https://example.com", true],
  ]) {
    const { pm, state } = sandbox({ variables: { realtimeFixture: fixture, base_url: gateway } });
    pm.environment = { get: () => marker };
    new Function("pm", listenScript(folder, "prerequest"))(pm);
    assert.equal(state.skipped, skip);
  }
});

test("routing-wiring: a seed with quotes, backslashes and regex metacharacters produces a literal routable alias", () => {
  const folder = routingWiring.item.find((item) => item.name.startsWith("Gnani routes a concrete regex alias"));
  const { pm, vars } = sandbox({ variables: { gnaniConfigured: "1", e2e_seed_prefix: 'sqlstate+.\\x"y' } });
  pm.request.url = { getPath: () => "/v1" };
  pm.variables.replaceIn = (v) => v === "{{$guid}}" ? "12345678-1234-4567-8901-123456789abc" : v;
  new Function("pm", listenScript(routingWiring, "prerequest"))(pm);
  assert.match(vars.run_id, /^[a-z0-9-]+$/);
  assert.doesNotMatch(vars.run_id, /sqlstate/i);
  new Function("pm", listenScript(folder, "prerequest"))(pm);
  const row = folder.item.find((item) => item.name.includes("add key k1"));
  const body = JSON.parse(row.request.body.raw.replace(/{{(\w+)}}/g, (_, key) => vars[key]));
  const [pattern] = Object.keys(body.aliases);
  const alias = new RegExp(pattern.slice("regex:".length));
  assert.deepStrictEqual(alias.exec(body.models[0])?.slice(1), ["evon"]);
  assert.strictEqual(alias.test(body.models[0].replace(vars.run_id, "other")), false);
});

test("catalog-wiring: an alias must resolve through the expected Gnani key", () => {
  const folder = catalogWiring.item.find((f) => f.name === "Alias resolves to underlying model at inference (gnani)");
  const row = folder.item.find((item) => item.name.includes("alias resolves to underlying model"));
  const route = { provider: "gnani", model: "catwiring-alias-gnani-run7", key: "catwiring-mc-gnani-alias-resolution-k1-run7", resolved_key_alias: { model_id: "evon-v3.5" } };
  for (const [routing_info, choices, valid] of [
    [route, [{}], true], [route, {}, false], [undefined, [{}], false],
    [{ ...route, key: "other" }, [{}], false], [{ ...route, provider: "openai" }, [{}], false],
    [{ ...route, resolved_key_alias: undefined }, [{}], false], [{ ...route, model: "evon-v3.5" }, [{}], false],
  ]) {
    const body = { choices, model: "evon-v3.5", extra_fields: { routing_info } };
    const { pm, state } = sandbox({ responseBody: JSON.stringify(body) });
    pm.variables.replaceIn = (s) => s.replace("{{run_id}}", "run7");
    pm.execution.setNextRequest = (name) => { state.next = name; };
    new Function("pm", listenScript(row, "test"))(pm);
    assert.deepStrictEqual(state.tests.map((t) => t.passed), [valid]);
    assert.strictEqual(state.next, valid ? undefined : folder.item.at(-1).item[0].name);
  }
});

test("routing-wiring: deleting the direct Gnani key jumps to cleanup only on failure", () => {
  const folder = routingWiring.item.find((f) => f.name.startsWith("Wildcard blacklist and key deletion"));
  const row = folder.item.find((r) => r.name.includes("delete the direct Evon key"));
  assert.strictEqual(row.request.method, "DELETE");
  assert.strictEqual(row.request.url.raw.replace("{{run_id}}", "run7"), "{{base_url}}/api/providers/gnani/keys/k1-run7");
  for (const responseCode of [200, 204, 404]) {
    const { pm, state } = sandbox({ responseCode });
    pm.expect = (allowed) => ({ to: { include: (code) => assert.ok(allowed.includes(code)) } });
    pm.execution.setNextRequest = (name) => { state.next = name; };
    new Function("pm", listenScript(row, "test"))(pm);
    assert.deepStrictEqual(state.tests.map((t) => t.passed), [responseCode !== 404]);
    assert.strictEqual(state.next, responseCode === 404 ? folder.item.at(-1).item[0].name : undefined);
  }
});

test("routing-wiring: a Gnani key refusal identifies the exact model and provider without a selected key", () => {
  const row = requestsIn("Gnani routes a concrete regex alias").find((item) => item.name.includes("key rejects a direct request"));
  const check = new Function("pm", listenScript(row, "test"));
  const expected = { type: "no_key_supports_model", error: { message: "no keys found that support model: evon-v3.5" }, extra_fields: { provider: "gnani", routing_info: {} } };
  const folder = routingWiring.item.find((item) => item.name.startsWith("Gnani routes a concrete regex alias"));
  function verify(body, error, headerKey) {
    const { pm, state } = sandbox({ responseCode: 400, responseBody: JSON.stringify(body) });
    pm.variables.replaceIn = (value) => value;
    pm.response.headers = { get: () => headerKey };
    pm.execution.setNextRequest = (name) => { state.next = name; };
    check(pm);
    assert.deepStrictEqual(state.tests.map((test) => test.passed), [!error]);
    if (error) assert.match(state.tests[0].err.message, error);
    assert.strictEqual(state.next, error ? folder.item.at(-1).item[0].name : undefined);
  }
  verify(expected);
  verify({ ...expected, error: { message: "no keys found that support model: another" } }, /error message/);
  verify({ ...expected, extra_fields: { provider: "openai" } }, /error provider/);
  verify({ ...expected, extra_fields: { provider: "gnani", routing_info: { key: "selected" } } }, /unexpected selected key/);
  verify(expected, /unexpected selected key/, "selected");
});

// With two equal keys, n samples all land on one key one run in 2^(n-1): 8 samples fail one run in
// 128, 24 about one in eight million.
test("routing-wiring: the weighted key split takes enough samples that a fair split shows both keys", () => {
  const samples = requestsIn("Both keys serve under weighted key selection").filter((item) => / sample \d+\/\d+ /.test(item.name));
  assert.ok(samples.length >= 24, `only ${samples.length} samples`);
});

// List every request in collection order, including nested cleanup folders.
function wiringRequests(collection) {
  const out = [];
  (function walk(items) {
    for (const item of items) {
      if (item.item) walk(item.item);
      else out.push(item);
    }
  })(collection.item);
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
  const updates = wiringRequests(routingWiring).filter((item) => listenScript(item, "prerequest").includes("provider_configs"));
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
  const check = wiringRequests(routingWiring).find((item) => /var absent = \[/.test(listenScript(item, "test")));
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

// ── Model catalog wiring / list-models-timeout aggregate assertion ────────────
const modelCatalogWiring = JSON.parse(
  readFileSync(join(here, "bifrost-model-catalog-wiring.postman_collection.json"), "utf8"),
);

// The /v1/models assertion of the list-models-timeout scenario, run against a canned response.
// It returns whether the step's pm.test passed and the request it jumped to on failure.
const aggregateAssertion = (() => {
  const folder = modelCatalogWiring.item.find((item) => item.name.startsWith("List-models upstream cut off by the page deadline"));
  assert.ok(folder, "no list-models-timeout scenario in the model-catalog wiring collection");
  const request = folder.item.find((item) => !item.item && item.name.includes("aggregate keeps last-known models"));
  assert.ok(request, "no aggregate assertion in the list-models-timeout scenario");
  return listenScript(request, "test");
})();
const timeoutModel = JSON.parse(aggregateAssertion.match(/var expectSubset = (\[.*\]);/)[1])[0];
const timeoutProvider = "catwiring-list-models-timeout-run7";

function runAggregateAssertion({ responseTime, body, variables = {} }) {
  const vars = { run_id: "run7", ...variables };
  const result = { passed: null, nextRequest: null };
  const pm = {
    variables: { get: (key) => vars[key] },
    response: { code: 200, responseTime, text: () => JSON.stringify(body), json: () => body },
    test: (name, fn) => {
      try {
        fn();
        result.passed = true;
      } catch {
        result.passed = false;
      }
    },
    execution: { setNextRequest: (name) => { result.nextRequest = name; } },
  };
  new Function("pm", aggregateAssertion)(pm);
  return result;
}

const failedStatus = (provider) => ({ provider, status: "list_models_failed", error: { error: { message: "page deadline" } } });
const validAggregate = {
  data: [{ id: `${timeoutProvider}/${timeoutModel}` }, { id: "openai/gpt-4o" }],
  key_statuses: [failedStatus(timeoutProvider)],
};

test("model-catalog-wiring: a 10s aggregate with the last-known model and a failed status passes", () => {
  const result = runAggregateAssertion({ responseTime: 10050, body: validAggregate, variables: { clean_server: "true" } });
  assert.strictEqual(result.passed, true);
  assert.strictEqual(result.nextRequest, null);
});

test("model-catalog-wiring: an aggregate faster than the page deadline is rejected", () => {
  const result = runAggregateAssertion({ responseTime: 40, body: validAggregate, variables: { clean_server: "true" } });
  assert.strictEqual(result.passed, false);
  assert.ok(result.nextRequest, "a failed assertion must jump to the scenario cleanup");
});

test("model-catalog-wiring: an aggregate past the upper bound is rejected on a clean server only", () => {
  assert.strictEqual(runAggregateAssertion({ responseTime: 14000, body: validAggregate, variables: { clean_server: "true" } }).passed, false);
  assert.strictEqual(runAggregateAssertion({ responseTime: 14000, body: validAggregate }).passed, true);
});

test("model-catalog-wiring: an aggregate missing the last-known model is rejected", () => {
  const body = { ...validAggregate, data: [{ id: "openai/gpt-4o" }] };
  assert.strictEqual(runAggregateAssertion({ responseTime: 10050, body, variables: { clean_server: "true" } }).passed, false);
});

test("model-catalog-wiring: a failed status for another provider does not satisfy the assertion", () => {
  const body = { ...validAggregate, key_statuses: [failedStatus("openai")] };
  assert.strictEqual(runAggregateAssertion({ responseTime: 10050, body, variables: { clean_server: "true" } }).passed, false);
});

// Exercise provider-harness assertions with valid and misleading wire responses.
// A no-op expect chain would hide these regressions, so this sandbox evaluates
// the small Chai subset used by the scripts and records real assertion failures.
function streamExpect(actual, message) {
  let negate = false;
  const chain = new Proxy({}, {
    get(_, key) {
      if (["to", "be", "at"].includes(key)) return chain;
      if (key === "not") { negate = !negate; return chain; }
      const checks = {
        equal: (expected) => actual === expected,
        include: (expected) => actual.includes(expected),
        above: (expected) => actual > expected,
        below: (expected) => actual < expected,
        least: (expected) => actual >= expected,
      };
      assert.ok(key in checks, `unsupported assertion: ${String(key)}`);
      return (expected) => assert.ok(negate ? !checks[key](expected) : checks[key](expected), message);
    },
  });
  return chain;
}

const providerHarness = JSON.parse(readFileSync(join(here, "provider-harness.json"), "utf8"));

test("Gnani search streams require a clean terminator after the answer", () => {
  const folder = providerHarness.item.find((f) => f.name.includes("Gnani AI"));
  const row = folder.item.find((r) => r.name.includes("chat streams sources before the answer"));
  const source = { citations: ["https://example.org"], search_results: [{ url: "https://example.org" }] };
  const text = { choices: [{ delta: { content: "answer" } }] };
  const error = { error: { message: "upstream failed" } };
  for (const [tail, valid] of [[["[DONE]"], true], [[], false], [[error], false], [[error, "[DONE]"], false]]) {
    const responseBody = [source, text, ...tail].map((v) => "data: " + (v === "[DONE]" ? v : JSON.stringify(v))).join("\n\n");
    const { pm, state } = sandbox({ responseBody, strictExpect: true });
    new Function("pm", listenScript(row, "test"))(pm);
    assert.equal(state.tests.every((t) => t.passed), valid);
  }
});

const idleFolder = providerHarness.item.find((f) => f.name.includes("Stream idle timeout excludes consumer processing"));
assert.ok(idleFolder, "stream idle regression folder missing");

test("provider harness requests are runnable items, not folder events", () => {
  for (const folder of providerHarness.item) {
    for (const event of folder.event || []) {
      assert.ok(!event.request, `${folder.name}: move ${event.name} to the folder's item array`);
    }
  }
});

// A model router has no fallbacks of its own: each target carries them, and the router API refuses
// an unknown field with a 400. Every provider-harness script that creates a router must put its
// fallbacks on the targets.
test("provider harness model routers carry their fallbacks on their targets", () => {
  const offenders = [];
  (function walk(items, trail) {
    for (const item of items) {
      const here = [...trail, item.name];
      if (item.item) walk(item.item, here);
      for (const event of item.event || []) {
        const src = (event.script && event.script.exec || []).join("\n");
        if (!src.includes("/api/routing/model-routers")) continue;
        // A router body sets fallbacks beside its targets when a script assigns body.fallbacks, or
        // writes fallbacks after the targets array in the body it sends or builds.
        const routerLevel =
          /\bbody\.fallbacks\s*=/.test(src) ||
          /call\('(?:POST|PUT)', '\/api\/routing\/model-routers[^']*', \{[^\n]*?\}\]\s*,\s*fallbacks\s*:/.test(src) ||
          /var body = \{[^\n]*?\}\]\s*,\s*fallbacks\s*:/.test(src);
        if (routerLevel) offenders.push(here.join(" / "));
      }
    }
  })(providerHarness.item, []);
  assert.deepStrictEqual(offenders, [], "router-level fallbacks in:\n" + offenders.join("\n"));
});
function runStreamAssertion(index, responseBody, responseCode = 200, responseTime = 3000, contentType = "text/event-stream") {
  const ctx = sandbox({ responseBody, responseCode });
  ctx.pm.expect = streamExpect;
  ctx.pm.response.headers = { get: (name) => name.toLowerCase() === "content-type" ? contentType : null };
  ctx.pm.response.responseTime = responseTime;
  new Function("pm", listenScript(idleFolder.item[index], "test"))(ctx.pm);
  assert.ok(ctx.state.tests.length > 0, "script registered no assertions");
  return ctx.state.tests.every((t) => t.passed);
}

const idleChunk = (content) => `data: ${JSON.stringify({ choices: [{ delta: { content } }] })}\n\n`;
const idleReceipt = {
  version: 1,
  paused_in_provider_post_hook: true,
  idle_timeout_ms: 1000,
  pause_ms: 3000,
  second_chunk_ready_before_resume: true,
};
const beforePause = `data: ${JSON.stringify({
  choices: [{ delta: { content: "before-pause" } }],
  extra_fields: { raw_response: { stream_idle_pause_fixture: idleReceipt } },
})}\n\n`;
const afterPause = idleChunk("after-pause");
const doneMarker = "data: [DONE]\n\n";
const completePauseStream = beforePause + afterPause + doneMarker;

test("idle harness accepts both chunks followed by completion", () => {
  for (const separator of ["\n", "\r\n", "\r"]) {
    assert.strictEqual(runStreamAssertion(0, completePauseStream.replaceAll("\n", separator)), true);
  }
});
test("idle harness accepts multiline data in a complete content frame", () => {
  const multiline = completePauseStream.replace('"choices":[', '"choices":\ndata: [');
  assert.strictEqual(runStreamAssertion(0, multiline), true);
});
test("idle harness rejects an unterminated completion frame", () => {
  for (const tail of ["data: [DONE]", "data: [DONE]\n"]) {
    assert.strictEqual(runStreamAssertion(0, beforePause + afterPause + tail), false);
  }
});
test("idle harness rejects a shortened fixture idle window", () => {
  for (const [idle, pause] of [[1, 3], [999, 3000]]) {
    const shortened = completePauseStream.replace('"idle_timeout_ms":1000', '"idle_timeout_ms":' + idle).replace('"pause_ms":3000', '"pause_ms":' + pause);
    assert.strictEqual(runStreamAssertion(0, shortened), false);
  }
});
for (const [name, body] of [
  ["completion before the second chunk", beforePause + doneMarker + afterPause],
  ["data after completion", completePauseStream + idleChunk("")],
  ["duplicate completion", completePauseStream + doneMarker],
  ["missing completion", beforePause + afterPause],
]) {
  test(`idle harness rejects ${name}`, () => assert.strictEqual(runStreamAssertion(0, body), false));
}

const terminalError = 'event: error\ndata: {"type":"error","error":{"message":"terminal failure","code":"bifrost_terminal_error_fixture"}}\n\n';
const fakeErrorComment = ': terminal failure bifrost_terminal_error_fixture\n\n';
const completedEvent = 'event: response.completed\ndata: {"type":"response.completed"}\n\n';
test("terminal error harness accepts a structured gateway error", () => {
  assert.strictEqual(runStreamAssertion(1, terminalError), true);
  assert.strictEqual(runStreamAssertion(1, terminalError.replaceAll("\n", "\r\n")), true);
});
test("terminal error harness joins multiline SSE data", () => {
  assert.strictEqual(runStreamAssertion(1, terminalError.replace(',"error"', ',\ndata: "error"')), true);
});
for (const [name, body] of [
  ["markers only in a comment", fakeErrorComment + completedEvent],
  ["markers in a successful event", 'event: response.completed\ndata: {"type":"response.completed","message":"terminal failure","code":"bifrost_terminal_error_fixture"}\n\n'],
  ["wrong error code", fakeErrorComment + terminalError.replace('"code":"bifrost_terminal_error_fixture"', '"code":"different_error"')],
  ["wrong error event type", terminalError.replace("event: error", "event: response.completed")],
  ["completion after the error", terminalError + completedEvent],
  ["an unterminated error frame", terminalError.trimEnd()],
]) {
  test(`terminal error harness rejects ${name}`, () => assert.strictEqual(runStreamAssertion(1, body), false));
}
test("terminal error harness retains status and timing checks", () => {
  assert.strictEqual(runStreamAssertion(1, terminalError, 500), false);
  assert.strictEqual(runStreamAssertion(1, terminalError, 200, 10000), false);
});

// Execute the collection's own folder scripts, not a copied implementation.
const registrationFolder = providerHarness.item.find(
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

// The streamed replay rows of the responses-required-replay folder, run against a stream body;
// returns the names of the pm.test blocks that failed.
const replayFolder = JSON.parse(readFileSync(join(here, "provider-harness.json"), "utf8")).item.find((item) => item.name.includes("(responses-required-replay)"));
function replayStreamRow(prefix, body) {
  assert.ok(replayFolder, "the responses-required-replay folder is missing");
  const row = replayFolder.item.find((item) => item.name.startsWith(prefix));
  assert.ok(row, `row ${prefix} is missing`);
  const failures = [];
  const expect = (actual, message) => {
    const c = {};
    c.to = c.be = c.that = c.is = c;
    c.equal = (want) => assert.strictEqual(actual, want, message);
    c.eql = (want) => assert.deepStrictEqual(actual, want, message);
    c.an = (type) => { assert.ok(type === "array" ? Array.isArray(actual) : actual !== null && typeof actual === type, message); return c; };
    Object.defineProperty(c, "not", { get: () => ({ empty: assert.ok(actual.length > 0, message) }) });
    return c;
  };
  const pm = { response: { code: 200, text: () => body }, expect, test: (name, fn) => { try { fn(); } catch (error) { failures.push(name); } } };
  new Function("pm", listenScript(row, "test"))(pm);
  return failures;
}

test("responses-required-replay: a streamed replay must end with [DONE]", () => {
  const raw = { input: [], reasoning: { effort: "low" }, tools: [{ type: "function", name: "get_weather" }] };
  const tool = `data: ${JSON.stringify({ choices: [{ index: 0, delta: { tool_calls: [{ index: 0, function: { name: "get_weather", arguments: "" } }] } }], extra_fields: { converted_request_type: "responses" } })}\n\n`;
  const args = `data: ${JSON.stringify({ choices: [{ index: 0, delta: { tool_calls: [{ index: 0, function: { arguments: "{}" } }] } }], extra_fields: { converted_request_type: "responses", raw_request: raw } })}\n\n`;
  for (const prefix of ["590.2 ", "590.4 "]) {
    const tag = prefix.trim();
    assert.deepStrictEqual(replayStreamRow(prefix, tool + args + "data: [DONE]\n\n\n"), [], `${tag}: a complete stream`);
    assert.deepStrictEqual(replayStreamRow(prefix, tool + "data: [DONE]\n\n" + args), [`${tag} stream terminates with [DONE]`], `${tag}: a delta after [DONE]`);
  }
});

// The opt-in Go fixture supplies this URL after starting the gateway and mock
// provider. Exercise the exact test scripts with the resulting HTTP responses.
const streamIdleFixtureURL = process.env.BIFROST_STREAM_IDLE_FIXTURE_URL;
if (streamIdleFixtureURL) {
  const fixture = new URL(streamIdleFixtureURL);
  assert.equal(fixture.protocol, "http:");
  assert.equal(fixture.hostname, "127.0.0.1");
  for (const [index, row] of idleFolder.item.entries()) {
    const request = row.request;
    const url = new URL(request.url.replace("{{baseUrl}}", fixture.origin));
    assert.equal(url.origin, fixture.origin);
    const send = () => fetch(url, {
      method: request.method,
      headers: request.header.map(({ key, value }) => [key, value]),
      body: request.body?.raw,
      redirect: "error",
      signal: AbortSignal.timeout(10_000),
    });
    const start = performance.now();
    try {
      const response = await send();
      const body = await response.text();
      const elapsed = performance.now() - start;
      test(`loopback HTTP fixture runs ${row.name}`, () => {
        assert.ok(runStreamAssertion(index, body, response.status, elapsed, response.headers.get("content-type")), body);
      });
      const repeated = await send();
      const repeatedBody = await repeated.text();
      test(`loopback HTTP fixture rejects a second request for ${row.name}`, () => {
        assert.strictEqual(repeated.status, 409, repeatedBody);
      });
    } catch (error) {
      test(`loopback HTTP fixture runs ${row.name}`, () => { throw error; });
    }
  }
}

console.log(`\n${passed} passed, ${failed} failed`);
process.exit(failed === 0 ? 0 : 1);
