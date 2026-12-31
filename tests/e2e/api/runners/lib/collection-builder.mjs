// Shared builders for the wiring/routing Postman collection generators.
//
// These emit the run-namespacing, exponential-backoff polling, cleanup-folder,
// and skip-on-missing-credential scaffolding that both the model-catalog and
// routing generators rely on. Everything here produces plain Postman v2.1 JSON;
// the generators add their scenario-specific request bodies and assertions.

import { createHash } from "node:crypto";
import { writeFileSync } from "node:fs";

export const MAX_POLL_ATTEMPTS = 8;

// --------------------------------------------------------------------------- //
// Collection / folder / request-level event scripts (arrays of JS source lines)
// --------------------------------------------------------------------------- //

// TableProvider.Name is varchar(50). Leave room for the hyphen and 12-character run ID.
// Hash the full scenario and ref so names sharing a long prefix remain distinct.
export function providerStem(name) {
  if (name.length <= 37) return name;
  const suffix = createHash("sha256").update(name).digest("hex").slice(0, 8);
  return `${name.slice(0, 28)}-${suffix}`;
}

// Build a single run id for the whole run so every created resource is
// namespaced and parallel runs never collide. Runs before every request, so it
// only sets the id once.
export function collectionPrerequest() {
  return [
    // A transport failure may skip the response script. Never start a scenario
    // until the last setup request has confirmed success.
    "if (pm.collectionVariables.get('__purge_pending')) {",
    "  pm.execution.setNextRequest(null); pm.execution.skipRequest(); return;",
    "}",
    "if (!pm.collectionVariables.get('run_id')) {",
    "  var seed = pm.variables.get('e2e_seed_prefix') || pm.environment.get('e2e_seed_prefix') || 'local';",
    // Keep the run token safe for JSON and regex aliases and at most 12 characters.
    "  var tag = String(seed).toLowerCase().replace(/[^a-z0-9]/g, '').slice(0, 3) || 'run';",
    "  var nonce = pm.variables.replaceIn('{{$guid}}').slice(0, 8);",
    "  pm.collectionVariables.set('run_id', tag + '-' + nonce);",
    "  console.log('run_id = ' + pm.collectionVariables.get('run_id'));",
    "}",
  ];
}

// Sends the gateway's setup token on every /api call. While dashboard auth is not active, OSS
// refuses /api calls that lack it (the e2e python profile sets setup_token and creates no admin).
// Inference routes ignore the header and so does /api once dashboard auth is enabled, but it is
// still added only to /api calls, and only when {{setup_token}} is set, so a run against an
// authenticated gateway can blank it with --env-var setup_token=.
export function setupTokenPrerequest() {
  return [
    "var __setupToken = pm.variables.get('setup_token');",
    "if (__setupToken && pm.request.url.getPath().indexOf('/api/') === 0) {",
    "  pm.request.headers.upsert({ key: 'X-Bifrost-Setup-Token', value: __setupToken });",
    "}",
  ];
}

// Skip the scenario when its required credentials are absent so a developer can
// run with whatever providers they have configured.
export function folderPrerequest(requiredVars) {
  return [
    `var required = ${JSON.stringify(requiredVars)};`,
    "for (var i = 0; i < required.length; i++) {",
    "  var v = required[i];",
    "  if (!pm.variables.get(v) && !pm.environment.get(v)) {",
    "    console.log('SKIP: missing ' + v);",
    "    pm.execution.skipRequest();",
    "    return;",
    "  }",
    "}",
  ];
}

// Prelude for a polling request: track the attempt counter and (on the first
// attempt) optionally settle for waitSeconds before the read.
export function pollPrerequest(waitSeconds) {
  const waitMs = Math.round((waitSeconds || 0) * 1000);
  const lines = [
    "var pollKey = '__poll_' + pm.info.requestName;",
    "var attempt = parseInt(pm.collectionVariables.get(pollKey) || '0', 10);",
    "pm.collectionVariables.set('__cur_poll_key', pollKey);",
    "pm.collectionVariables.set('__cur_poll_attempt', String(attempt));",
  ];
  if (waitMs > 0) {
    lines.push(
      `if (attempt === 0) { var __ws = Date.now(); while (Date.now() - __ws < ${waitMs}) {} }`
    );
  }
  return lines;
}

// Wrap a throwing assertion in the exponential-backoff retry loop. Only the
// terminal attempt records a pm.test, so Newman's exit code reflects the real
// outcome while intermediate retries stay silent. On terminal failure it jumps
// to the scenario cleanup so a wedged scenario tears down instead of burning
// retries on every remaining step.
//
// The attempt counter is keyed by this request's own name and read here, not from
// what pollPrerequest stashed: a polling step without that prerequest would
// otherwise re-read another step's stale counter on every retry and never reach
// the cap. With the prerequest the two read the same value.
export function pollTest(testname, assertLines, cleanupName) {
  return [
    `var maxAttempts = ${MAX_POLL_ATTEMPTS};`,
    "var pollKey = '__poll_' + pm.info.requestName;",
    "var attempt = parseInt(pm.collectionVariables.get(pollKey) || '0', 10);",
    `var cleanupReq = ${JSON.stringify(cleanupName)};`,
    "function assertNow() {",
    ...assertLines.map((l) => "  " + l),
    "}",
    "var ok = true, errMsg = '';",
    "try { assertNow(); } catch (e) { ok = false; errMsg = e.message; }",
    "if (ok) {",
    "  pm.collectionVariables.set(pollKey, '0');",
    `  pm.test(${JSON.stringify(testname)}, function () { pm.expect(true, 'assertion satisfied').to.be.true; });`,
    "} else if (attempt < maxAttempts) {",
    "  pm.collectionVariables.set(pollKey, String(attempt + 1));",
    "  var sleepMs = Math.min(250 * Math.pow(2, attempt), 4000);",
    "  var start = Date.now(); while (Date.now() - start < sleepMs) {}",
    "  pm.execution.setNextRequest(pm.info.requestName);",
    "} else {",
    "  pm.collectionVariables.set(pollKey, '0');",
    `  pm.test(${JSON.stringify(testname)}, function () { throw new Error('gave up after ' + (maxAttempts + 1) + ' attempts: ' + errMsg); });`,
    "  pm.execution.setNextRequest(cleanupReq);",
    "}",
  ];
}

// A single-shot assertion: the request is sent once and judged once. Routing
// checks use this rather than pollTest, because a poll that re-sends a request
// until the expected route appears only proves that route showed up once in
// several tries. Whatever the request depends on that settles asynchronously
// (the model catalog's live list) is waited for by an earlier polling step that
// asserts nothing about routing. On failure it jumps to the scenario cleanup.
export function singleTest(testname, assertLines, cleanupName) {
  return [
    `var cleanupReq = ${JSON.stringify(cleanupName)};`,
    "function assertNow() {",
    ...assertLines.map((l) => "  " + l),
    "}",
    "var ok = true, errMsg = '';",
    "try { assertNow(); } catch (e) { ok = false; errMsg = e.message; }",
    `pm.test(${JSON.stringify(testname)}, function () { if (!ok) { throw new Error(errMsg); } });`,
    "if (!ok) { pm.execution.setNextRequest(cleanupReq); }",
  ];
}

// The assertion lines of a catalog-readiness poll for one provider: its model
// list is non-empty and holds every model in `models` (run variables such as
// {{run_id}} resolved). Live discovery fills a provider's list when a key is
// added, so an empty list or a missing model means discovery has not landed yet.
export function catalogReadyAssertLines(jsProviderName, models) {
  return [
    `var providerName = ${jsProviderName};`,
    `var expected = ${JSON.stringify(models)}.map(function (m) { return pm.variables.replaceIn(m); });`,
    "if (pm.response.code !== 200) { throw new Error('list models status ' + pm.response.code); }",
    "var names = ((pm.response.json() || {}).models || []).filter(function (m) { return m.provider === providerName; })",
    "  .map(function (m) { return m.name; });",
    "if (names.length === 0) { throw new Error('the catalog lists no models for ' + providerName + ' yet'); }",
    "expected.forEach(function (m) {",
    "  if (names.indexOf(m) < 0) { throw new Error('the catalog does not list ' + m + ' for ' + providerName + ' yet: ' + JSON.stringify(names.slice(0, 20))); }",
    "});",
  ];
}

// A non-polling mutation assertion: status must be in `acceptable`, else jump
// to cleanup so downstream steps don't run against inconsistent state.
export function mutationTest(testname, acceptable, cleanupName) {
  return [
    `var acceptable = ${JSON.stringify(acceptable)};`,
    `var cleanupReq = ${JSON.stringify(cleanupName)};`,
    `pm.test(${JSON.stringify(testname)}, function () {`,
    "  pm.expect(acceptable, 'status ' + pm.response.code + ' body ' + pm.response.text()).to.include(pm.response.code);",
    "});",
    "if (acceptable.indexOf(pm.response.code) < 0) { pm.execution.setNextRequest(cleanupReq); }",
  ];
}

// A failed create can still own the stored provider when only its runtime reload failed.
export function nativeProviderCreateEvents(name, cleanup, owner) {
  const key = JSON.stringify(owner);
  return events(
    [
      // Newman can skip the response script on a transport failure. Only the
      // runner's own disposable gateway permits cleanup without confirmation.
      `pm.collectionVariables.unset(${key});`,
      `if (pm.environment.get('wiring_disposable_gateway') === '1') { pm.collectionVariables.set(${key}, 'cleanup'); }`,
    ],
    [
      "var created = pm.response.code === 200 || pm.response.code === 201;",
      "if (pm.response.code === 500) {",
      `  try { if (pm.response.json().error.code === 'saved_not_applied') { pm.collectionVariables.set(${key}, 'cleanup'); } } catch (_) {}`,
      "}",
      `if (pm.response.code === 409) { pm.collectionVariables.unset(${key}); }`,
      `if (created) { pm.collectionVariables.set(${key}, '1'); }`,
      ...mutationTest(name, [200, 201], cleanup),
    ],
  );
}

// A disposable gateway permits cleanup after a lost response, never key writes.
export function skipUnownedProvider(owner, cleanup) {
  const state = `pm.collectionVariables.get(${JSON.stringify(owner)})`;
  if (!cleanup) return [`if (!['1', 'cleanup'].includes(${state})) { pm.execution.skipRequest(); }`];
  return [`if (${state} !== '1') { pm.execution.setNextRequest(${JSON.stringify(cleanup)}); pm.execution.skipRequest(); }`];
}

// Cleanup steps accept already-deleted (404) so they pass whether the scenario
// reached its own delete or jumped here mid-flight.
export function cleanupTest(testname) {
  return [
    `pm.test(${JSON.stringify(testname)}, function () {`,
    "  pm.expect([200, 204, 404], 'cleanup status ' + pm.response.code).to.include(pm.response.code);",
    "});",
  ];
}

// A setup folder that deletes every provider before any scenario runs, so the
// suite starts from a clean slate. Standard (non-custom) providers are global
// singletons keyed by name — a leftover `openai`/`azure`/... from a prior or
// interrupted run makes a scenario's create fail with 409 "already exists".
// Clearing up front removes that whole class of cross-run collisions. Scenarios
// recreate every provider they need (keys resolve via Bifrost's env.<NAME>, not
// from any pre-existing provider), so nothing depends on what was there before.
//
// Implemented as a two-request loop: "list" reads all provider names into a
// queue and seeds the first target; "delete" removes the current target, then
// re-points the queue's next entry at itself until the queue drains.
export function clearProvidersFolder(requireDisposableGateway) {
  const LIST = "setup: list providers to clear";
  const DEL = "setup: delete provider";
  const listPre = [
    "pm.collectionVariables.unset('__purge_target');",
    "pm.collectionVariables.unset('__purge_queue');",
    "pm.collectionVariables.set('__purge_pending', '1');",
  ];
  const listTest = [
    "pm.test('setup: list providers', function () { pm.expect(pm.response.code, pm.response.text()).to.equal(200); });",
    "if (pm.response.code !== 200) { pm.execution.setNextRequest(null); return; }",
    "var providers;",
    "try { providers = pm.response.json().providers; } catch (e) { pm.execution.setNextRequest(null); throw e; }",
    "if (!Array.isArray(providers)) { pm.execution.setNextRequest(null); throw new Error('expected a providers list'); }",
    "if (providers.some(function (p) { return !p || typeof p.name !== 'string' || !p.name.trim() || p.name === '.' || p.name === '..'; })) {",
    "  pm.execution.setNextRequest(null); throw new Error('invalid provider name in provider list');",
    "}",
    "var provs = providers.map(function (p) { return encodeURIComponent(p.name); });",
    ...(requireDisposableGateway ? [
      "if (provs.length && pm.environment.get('wiring_disposable_gateway') !== '1') {",
      "  pm.test('external gateway must be empty', function () { throw new Error('Use a disposable gateway with no providers, or start the runner with --binary'); });",
      "  pm.execution.setNextRequest(null); return;",
      "}",
    ] : []),
    "pm.collectionVariables.unset('__purge_pending');",
    "if (provs.length === 0) { pm.collectionVariables.set('__purge_target', ''); pm.collectionVariables.set('__purge_queue', ''); return; }",
    "pm.collectionVariables.set('__purge_target', provs[0]);",
    "pm.collectionVariables.set('__purge_queue', provs.slice(1).join(','));",
    `pm.execution.setNextRequest(${JSON.stringify(DEL)});`,
  ];
  const delPre = [
    // No target → nothing to clear (empty instance, or the queue just drained):
    // skip this request and fall through to the first scenario.
    "if (!pm.collectionVariables.get('__purge_target')) { pm.execution.skipRequest(); return; }",
    "pm.collectionVariables.set('__purge_pending', '1');",
  ];
  const delTest = [
    "pm.test('setup: delete provider', function () { pm.expect([200, 204, 404], 'status ' + pm.response.code + ' body ' + pm.response.text()).to.include(pm.response.code); });",
    "if (![200, 204, 404].includes(pm.response.code)) { pm.execution.setNextRequest(null); return; }",
    "pm.collectionVariables.unset('__purge_pending');",
    "var queue = (pm.collectionVariables.get('__purge_queue') || '').split(',').filter(Boolean);",
    "if (queue.length) {",
    "  pm.collectionVariables.set('__purge_target', queue[0]);",
    "  pm.collectionVariables.set('__purge_queue', queue.slice(1).join(','));",
    `  pm.execution.setNextRequest(${JSON.stringify(DEL)});`,
    "} else {",
    "  pm.collectionVariables.set('__purge_target', '');",
    "}",
  ];
  return {
    id: "setup-clear-providers",
    name: "Setup: clear providers",
    item: [
      item("setup-list-providers", LIST, request("GET", url(["api", "providers"]), null), events(listPre, listTest)),
      item("setup-delete-provider", DEL, request("DELETE", url(["api", "providers", "{{__purge_target}}"]), null), events(delPre, delTest)),
    ],
  };
}

// --------------------------------------------------------------------------- //
// Postman item primitives
// --------------------------------------------------------------------------- //

export function url(pathSegments, query) {
  let raw = "{{base_url}}/" + pathSegments.join("/");
  if (query && query.length) {
    raw += "?" + query.map((q) => `${q.key}=${q.value}`).join("&");
  }
  const out = { raw, host: ["{{base_url}}"], path: [...pathSegments] };
  if (query && query.length) out.query = query;
  return out;
}

export function events(prerequest, test) {
  const out = [];
  if (prerequest) out.push({ listen: "prerequest", script: { type: "text/javascript", exec: prerequest } });
  if (test) out.push({ listen: "test", script: { type: "text/javascript", exec: test } });
  return out;
}

export function request(method, urlObj, body, headers) {
  const req = { method, header: [...(headers || [])], url: urlObj };
  if (body !== undefined && body !== null) {
    req.header.push({ key: "Content-Type", value: "application/json" });
    req.body = { mode: "raw", raw: JSON.stringify(body) };
  }
  return req;
}

export function item(id, name, req, evts) {
  return { id, name, event: evts, request: req };
}

/**
 * The two items that turn allow_direct_keys on for a scenario: the client config is read, kept for
 * restoreClientConfigItem to put back, and written with direct keys allowed. The server reports
 * log_retention_days 0 when it is unset but refuses 0 on a write, so an unset value is written as
 * 365, the log cleaner's default, which keeps the retention the gateway had, as the content-logging
 * suite restores it. prefix namespaces the collection variables per suite.
 */
export function allowDirectKeysItems({ sid, prefix, nextId, readName, writeName, cleanupTarget }) {
  return [
    item(nextId("read-config"), readName, request("GET", url(["api", "config"]), null), events(null, [
      `pm.test(${JSON.stringify(readName)}, function () { pm.expect(pm.response.code, pm.response.text()).to.eql(200); });`,
      `if (pm.response.code !== 200) { pm.execution.setNextRequest(${JSON.stringify(cleanupTarget)}); return; }`,
      "var cc = (pm.response.json() || {}).client_config || {};",
      "if (!(cc.log_retention_days >= 1)) { cc.log_retention_days = 365; }",
      `pm.collectionVariables.set('${prefix}_restore_${sid}', JSON.stringify({ client_config: cc }));`,
      "cc.allow_direct_keys = true;",
      `pm.collectionVariables.set('${prefix}_body_${sid}', JSON.stringify({ client_config: cc }));`,
    ])),
    item(nextId("allow-direct-keys"), writeName, putClientConfig(`{{${prefix}_body_${sid}}}`),
      events(null, mutationTest(writeName, [200], cleanupTarget))),
  ];
}

/** Teardown for allowDirectKeysItems, skipped when the scenario stopped before reading the config. */
export function restoreClientConfigItem({ sid, prefix, id, name }) {
  return item(id, name, putClientConfig(`{{${prefix}_restore_${sid}}}`),
    events([`if (!pm.collectionVariables.get('${prefix}_restore_${sid}')) { pm.execution.skipRequest(); }`], [
      // Unlike a delete, a restore that fails leaves the gateway changed, so only 200 passes.
      `pm.test(${JSON.stringify(name)}, function () {`,
      "  pm.expect(pm.response.code, 'restore status ' + pm.response.code + ' ' + pm.response.text().slice(0, 300)).to.eql(200);",
      "});",
    ]));
}

function putClientConfig(raw) {
  return { method: "PUT", header: [{ key: "Content-Type", value: "application/json" }], url: url(["api", "config"]), body: { mode: "raw", raw } };
}

// --------------------------------------------------------------------------- //
// Assembly + output
// --------------------------------------------------------------------------- //

// setupToken opts a collection into sending the setup token on its /api calls: true uses the e2e
// profile's token (tests/integrations/python/config.json), a string uses that token. Collections
// that leave it unset are generated exactly as before.
export function buildCollection({ id, name, description, expandedScenarios, extraVariables, setupToken, clearProviders = true, requireDisposableGateway = false }) {
  const tokenValue = setupToken === true ? "bifrost-e2e-setup-token" : setupToken;
  return {
    info: {
      _postman_id: id,
      name,
      description,
      schema: "https://schema.getpostman.com/json/collection/v2.1.0/collection.json",
    },
    variable: [
      { key: "base_url", value: "http://localhost:8080", type: "string" },
      { key: "run_id", value: "", type: "string" },
      { key: "__purge_target", value: "", type: "string" },
      { key: "__purge_queue", value: "", type: "string" },
      ...(extraVariables || []),
      ...(tokenValue ? [{ key: "setup_token", value: tokenValue, type: "string" }] : []),
    ],
    event: events(tokenValue ? [...collectionPrerequest(), ...setupTokenPrerequest()] : collectionPrerequest(), null),
    item: clearProviders ? [clearProvidersFolder(requireDisposableGateway), ...expandedScenarios] : expandedScenarios,
  };
}

// Resolve --out from argv, falling back to the generator's default path.
export function resolveOutPath(defaultPath) {
  const argv = process.argv.slice(2);
  const idx = argv.indexOf("--out");
  if (idx >= 0 && argv[idx + 1]) return argv[idx + 1];
  return defaultPath;
}

export function writeCollection(outPath, collection, scenarioIds) {
  writeFileSync(outPath, JSON.stringify(collection, null, 2) + "\n", "utf8");
  console.log("wrote " + outPath);
  console.log("scenarios: " + scenarioIds.length);
  for (const sid of scenarioIds) console.log("  - " + sid);
}
