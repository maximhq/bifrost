#!/usr/bin/env node
// Generate the model router wiring Postman collection.
//
// Model routers decide which provider, model and key serve a request: a conditional router routes
// the requests its condition takes to weighted targets, and a classifier router classifies a request
// into a tier (SIMPLE, MEDIUM or COMPLEX) with an llm, decision or semantic classifier and routes it
// to that tier's targets. Every scenario here stands up its own providers, virtual keys, teams,
// customers and routers, drives requests and asserts the route taken, the stored log row and the
// routing trail, then tears down everything it created.
//
// Every upstream is runners/provider-error-fixture.mjs, which the runner starts and passes as
// {{fixture_url}}: a target model "upstream-ok~<tag>" answers, "upstream-503~<tag>" fails, and
// "upstream-slow~<tag>" answers after 2s. The classifiers call it too, and a request whose text carries
// "TIER=SIMPLE", "TIER=MEDIUM" or "TIER=COMPLEX" is that tier to every classifier, so the suite is
// deterministic and needs no provider credentials. A fixture provider's catalog lists only the models
// its key names, so each provider's key names every model its scenario uses.
//
// Each router's condition reads the run-scoped header x-mr-case, so a router never takes a request
// from another scenario or another run. Requests are sent once and judged once; only reads of a log
// row, a router's status and the model catalog poll.
//
// Output is machine-generated: edit this script and re-run.
//
//   node build-model-router-wiring.mjs [--out path.json]

import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import {
  url,
  events,
  request,
  item,
  pollPrerequest,
  pollTest,
  singleTest,
  catalogReadyAssertLines,
  mutationTest,
  cleanupTest,
  buildCollection,
  writeCollection,
  resolveOutPath,
} from "./lib/collection-builder.mjs";

const HERE = dirname(fileURLToPath(import.meta.url));
const DEFAULT_OUT = join(HERE, "..", "collections", "bifrost-model-router-wiring.postman_collection.json");

const PREFIX = "mr-";
// The fixture models the classifiers call, served by every fixture provider's key.
const CLASSIFIER_MODELS = ["classify", "decide", "embed"];
// The upstream model each classifier type calls, as its row's routing metadata records it.
const CLASSIFIER_CALL = { llm: "classify", decision: "decide", semantic: "embed" };
// The suggestion settings an impact check needs on its router, run on demand only, every model on the
// scenario's classifier provider.
const SUGGESTION_SETTINGS = (h) => ({
  enabled: false,
  provider: h.p("cls"),
  model: "classify",
  tier: { classifier: "llm", provider: h.p("cls"), model: "classify" },
  embedding: { provider: h.p("cls"), model: "embed" },
});
// Marker phrases: a request carrying one is that tier to every fixture-backed classifier.
const PHRASES = { simple_keywords: ["TIER=SIMPLE"], medium_keywords: ["TIER=MEDIUM"], complex_keywords: ["TIER=COMPLEX"] };

// --------------------------------------------------------------------------- //
// Names
// --------------------------------------------------------------------------- //

// A run-scoped name for a scenario's provider, router, key, virtual key, team or customer.
const nameSeg = (sid, ref) => `${PREFIX}${sid}-${ref}-{{run_id}}`;
const jsName = (sid, ref) => `'${PREFIX}${sid}-${ref}-' + pm.variables.get('run_id')`;
// The value of the x-mr-case header a scenario's routers read.
const gateValue = (sid) => `${sid}-{{run_id}}`;
// The fixture model "upstream-<kind>~<sid>-<tag>".
const fixtureModel = (sid, kind, tag) => `upstream-${kind}~${sid}-${tag}`;
// The collection variable a send's saveAs keeps the provider or key that served it in.
const saveVar = (sid, name, field) => `mrsave_${sid}_${name}_${field}`;

// --------------------------------------------------------------------------- //
// Scenario authoring helpers
// --------------------------------------------------------------------------- //

// helpersFor gives a scenario's build function names bound to its id. It records every fixture model
// the scenario names, so each provider's key can serve all of them.
function helpersFor(sid) {
  const models = new Set(CLASSIFIER_MODELS);
  const h = {
    sid,
    // m("ok", "a") is the fixture model "upstream-ok~<sid>-a".
    m: (kind, tag) => {
      const name = fixtureModel(sid, kind, tag);
      models.add(name);
      return name;
    },
    // p("a") is provider a's run-scoped name; route("a", model) is the "provider/model" string.
    p: (ref) => nameSeg(sid, ref),
    route: (ref, model) => `${nameSeg(sid, ref)}/${model}`,
    // gate() is the condition every router of the scenario starts from; and(...) adds clauses to it.
    gate: () => `headers["x-mr-case"] == "${gateValue(sid)}"`,
    and: (...clauses) => [`headers["x-mr-case"] == "${gateValue(sid)}"`, ...clauses].join(" && "),
    // routerName(ref) is the name a trail line quotes.
    routerName: (ref) => nameSeg(sid, ref),
    // saved("t1", "key") is the key that served the send saved as t1, as a {{placeholder}}.
    saved: (name, field) => `{{${saveVar(sid, name, field)}}}`,
    target: (ref, model, extra = {}) => ({ providerRef: ref, model, weight: 1, ...extra }),
    tierTarget: (tier, ref, model, extra = {}) => ({ tier, providerRef: ref, model, weight: 1, ...extra }),
    models,
  };
  return h;
}

// scenario builds one scenario from a build function that returns its steps.
function scenario(id, title, description, build) {
  const h = helpersFor(id);
  const steps = build(h);
  return { id, title, description, steps, models: [...h.models] };
}

// --------------------------------------------------------------------------- //
// Shared script snippets
// --------------------------------------------------------------------------- //

// The routing info of a response: from the JSON body, or from the stream's chunks, or from the
// x-bifrost-routing-info-* headers when neither carries it.
const routingInfoLines = [
  "function routingInfoOf() {",
  "  var text = pm.response.text();",
  "  try { var j = JSON.parse(text); var r = (j.extra_fields || {}).routing_info; if (r && r.provider) { return r; } } catch (e) {}",
  "  var found = {};",
  "  text.split('\\n').forEach(function (line) {",
  "    if (line.indexOf('data: ') !== 0 || line.indexOf('[DONE]') >= 0) { return; }",
  "    try { var c = JSON.parse(line.slice(6)); var r = (c.extra_fields || {}).routing_info; if (r && r.provider) { found = r; } } catch (e) {}",
  "  });",
  "  if (found.provider) { return found; }",
  "  return { provider: pm.response.headers.get('x-bifrost-routing-info-provider'), model: pm.response.headers.get('x-bifrost-routing-info-model'), key: pm.response.headers.get('x-bifrost-routing-info-key') };",
  "}",
  "function errorMessageOf() {",
  "  try { var j = JSON.parse(pm.response.text()); return String((j.error && (j.error.message || j.error)) || j.message || ''); } catch (e) { return pm.response.text(); }",
  "}",
];

// A value written into a generated script as a JavaScript literal. JSON.stringify leaves
// <, >, / and the U+2028/U+2029 line separators as they are, so they are escaped as well.
const jsLiteral = (value) =>
  JSON.stringify(value).replace(/[<>/\u2028\u2029]/g, (c) => `\\u${c.charCodeAt(0).toString(16).padStart(4, "0")}`);

// A step's {{...}} placeholders resolved in a script string.
const resolved = (value) => `pm.variables.replaceIn(${jsLiteral(value)})`;

// --------------------------------------------------------------------------- //
// Request bodies
// --------------------------------------------------------------------------- //

function targetBody(sid, t) {
  const out = { weight: t.weight };
  if (t.tier) out.tier = t.tier;
  if (t.providerRef) out.provider = nameSeg(sid, t.providerRef);
  if (t.model) out.model = t.model;
  if (t.keyRef) out.key_id = nameSeg(sid, t.keyRef);
  if (t.ttft != null) out.ttft_timeout_ms = t.ttft;
  if (t.fallbacks) out.fallbacks = t.fallbacks.map((f) => fallbackBody(sid, f));
  return out;
}

// targetsBody writes a router step's targets. A step's fallbacks are the router's one list of
// fallbacks, which the gateway keeps on each target, as the dashboard writes them: every target the
// step does not give fallbacks of its own gets them.
function targetsBody(sid, step) {
  if (step.fallbacks && !step.targets) throw new Error(`router ${step.ref}: fallbacks are kept on targets, so the step needs targets`);
  return step.targets.map((t) => targetBody(sid, step.fallbacks && !t.fallbacks ? { ...t, fallbacks: step.fallbacks } : t));
}

// A fallback is written "ref/model" (string form; "ref" alone is the provider-only form "provider/",
// which keeps the request's model) or { providerRef, model, keyRef } (object form, which may pin a key).
function fallbackBody(sid, f) {
  if (typeof f === "string") {
    const [ref, ...model] = f.split("/");
    return `${nameSeg(sid, ref)}/${model.join("/")}`;
  }
  if (f.raw) return f.raw;
  const out = {};
  if (f.providerRef) out.provider = nameSeg(sid, f.providerRef);
  if (f.model) out.model = f.model;
  if (f.keyRef) out.key_id = f.keyRef === "unknown" ? `${PREFIX}${sid}-unknown-key-{{run_id}}` : nameSeg(sid, f.keyRef);
  return out;
}

function routingBody(sid, step) {
  const out = {
    enabled: step.enabled !== false,
    scope: step.scope || "global",
    cel_expression: step.cel,
    priority: step.priority,
  };
  if (step.scopeRef) out.scope_id = `{{scopeid_${sid}_${step.scopeRef}}}`;
  if (step.chain) out.chain = true;
  if (step.emptyTarget) out.empty_target = step.emptyTarget;
  // enabled: null leaves the field out, so the router gets the default its mode gives it.
  if (step.enabled === null) delete out.enabled;
  return out;
}

function classifierBody(sid, c) {
  const provider = nameSeg(sid, c.providerRef || "cls");
  switch (c.type) {
    case "llm":
      return { classifier: "llm", llm: { provider, model: "classify" } };
    case "decision": {
      const decision = { provider, model: "decide" };
      if (c.minConfidence != null) decision.min_confidence = c.minConfidence;
      if (c.criteria) decision.criteria = c.criteria;
      return { classifier: "decision", decision };
    }
    case "semantic": {
      const semantic = { provider, embedding_model: "embed", min_similarity: c.minSimilarity ?? 0.5 };
      return { classifier: "semantic", semantic };
    }
    default:
      throw new Error("unknown classifier " + c.type);
  }
}

function routerBody(sid, step) {
  const body = { id: nameSeg(sid, step.ref), name: step.name || nameSeg(sid, step.ref) };
  if (step.classifier) {
    Object.assign(body, classifierBody(sid, step.classifier));
    body.keywords = step.keywords === undefined ? PHRASES : step.keywords;
    if (step.classifier.session) body.session = { enabled: true };
    if (step.classifier.suggestions) body.suggestions = step.classifier.suggestions;
  } else {
    body.mode = "conditional";
  }
  if (step.mode) body.mode = step.mode;
  if (step.targets || step.fallbacks) body.targets = targetsBody(sid, step);
  body.routing = routingBody(sid, step);
  return body;
}

// --------------------------------------------------------------------------- //
// Expansion
// --------------------------------------------------------------------------- //

function expandScenario(sc) {
  const sid = sc.id;
  const items = [];
  let counter = 0;
  const nextId = (kind) => `${sid}-${kind}-${++counter}`;
  const names = new Set();
  const uniq = (label) => {
    let name = `${label} [${sid}]`;
    for (let i = 2; names.has(name); i++) name = `${label} [${sid}] (${i})`;
    names.add(name);
    return name;
  };
  // What the scenario created, in creation order, for the generated teardown.
  const created = { providers: [], keys: [], routers: [], vks: [], teams: [], customers: [], directKeys: false };
  const cleanupTarget = `cleanup: start [${sid}]`;
  let awaitedCatalog = false;
  let lastRequestVar = `reqid_${sid}`;

  const providerModels = sc.models;

  const catalogWait = (refs) => {
    for (const ref of refs) {
      const name = uniq(`wait: the catalog lists provider ${ref}'s models`);
      const query = [{ key: "provider", value: nameSeg(sid, ref) }, { key: "limit", value: "1000" }];
      items.push(item(nextId("await-catalog"), name, request("GET", url(["api", "models"], query), null),
        events(pollPrerequest(0), pollTest(name, catalogReadyAssertLines(jsName(sid, ref), providerModels.filter((m) => m.startsWith("upstream-"))), cleanupTarget))));
    }
  };
  const awaitCatalog = () => {
    if (awaitedCatalog) return;
    awaitedCatalog = true;
    catalogWait(created.providers);
  };

  const mutation = (label, method, path, body, acceptable = [200, 201]) => {
    const name = uniq(label);
    items.push(item(nextId("mutate"), name, request(method, url(path), body), events(null, mutationTest(name, acceptable, cleanupTarget))));
  };

  // An API call whose status (and optionally message) the step asserts.
  const expectCall = (label, method, path, body, step) => {
    const name = uniq(label);
    const lines = [
      ...routingInfoLines,
      `if (pm.response.code !== ${step.expectStatus}) { throw new Error('expected status ${step.expectStatus} got ' + pm.response.code + ' body ' + pm.response.text()); }`,
    ];
    if (step.expectSubstr) {
      // The error message arrives JSON-encoded, so it is searched decoded as well as raw.
      lines.push(`var expected = ${resolved(step.expectSubstr)};`);
      lines.push("if (pm.response.text().indexOf(expected) < 0 && errorMessageOf().indexOf(expected) < 0) { throw new Error('body does not contain ' + expected + ': ' + pm.response.text()); }");
    }
    for (const line of step.check || []) lines.push(line);
    // step.query, a list of { key, value }, is the call's query string.
    items.push(item(nextId("call"), name, request(method, url(path, step.query), body), events(null, singleTest(name, lines, cleanupTarget))));
  };

  const capture = (label, method, path, body, varName, jsExpr) => {
    const name = uniq(label);
    const lines = [
      `pm.test(${jsLiteral(name)}, function () { pm.expect([200, 201], 'status ' + pm.response.code + ' body ' + pm.response.text()).to.include(pm.response.code); });`,
      "if (pm.response.code !== 200 && pm.response.code !== 201) { pm.execution.setNextRequest(" + jsLiteral(cleanupTarget) + "); return; }",
      "var j = pm.response.json() || {};",
      `pm.collectionVariables.set(${jsLiteral(varName)}, ${jsExpr} || '');`,
    ];
    items.push(item(nextId("create"), name, request(method, url(path), body), events(null, lines)));
  };

  // The headers and URL of an inference request.
  const sendRequest = (step) => {
    const headers = [];
    if (step.gate !== false) headers.push({ key: "x-mr-case", value: gateValue(sid) });
    if (step.vkRef) headers.push({ key: "x-bf-vk", value: `{{vkval_${sid}_${step.vkRef}}}` });
    if (step.pinKeyRef) headers.push({ key: "x-bf-api-key-id", value: nameSeg(sid, step.pinKeyRef) });
    if (step.keyNameRef) headers.push({ key: "x-bf-api-key", value: nameSeg(sid, step.keyNameRef) });
    if (step.session) headers.push({ key: "x-bf-session-id", value: `${sid}-${step.session}-{{run_id}}` });
    for (const [k, v] of Object.entries(step.headers || {})) headers.push({ key: k, value: v });
    headers.push({ key: "x-request-id", value: `{{${step.as || `reqid_${sid}`}}}` });
    const endpoint = step.endpoint || "chat";
    const text = step.text || "hello";
    let path;
    let body;
    if (endpoint === "responses") {
      path = ["v1", "responses"];
      body = { model: step.model, input: text };
    } else if (endpoint === "embeddings") {
      path = ["v1", "embeddings"];
      body = { model: step.model, input: text };
    } else {
      path = ["v1", "chat", "completions"];
      body = { model: step.model, messages: [{ role: "user", content: text }] };
      if (step.stream) body.stream = true;
      if (step.maxTokens) body.max_tokens = step.maxTokens;
    }
    if (step.fallbacks) body.fallbacks = step.fallbacks.map((f) => fallbackBody(sid, f));
    return request("POST", url(path, step.query), body, headers);
  };

  // The request id prerequest: a fresh x-request-id per request, kept so its log row can be read.
  const requestIdPrerequest = (varName) => [
    "var rid = 'mr-' + Date.now().toString(36) + '-' + Math.floor(Math.random() * 1e9).toString(36);",
    `pm.collectionVariables.set(${jsLiteral(varName)}, rid);`,
  ];

  const sendAssertLines = (step) => {
    const e = step.expect || {};
    const savedValue = (name, field) => `pm.collectionVariables.get(${jsLiteral(saveVar(sid, name, field))})`;
    const status = e.status ?? 200;
    const lines = [
      ...routingInfoLines,
      `if (pm.response.code !== ${status}) { throw new Error('expected status ${status} got ' + pm.response.code + ' body ' + pm.response.text().slice(0, 600)); }`,
    ];
    if (status === 200) {
      if (step.stream) {
        // A stream that ends in an error event can still report the route it took: require its end.
        lines.push("var streamLines = pm.response.text().split('\\n').map(function (l) { return l.trim(); }).filter(function (l) { return l.indexOf('data: ') === 0; });");
        lines.push("if (!streamLines.length || streamLines[streamLines.length - 1] !== 'data: [DONE]') { throw new Error('the stream did not end with data: [DONE]: ' + pm.response.text().slice(-300)); }");
        lines.push("var completionChunks = 0;");
        lines.push("streamLines.slice(0, -1).forEach(function (l) { var c = null; try { c = JSON.parse(l.slice(6)); } catch (x) { throw new Error('the stream carried a data event that is not JSON: ' + l.slice(0, 300)); } if (c && c.error) { throw new Error('the stream carried an error event: ' + l.slice(0, 300)); } if (c && c.choices && c.choices.length) { completionChunks++; } });");
        lines.push("if (!completionChunks) { throw new Error('the stream carried no completion chunk: ' + pm.response.text().slice(0, 300)); }");
      }
      lines.push("var ri = routingInfoOf();");
      if (e.provider) {
        lines.push(`var wantProvider = ${jsName(sid, e.provider)};`);
        lines.push("if (ri.provider !== wantProvider) { throw new Error('routed to provider ' + ri.provider + ', expected ' + wantProvider + ' (routing_info ' + JSON.stringify(ri) + ')'); }");
      }
      if (e.model) {
        lines.push(`var wantModel = ${resolved(e.model)};`);
        lines.push("if (ri.model !== wantModel) { throw new Error('routed to model ' + ri.model + ', expected ' + wantModel); }");
      }
      if (e.keyRef) {
        lines.push(`var wantKey = ${jsName(sid, e.keyRef)};`);
        lines.push("if (ri.key !== wantKey) { throw new Error('served by key ' + ri.key + ', expected ' + wantKey); }");
      }
      if (e.keyVar) {
        lines.push(`var wantSavedKey = ${savedValue(e.keyVar, "key")};`);
        lines.push("if (!wantSavedKey || ri.key !== wantSavedKey) { throw new Error('served by key ' + ri.key + ', expected the saved key ' + wantSavedKey); }");
      }
      if (e.keyNotRefs) {
        lines.push(`var avoidKeys = [${e.keyNotRefs.map((r) => jsName(sid, r)).join(", ")}];`);
        lines.push("if (avoidKeys.indexOf(ri.key) >= 0) { throw new Error('served by the provider key ' + ri.key + ', not the caller\\'s'); }");
      }
      if (e.keyNotVar) {
        lines.push(`var avoidKey = ${savedValue(e.keyNotVar, "key")};`);
        lines.push("if (ri.key === avoidKey) { throw new Error('served by key ' + ri.key + ', which it should no longer use'); }");
      }
      if (e.requestedProvider) {
        lines.push(`var wantRequested = ${jsName(sid, e.requestedProvider)};`);
        lines.push("if (ri.requested_provider !== wantRequested) { throw new Error('requested_provider=' + ri.requested_provider + ' expected ' + wantRequested); }");
        lines.push("if (pm.response.headers.get('x-bifrost-routing-info-requested-provider') !== wantRequested) { throw new Error('x-bifrost-routing-info-requested-provider=' + pm.response.headers.get('x-bifrost-routing-info-requested-provider')); }");
      }
      if (e.fallback != null) {
        lines.push(`if (Boolean(ri.is_fallback) !== ${e.fallback}) { throw new Error('is_fallback=' + ri.is_fallback + ' expected ${e.fallback}'); }`);
      }
      if (e.primaryProvider) {
        lines.push(`var wantPrimary = ${jsName(sid, e.primaryProvider)};`);
        lines.push("if (ri.primary_provider !== wantPrimary) { throw new Error('primary_provider=' + ri.primary_provider + ' expected ' + wantPrimary); }");
      }
      if (e.primaryModel) {
        lines.push(`if (ri.primary_model !== ${resolved(e.primaryModel)}) { throw new Error('primary_model=' + ri.primary_model); }`);
      }
      if (step.saveAs) {
        lines.push(`pm.collectionVariables.set(${jsLiteral(saveVar(sid, step.saveAs, "provider"))}, ri.provider || '');`);
        lines.push(`pm.collectionVariables.set(${jsLiteral(saveVar(sid, step.saveAs, "key"))}, ri.key || '');`);
      }
    } else {
      lines.push("var msg = errorMessageOf();");
      if (e.errorSubstr) {
        lines.push(`var wantMsg = ${resolved(e.errorSubstr)};`);
        lines.push("if (msg.indexOf(wantMsg) < 0) { throw new Error('error message ' + msg + ' does not contain ' + wantMsg); }");
      }
      if (e.errorType) {
        lines.push(`var errType = ''; try { var bj = JSON.parse(pm.response.text()); errType = (bj.error && bj.error.type) || bj.type || ''; } catch (x) {}`);
        lines.push(`if (errType !== ${jsLiteral(e.errorType)}) { throw new Error('error type ' + errType + ' expected ${e.errorType}'); }`);
      }
      if (e.errorNot) {
        lines.push(`if (msg.indexOf(${resolved(e.errorNot)}) >= 0) { throw new Error('the error is not the primary provider error: ' + msg); }`);
      }
      if (e.headerProvider) {
        lines.push(`var wantHeaderProvider = ${jsName(sid, e.headerProvider)};`);
        lines.push("if (pm.response.headers.get('x-bifrost-routing-info-provider') !== wantHeaderProvider) { throw new Error('x-bifrost-routing-info-provider=' + pm.response.headers.get('x-bifrost-routing-info-provider') + ' expected ' + wantHeaderProvider); }");
      }
      if (e.errorProvider || e.fallbackAttempts || e.noFallbackAttempts) {
        lines.push("var ef = {}; try { ef = (JSON.parse(pm.response.text()) || {}).extra_fields || {}; } catch (x) { throw new Error('the error body is not JSON: ' + pm.response.text().slice(0, 300)); }");
        lines.push("var attempts = ef.fallback_attempts || [];");
      }
      if (e.errorProvider) {
        lines.push(`var wantErrProvider = ${jsName(sid, e.errorProvider)};`);
        lines.push("if (ef.provider !== wantErrProvider) { throw new Error('extra_fields.provider=' + ef.provider + ' expected ' + wantErrProvider); }");
      }
      if (e.noFallbackAttempts) {
        lines.push("if (attempts.length) { throw new Error('fallback_attempts=' + JSON.stringify(attempts) + '; expected none'); }");
      }
      if (e.fallbackAttempts) {
        lines.push(`if (attempts.length !== ${e.fallbackAttempts.length}) { throw new Error('fallback_attempts=' + JSON.stringify(attempts)); }`);
        e.fallbackAttempts.forEach((a, i) => {
          lines.push(`var at${i} = attempts[${i}] || {};`);
          if (a.provider) lines.push(`if (at${i}.provider !== ${jsName(sid, a.provider)}) { throw new Error('fallback_attempts[${i}].provider=' + at${i}.provider); }`);
          if (a.model) lines.push(`if (at${i}.model !== ${resolved(a.model)}) { throw new Error('fallback_attempts[${i}].model=' + at${i}.model); }`);
          if (a.status) lines.push(`if (at${i}.status_code !== ${a.status}) { throw new Error('fallback_attempts[${i}].status_code=' + at${i}.status_code); }`);
          if (a.type) lines.push(`if (at${i}.type !== ${jsLiteral(a.type)}) { throw new Error('fallback_attempts[${i}].type=' + at${i}.type); }`);
          if (a.messageSubstr) lines.push(`if (String(at${i}.message || '').indexOf(${resolved(a.messageSubstr)}) < 0) { throw new Error('fallback_attempts[${i}].message=' + at${i}.message); }`);
          lines.push(`if (at${i}.skipped === true) { throw new Error('fallback_attempts[${i}] was skipped rather than tried'); }`);
        });
      }
    }
    return lines;
  };

  // The log row of a request, read by its id until it is written.
  const logRead = (step, label, assertLines) => {
    const varName = step.of || lastRequestVar;
    const name = uniq(label);
    items.push(item(nextId("log"), name, request("GET", url(["api", "logs", `{{${varName}}}`]), null),
      events(pollPrerequest(0.3), pollTest(name, [
        "if (pm.response.code !== 200) { throw new Error('log status ' + pm.response.code); }",
        "var row = pm.response.json() || {};",
        "if (!row.id) { throw new Error('no log row yet'); }",
        "if (row.status === 'processing') { throw new Error('the log row is still processing'); }",
        ...assertLines,
      ], cleanupTarget))));
  };

  for (const step of sc.steps) {
    switch (step.type) {
      case "provider": {
        // readd creates a provider the scenario deleted again, under the same name and key IDs.
        if (!step.readd) created.providers.push(step.ref);
        mutation(`create provider ${step.ref}`, "POST", ["api", "providers"], {
          provider: nameSeg(sid, step.ref),
          custom_provider_config: { base_provider_type: "openai" },
          network_config: { base_url: "{{fixture_url}}" },
        });
        // A key is named "<provider>-<key>", which is how targets, fallbacks and pins refer to it.
        for (const k of step.keys || ["k1"]) {
          created.keys.push(`${step.ref}-${k}`);
          mutation(`add key ${k} to provider ${step.ref}`, "POST", ["api", "providers", nameSeg(sid, step.ref), "keys"], {
            id: nameSeg(sid, `${step.ref}-${k}`),
            name: nameSeg(sid, `${step.ref}-${k}`),
            value: "test-key",
            models: (step.keyModels || {})[k] || providerModels,
            weight: (step.keyWeights || {})[k] ?? 1,
          });
        }
        if (step.readd) catalogWait([step.ref]);
        break;
      }
      case "customer": {
        created.customers.push(step.ref);
        capture(`create customer ${step.ref}`, "POST", ["api", "governance", "customers"], { name: nameSeg(sid, step.ref) },
          `scopeid_${sid}_${step.ref}`, "((j.customer || j).id)");
        break;
      }
      case "team": {
        created.teams.push(step.ref);
        const body = { name: nameSeg(sid, step.ref) };
        if (step.customerRef) body.customer_id = `{{scopeid_${sid}_${step.customerRef}}}`;
        capture(`create team ${step.ref}`, "POST", ["api", "governance", "teams"], body, `scopeid_${sid}_${step.ref}`, "((j.team || j).id)");
        break;
      }
      case "vk": {
        created.vks.push(step.ref);
        const body = {
          name: nameSeg(sid, step.ref),
          provider_configs: step.providers.map((pc) => ({
            provider: nameSeg(sid, pc.ref),
            weight: pc.weight ?? 1,
            allowed_models: pc.allowedModels || ["*"],
            key_ids: pc.keyRefs ? pc.keyRefs.map((r) => nameSeg(sid, r)) : ["*"],
          })),
        };
        if (step.teamRef) body.team_id = `{{scopeid_${sid}_${step.teamRef}}}`;
        const name = uniq(`create virtual key ${step.ref}`);
        items.push(item(nextId("create-vk"), name, request("POST", url(["api", "governance", "virtual-keys"]), body), events(null, [
          `pm.test(${jsLiteral(name)}, function () { pm.expect([200, 201], 'status ' + pm.response.code + ' body ' + pm.response.text()).to.include(pm.response.code); });`,
          `if (pm.response.code !== 200 && pm.response.code !== 201) { pm.execution.setNextRequest(${jsLiteral(cleanupTarget)}); return; }`,
          "var vk = (pm.response.json() || {}).virtual_key || {};",
          `pm.collectionVariables.set('vkval_${sid}_${step.ref}', vk.value || '');`,
          `pm.collectionVariables.set('scopeid_${sid}_${step.ref}', vk.id || '');`,
        ])));
        break;
      }
      case "router": {
        const body = routerBody(sid, step);
        if (step.expectStatus && step.expectStatus !== 200) {
          expectCall(step.label || `create router ${step.ref} is refused`, "POST", ["api", "routing", "model-routers"], body, step);
          break;
        }
        created.routers.push(step.ref);
        mutation(step.label || `create router ${step.ref}`, "POST", ["api", "routing", "model-routers"], body);
        break;
      }
      case "updateRouter": {
        // Replaces a router's classifier config (PUT keeps its targets and routing).
        const body = routerBody(sid, step);
        delete body.targets;
        delete body.routing;
        const path = ["api", "routing", "model-routers", nameSeg(sid, step.ref)];
        if (step.expectStatus && step.expectStatus !== 200) expectCall(step.label || `update router ${step.ref} is refused`, "PUT", path, body, step);
        else mutation(step.label || `update router ${step.ref}`, "PUT", path, body, [200]);
        break;
      }
      case "routing": {
        const body = { ...step.set };
        if (body.scopeRef) {
          body.scope_id = `{{scopeid_${sid}_${body.scopeRef}}}`;
          delete body.scopeRef;
        }
        const path = ["api", "routing", "model-routers", nameSeg(sid, step.ref), "routing"];
        if (step.expectStatus && step.expectStatus !== 200) expectCall(step.label || `update router ${step.ref}'s routing is refused`, "PUT", path, body, step);
        else mutation(step.label || `update router ${step.ref}'s routing`, "PUT", path, body, [200]);
        break;
      }
      case "targets": {
        const body = { targets: targetsBody(sid, step) };
        const path = ["api", "routing", "model-routers", nameSeg(sid, step.ref), "targets"];
        if (step.expectStatus && step.expectStatus !== 200) expectCall(step.label || `set router ${step.ref}'s targets is refused`, "PUT", path, body, step);
        else mutation(step.label || `set router ${step.ref}'s targets`, "PUT", path, body, [200]);
        break;
      }
      case "deleteRouter": {
        mutation(step.label || `delete router ${step.ref}`, "DELETE", ["api", "routing", "model-routers", nameSeg(sid, step.ref)], null, [200, 204]);
        break;
      }
      case "directKeys": {
        // Turns allow_direct_keys on for the scenario: the client config is read, kept for the
        // generated teardown to restore, and written back with direct keys allowed. The server
        // reports log_retention_days 0 when it is unset but refuses 0 on a write, so an unset value
        // is written as 365, the log cleaner's default, which keeps the retention the gateway had,
        // as the content-logging suite restores it.
        created.directKeys = true;
        const readName = uniq("read the client config");
        items.push(item(nextId("read-config"), readName, request("GET", url(["api", "config"]), null), events(null, [
          `pm.test(${jsLiteral(readName)}, function () { pm.expect(pm.response.code, pm.response.text()).to.eql(200); });`,
          `if (pm.response.code !== 200) { pm.execution.setNextRequest(${jsLiteral(cleanupTarget)}); return; }`,
          "var cc = (pm.response.json() || {}).client_config || {};",
          "if (!(cc.log_retention_days >= 1)) { cc.log_retention_days = 365; }",
          `pm.collectionVariables.set('mrdk_restore_${sid}', JSON.stringify({ client_config: cc }));`,
          "cc.allow_direct_keys = true;",
          `pm.collectionVariables.set('mrdk_body_${sid}', JSON.stringify({ client_config: cc }));`,
        ])));
        const writeName = uniq("allow direct keys");
        items.push(item(nextId("allow-direct-keys"), writeName, { method: "PUT", header: [{ key: "Content-Type", value: "application/json" }], url: url(["api", "config"]), body: { mode: "raw", raw: `{{mrdk_body_${sid}}}` } },
          events(null, mutationTest(writeName, [200], cleanupTarget))));
        break;
      }
      case "updateKey": {
        const keyId = step.keyVar ? `{{${saveVar(sid, step.keyVar, "key")}}}` : nameSeg(sid, step.keyRef);
        mutation(step.label || `update a key of provider ${step.providerRef}`, "PUT", ["api", "providers", nameSeg(sid, step.providerRef), "keys", keyId], step.body, [200]);
        break;
      }
      case "deleteProvider": {
        mutation(step.label || `delete provider ${step.ref}`, "DELETE", ["api", "providers", nameSeg(sid, step.ref)], null, [200, 204]);
        break;
      }
      case "getRouter": {
        expectCall(step.label || `read router ${step.ref}`, "GET", ["api", "routing", "model-routers", nameSeg(sid, step.ref)], null, {
          expectStatus: step.expectStatus ?? 200,
          check: ["var router = pm.response.json() || {};", ...(step.check || [])],
        });
        break;
      }
      case "catalog": {
        // Waits for the providers' catalogs now, so the next send follows the step before it with no
        // wait between them.
        awaitCatalog();
        break;
      }
      case "waitReady": {
        const name = uniq(`wait: router ${step.ref}'s classifier is ready`);
        items.push(item(nextId("await-ready"), name, request("GET", url(["api", "routing", "model-routers", nameSeg(sid, step.ref), "status"]), null),
          events(pollPrerequest(0.5), pollTest(name, [
            "var st = pm.response.json() || {};",
            "if (st.state !== 'ready') { throw new Error('classifier state ' + st.state); }",
          ], cleanupTarget))));
        break;
      }
      case "api": {
        expectCall(step.label, step.method, step.path, step.body ?? null, step);
        break;
      }
      case "send": {
        awaitCatalog();
        const varName = step.as || `reqid_${sid}`;
        lastRequestVar = varName;
        const name = uniq(step.label);
        items.push(item(nextId("send"), name, sendRequest({ ...step, as: varName }),
          events(requestIdPrerequest(varName), singleTest(name, sendAssertLines(step), cleanupTarget))));
        break;
      }
      case "distribution": {
        awaitCatalog();
        // n requests, each judged on its status; the providers that served them are counted and the
        // last one asserts which providers served, never an exact split.
        const name = uniq(step.label);
        const countVar = `__dist_${sid}_${counter}`;
        const seenVar = `__distseen_${sid}_${counter}`;
        const lines = [
          ...routingInfoLines,
          `var n = parseInt(pm.collectionVariables.get(${jsLiteral(countVar)}) || '0', 10) + 1;`,
          `var seen = JSON.parse(pm.collectionVariables.get(${jsLiteral(seenVar)}) || '{}');`,
          "if (pm.response.code !== 200) { pm.collectionVariables.set(" + jsLiteral(countVar) + ", '0'); pm.collectionVariables.set(" + jsLiteral(seenVar) + ", '{}');",
          `  pm.test(${jsLiteral(name)}, function () { throw new Error('request ' + n + ' status ' + pm.response.code + ' body ' + pm.response.text().slice(0, 400)); });`,
          `  pm.execution.setNextRequest(${jsLiteral(cleanupTarget)}); return; }`,
          "var riD = routingInfoOf();",
          `var served = ${step.by === "key" ? "riD.key" : "riD.provider"};`,
          ...(step.expectModel ? [`if (riD.model !== ${resolved(step.expectModel)}) { pm.test(${jsLiteral(name)}, function () { throw new Error('request ' + n + ' served model ' + riD.model); }); }`] : []),
          "seen[served] = (seen[served] || 0) + 1;",
          `if (n < ${step.n}) {`,
          `  pm.collectionVariables.set(${jsLiteral(countVar)}, String(n));`,
          `  pm.collectionVariables.set(${jsLiteral(seenVar)}, JSON.stringify(seen));`,
          "  pm.execution.setNextRequest(pm.info.requestName); return;",
          "}",
          `pm.collectionVariables.set(${jsLiteral(countVar)}, '0');`,
          `pm.collectionVariables.set(${jsLiteral(seenVar)}, '{}');`,
          `var all = [${(step.expectAll || []).map((r) => jsName(sid, r)).join(", ")}];`,
          `var only = [${(step.expectOnly || step.expectAll || []).map((r) => jsName(sid, r)).join(", ")}];`,
          `var shares = ${jsLiteral(Object.fromEntries(Object.entries(step.share || {})))};`,
          `var shareNames = {${Object.keys(step.share || {}).map((r) => `${jsLiteral(r)}: ${jsName(sid, r)}`).join(", ")}};`,
          `pm.test(${jsLiteral(name)}, function () {`,
          "  all.forEach(function (p) { if (!seen[p]) { throw new Error(p + ' never served: ' + JSON.stringify(seen)); } });",
          "  Object.keys(shares).forEach(function (r) { var got = (seen[shareNames[r]] || 0) / n; if (got < shares[r][0] || got > shares[r][1]) { throw new Error(shareNames[r] + ' served ' + got.toFixed(3) + ' of ' + n + ', outside ' + JSON.stringify(shares[r]) + ': ' + JSON.stringify(seen)); } });",
          "  Object.keys(seen).forEach(function (p) { if (only.indexOf(p) < 0) { throw new Error(p + ' served, outside ' + JSON.stringify(only)); } });",
          "});",
        ];
        items.push(item(nextId("distribution"), name, sendRequest({ ...step, as: `reqid_${sid}` }), events(requestIdPrerequest(`reqid_${sid}`), lines)));
        break;
      }
      case "turns": {
        // n turns of one session in a single item: each turn's routing_info is kept, then every
        // turn's log row is read, and the trails are judged against the turn before. mode is
        // "reroll" (weighted targets without fallbacks: each turn reads the binding the turn before
        // left, keeping it when the roll agrees and dropping it when the roll moves), "hold"
        // (weighted targets that are also each other's fallbacks: the session stays on the provider
        // of its first turn) or "same" (one target: every turn takes the same provider and key, with
        // the same trail from turn 2).
        awaitCatalog();
        const name = uniq(step.label);
        const headers = [{ key: "x-mr-case", value: gateValue(sid) }, { key: "Content-Type", value: "application/json" }, { key: "x-bf-session-id", value: `${sid}-${step.session}-{{run_id}}` }];
        if (step.vkRef) headers.push({ key: "x-bf-vk", value: `{{vkval_${sid}_${step.vkRef}}}` });
        const body = JSON.stringify({ model: step.model, messages: [{ role: "user", content: "hello" }] });
        const lines = [
          `var NAME = ${jsLiteral(name)};`,
          "var BASE = pm.variables.get('base_url');",
          "var TOKEN = pm.variables.get('setup_token');",
          `var HEADERS = ${jsLiteral(headers)}.map(function (h) { return { key: h.key, value: pm.variables.replaceIn(h.value) }; });`,
          `var BODY = pm.variables.replaceIn(${jsLiteral(body)});`,
          `var MODEL = ${resolved(step.model)};`,
          `var PROVIDERS = [${step.providers.map((r) => jsName(sid, r)).join(", ")}];`,
          `var N = ${step.n};`,
          "var turns = [];",
          "function rid() { return 'mr-' + Date.now().toString(36) + '-' + Math.floor(Math.random() * 1e9).toString(36); }",
          "function turn(i) {",
          "  if (i >= N) { return trails(1, []); }",
          "  var id = rid();",
          "  pm.sendRequest({ url: BASE + '/v1/chat/completions', method: 'POST', header: HEADERS.concat([{ key: 'x-request-id', value: id }]), body: { mode: 'raw', raw: BODY } }, function (err, res) {",
          "    if (err || !res || res.code !== 200) {",
          "      pm.test(NAME + ': every turn is answered', function () { throw new Error('turn ' + (i + 1) + ' status ' + (res ? res.code + ' ' + res.text().slice(0, 300) : String(err))); });",
          `      return pm.execution.setNextRequest(${jsLiteral(cleanupTarget)});`,
          "    }",
          "    var ri = {}; try { ri = ((res.json() || {}).extra_fields || {}).routing_info || {}; } catch (e) {}",
          "    turns.push({ code: res ? res.code : 0, provider: ri.provider, key: ri.key, fallback: ri.is_fallback === true, id: id, text: res ? res.text().slice(0, 300) : String(err) });",
          "    turn(i + 1);",
          "  });",
          "}",
          "function logOf(id, tries, cb) {",
          "  pm.sendRequest({ url: BASE + '/api/logs/' + encodeURIComponent(id), method: 'GET', header: TOKEN ? [{ key: 'X-Bifrost-Setup-Token', value: TOKEN }] : [] }, function (err, res) {",
          "    var j = null; try { j = res.json(); } catch (e) { j = null; }",
          "    if (!j || !j.id || j.status === 'processing') {",
          "      if (tries < 30) { return setTimeout(function () { logOf(id, tries + 1, cb); }, 300); }",
          "      pm.test(NAME + ': every turn\\'s log is written', function () { throw new Error('the log of request ' + id + ' was not written: ' + (res ? res.code + ' ' + res.text().slice(0, 200) : String(err))); });",
          `      return pm.execution.setNextRequest(${jsLiteral(cleanupTarget)});`,
          "    }",
          "    cb(String(j.routing_engine_logs || ''));",
          "  });",
          "}",
          "function trails(k, out) {",
          "  if (k >= turns.length) { return judge(out); }",
          "  logOf(turns[k].id, 0, function (t) { out.push(t); trails(k + 1, out); });",
          "}",
          "function judge(ts) {",
          "  pm.test(NAME + ': every turn is served by a target as the primary', function () {",
          "    turns.forEach(function (t, i) {",
          "      if (t.code !== 200) { throw new Error('turn ' + (i + 1) + ' status ' + t.code + ' ' + t.text); }",
          "      if (PROVIDERS.indexOf(t.provider) < 0) { throw new Error('turn ' + (i + 1) + ' served by ' + t.provider); }",
          "      if (t.fallback) { throw new Error('turn ' + (i + 1) + ' served as a fallback'); }",
          "    });",
          "  });",
        ];
        if (step.mode === "reroll") {
          lines.push(
            "  pm.test(NAME + ': both targets serve within the session', function () {",
            "    PROVIDERS.forEach(function (p) { if (!turns.some(function (t) { return t.provider === p; })) { throw new Error(p + ' never served: ' + JSON.stringify(turns.map(function (t) { return t.provider; }))); } });",
            "  });",
            "  pm.test(NAME + ': every turn reads the binding the turn before left, kept when the roll agrees and dropped when it moves', function () {",
            "    var moved = 0;",
            "    ts.forEach(function (trail, j) {",
            "      var k = j + 1; var bound = turns[k - 1].provider + '/' + MODEL;",
            "      if (turns[k].provider === turns[k - 1].provider) {",
            "        if (trail.indexOf('Session stays on ' + bound + ' for ' + MODEL + ', which routing also proposed') < 0) { throw new Error('turn ' + (k + 1) + ': ' + trail); }",
            "      } else {",
            "        moved++;",
            "        if (trail.indexOf('Session was last served by ' + bound + ' for ' + MODEL + ', which this request cannot use') < 0) { throw new Error('turn ' + (k + 1) + ': ' + trail); }",
            "      }",
            "    });",
            "    if (!moved) { throw new Error('the roll never moved'); }",
            "  });",
          );
        } else if (step.mode === "hold") {
          lines.push(
            "  pm.test(NAME + ': every turn is served by the provider of turn 1, naming the other provider when routing proposed it', function () {",
            "    var bound = turns[0].provider; var other = PROVIDERS.filter(function (p) { return p !== bound; })[0];",
            "    var keep = 'Session stays on ' + bound + '/' + MODEL + ' for ' + MODEL;",
            "    var proposedOther = 0, agreed = 0;",
            "    turns.forEach(function (t, i) { if (t.provider !== bound) { throw new Error('turn ' + (i + 1) + ' moved to ' + t.provider); } });",
            "    ts.forEach(function (trail, j) {",
            "      var differ = trail.indexOf(keep + '; routing proposed ' + other + '/' + MODEL) >= 0;",
            "      var same = trail.indexOf(keep + ', which routing also proposed') >= 0;",
            "      if (differ === same) { throw new Error('turn ' + (j + 2) + ' has neither or both forms: ' + trail); }",
            "      if (differ) { proposedOther++; } else { agreed++; }",
            "    });",
            "    if (!proposedOther || !agreed) { throw new Error('routing proposed the other provider ' + proposedOther + ' times and agreed ' + agreed + ' times'); }",
            "  });",
          );
        } else if (step.mode === "same") {
          lines.push(
            "  pm.test(NAME + ': every turn takes the same provider and key', function () {",
            "    turns.forEach(function (t, i) { if (t.provider !== turns[0].provider || t.key !== turns[0].key) { throw new Error('turn ' + (i + 1) + ' took ' + t.provider + ' / ' + t.key + ', turn 1 took ' + turns[0].provider + ' / ' + turns[0].key); } });",
            "  });",
            "  pm.test(NAME + ': the routing trail is the same from turn 2 on, timestamps aside, and holds the session', function () {",
            "    function own(t) { return t.replace(/\\[\\d+\\] /g, ''); }",
            "    var first = ts[0] || '';",
            "    if (first.indexOf('Session stays on ' + turns[0].provider + '/' + MODEL + ' for ' + MODEL + ', which routing also proposed') < 0) { throw new Error('turn 2 trail: ' + first); }",
            "    if (first.indexOf('Session reused key ' + turns[0].key + ' for ' + turns[0].provider + '/' + MODEL) < 0) { throw new Error('turn 2 trail: ' + first); }",
            "    ts.forEach(function (t, j) { if (own(t) !== own(first)) { throw new Error('turn ' + (j + 2) + ' trail differs: ' + own(t)); } });",
            "  });",
          );
        } else {
          throw new Error(`unknown turns mode ${step.mode} in scenario ${sid}`);
        }
        lines.push("}", "turn(0);");
        items.push(item(nextId("turns"), name, request("GET", url(["health"]), null), events(null, lines)));
        break;
      }
      case "log": {
        const e = step.expect || {};
        const lines = [];
        if (e.router !== undefined) {
          if (e.router === null) {
            lines.push("if (row.model_router_id) { throw new Error('the row names router ' + row.model_router_id + '; no router took the request'); }");
          } else {
            lines.push(`var wantRouter = ${jsName(sid, e.router)};`);
            lines.push("if (row.model_router_id !== wantRouter) { throw new Error('model_router_id=' + row.model_router_id + ' expected ' + wantRouter); }");
            lines.push("if (row.model_router_name !== wantRouter) { throw new Error('model_router_name=' + row.model_router_name + ' expected ' + wantRouter); }");
          }
        }
        if (e.tier !== undefined) {
          lines.push(`var wantTier = ${jsLiteral(e.tier)};`);
          lines.push("if ((row.complexity_tier || null) !== wantTier) { throw new Error('complexity_tier=' + row.complexity_tier + ' expected ' + wantTier); }");
        }
        if (e.mechanism) {
          lines.push(`if (row.complexity_mechanism !== ${jsLiteral(e.mechanism)}) { throw new Error('complexity_mechanism=' + row.complexity_mechanism + ' expected ${e.mechanism}'); }`);
        }
        if (e.provider) {
          lines.push(`var wantProv = ${jsName(sid, e.provider)};`);
          lines.push("if (row.provider !== wantProv) { throw new Error('provider=' + row.provider + ' expected ' + wantProv); }");
        }
        if (e.status) lines.push(`if (row.status !== ${jsLiteral(e.status)}) { throw new Error('status=' + row.status + ' expected ${e.status}'); }`);
        if (e.errorSubstr) {
          lines.push("var errText = JSON.stringify(row.error_details || {});");
          lines.push(`if (errText.indexOf(${resolved(e.errorSubstr)}) < 0) { throw new Error('error_details ' + errText + ' lacks the expected message'); }`);
        }
        if (e.engine) {
          lines.push("var engines = row.routing_engines_used || [];");
          lines.push(`if (engines.indexOf(${jsLiteral(e.engine)}) < 0) { throw new Error('routing_engines_used=' + JSON.stringify(engines)); }`);
        }
        if (e.noClassifierCall) {
          lines.push("var noCalls = ((row.routing_metadata || {}).calls) || [];");
          lines.push("if (noCalls.length) { throw new Error('the request called a classifier: routing_metadata.calls=' + JSON.stringify(noCalls)); }");
        }
        if (e.classifierCall) {
          lines.push("var calls = ((row.routing_metadata || {}).calls) || [];");
          lines.push(`if (!calls.some(function (c) { return c.model_used === ${jsLiteral(e.classifierCall)}; })) { throw new Error('routing_metadata.calls=' + JSON.stringify(calls)); }`);
        }
        logRead(step, step.label || "the log row records the route", lines);
        break;
      }
      case "trail": {
        const lines = ["var trail = String(row.routing_engine_logs || '');"];
        for (const s of step.has || []) {
          lines.push(`var want = ${resolved(s)};`);
          lines.push("if (trail.indexOf(want) < 0) { throw new Error('routing trail lacks ' + JSON.stringify(want) + ': ' + trail.slice(0, 1500)); }");
        }
        for (const s of step.hasNot || []) {
          lines.push(`var unwanted = ${resolved(s)};`);
          lines.push("if (trail.indexOf(unwanted) >= 0) { throw new Error('routing trail has ' + JSON.stringify(unwanted)); }");
        }
        // counts: how often a line appears, for what must happen once.
        for (const c of step.counts || []) {
          lines.push(`var counted = ${resolved(c.substring)};`);
          lines.push(`var seenTimes = trail.split(counted).length - 1;`);
          lines.push(`if (seenTimes !== ${c.count}) { throw new Error('routing trail has ' + JSON.stringify(counted) + ' ' + seenTimes + ' times, want ${c.count}: ' + trail.slice(0, 1500)); }`);
        }
        logRead(step.ofFallback ? { of: `fbid_${sid}` } : step, step.label || "the routing trail records the walk", lines);
        break;
      }
      case "fallbackLog": {
        // The row of the fallback attempt that served the last request, listed under its parent request.
        const varName = step.of || lastRequestVar;
        const name = uniq(step.label || "the fallback's own row records that it served");
        const query = [{ key: "parent_request_id", value: `{{${varName}}}` }, { key: "limit", value: "10" }];
        items.push(item(nextId("fallback-log"), name, request("GET", url(["api", "logs"], query), null),
          events(pollPrerequest(0.3), pollTest(name, [
            "if (pm.response.code !== 200) { throw new Error('logs status ' + pm.response.code); }",
            `var wantProvider = ${jsName(sid, step.expect.provider)};`,
            `var parentID = ${resolved(`{{${varName}}}`)};`,
            "var rows = ((pm.response.json() || {}).logs || []).filter(function (l) { return l.fallback_index >= 1 && l.parent_request_id === parentID; });",
            "var served = rows.filter(function (l) { return l.provider === wantProvider && l.status === 'success'; });",
            "if (!served.length) { throw new Error('no fallback row served by ' + wantProvider + ': ' + JSON.stringify(rows.map(function (l) { return [l.provider, l.status, l.fallback_index]; }))); }",
            `pm.collectionVariables.set('fbid_${sid}', served[0].id);`,
          ], cleanupTarget))));
        break;
      }
      case "logFilter": {
        // The logs list under a router filter, read until the request's row is listed.
        const varName = step.of || lastRequestVar;
        const name = uniq(step.label);
        const query = [{ key: step.param || "model_router_ids", value: nameSeg(sid, step.routerRef) }, { key: "limit", value: "50" }];
        items.push(item(nextId("log-filter"), name, request("GET", url(["api", "logs"], query), null),
          events(pollPrerequest(0.3), pollTest(name, [
            "if (pm.response.code !== 200) { throw new Error('logs status ' + pm.response.code + ' ' + pm.response.text()); }",
            `var wantId = pm.collectionVariables.get(${jsLiteral(varName)});`,
            "var rows = (pm.response.json() || {}).logs || [];",
            "var ids = rows.map(function (l) { return l.id; });",
            "if (ids.indexOf(wantId) < 0) { throw new Error('request ' + wantId + ' not listed: ' + JSON.stringify(ids.slice(0, 10))); }",
            // An endpoint that ignored the filter would list other rows too, such as the scenario's unrouted request.
            `var wantRouter = ${resolved(nameSeg(sid, step.routerRef))};`,
            "var others = rows.filter(function (l) { return l.model_router_id !== wantRouter; });",
            "if (others.length) { throw new Error('the filter listed rows of other routers: ' + JSON.stringify(others.slice(0, 5).map(function (l) { return [l.id, l.model_router_id || null]; }))); }",
          ], cleanupTarget))));
        break;
      }
      case "cleanup":
        break;
      default:
        throw new Error(`unknown step type ${step.type} in scenario ${sid}`);
    }
  }

  // Generated teardown: routers, then virtual keys, teams, customers and providers. Each delete
  // accepts 404, so a scenario that deleted something itself, or stopped early, still tears down.
  const teardown = [];
  const del = (label, path) => {
    const name = teardown.length === 0 ? cleanupTarget : `${label} [${sid}]`;
    teardown.push(item(nextId("cleanup"), name, request("DELETE", url(path), null), events(null, cleanupTest(name))));
  };
  if (created.directKeys) {
    const name = teardown.length === 0 ? cleanupTarget : `cleanup: restore the client config [${sid}]`;
    teardown.push(item(nextId("cleanup"), name, { method: "PUT", header: [{ key: "Content-Type", value: "application/json" }], url: url(["api", "config"]), body: { mode: "raw", raw: `{{mrdk_restore_${sid}}}` } },
      events([`if (!pm.collectionVariables.get('mrdk_restore_${sid}')) { pm.execution.skipRequest(); }`], [
        // Unlike a delete, a restore that fails leaves the gateway changed, so only 200 passes.
        `pm.test(${jsLiteral(name)}, function () {`,
        "  pm.expect(pm.response.code, 'restore status ' + pm.response.code + ' ' + pm.response.text().slice(0, 300)).to.eql(200);",
        "});",
      ])));
  }
  for (const ref of [...created.routers].reverse()) del(`cleanup: delete router ${ref}`, ["api", "routing", "model-routers", nameSeg(sid, ref)]);
  for (const ref of [...created.vks].reverse()) del(`cleanup: delete virtual key ${ref}`, ["api", "governance", "virtual-keys", `{{scopeid_${sid}_${ref}}}`]);
  for (const ref of [...created.teams].reverse()) del(`cleanup: delete team ${ref}`, ["api", "governance", "teams", `{{scopeid_${sid}_${ref}}}`]);
  for (const ref of [...created.customers].reverse()) del(`cleanup: delete customer ${ref}`, ["api", "governance", "customers", `{{scopeid_${sid}_${ref}}}`]);
  for (const ref of [...created.providers].reverse()) del(`cleanup: delete provider ${ref}`, ["api", "providers", nameSeg(sid, ref)]);
  if (teardown.length === 0) {
    teardown.push(item(nextId("cleanup"), cleanupTarget, request("GET", url(["health"]), null), events(null, cleanupTest(cleanupTarget))));
  }

  return { id: sid, name: sc.title, description: sc.description, item: [...items, ...teardown] };
}

// --------------------------------------------------------------------------- //
// Scenarios
// --------------------------------------------------------------------------- //

const SCENARIOS = [
  // ----- Conditions --------------------------------------------------------- //
  scenario("cel-header", "Conditional router: a header condition takes only the requests that carry it",
    "A router whose condition reads a header takes a request that carries it and routes it to its target. A request without the header is not taken: it goes to the model it asked for, and the trail shows the router passed over with the header missing.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("ok", "b"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "b", model: h.m("ok", "b") }, label: "with the header: the router's target serves" },
      { type: "log", expect: { router: "r", provider: "b", engine: "model-router" }, label: "the row names the router" },
      { type: "trail", has: [`Model router '${h.routerName("r")}'`, "→ matched, selected target"], label: "the trail names the router that took it" },
      { type: "send", gate: false, headers: { "x-mr-case": `${h.sid}-another-value-{{run_id}}` }, model: h.route("a", h.m("ok", "a")), expect: { provider: "a", model: h.m("ok", "a") }, label: "with another value of the header: the requested model serves" },
      { type: "send", gate: false, model: h.route("a", h.m("ok", "a")), expect: { provider: "a", model: h.m("ok", "a") }, label: "without the header: the requested model serves" },
      { type: "log", expect: { router: null, provider: "a" }, label: "the row names no router" },
      { type: "trail", has: [`Model router '${h.routerName("r")}'`, "→ no match", "x-mr-case=<missing>"], label: "the trail shows the router passed over with the header missing" },
      { type: "cleanup" },
    ]),

  scenario("cel-params-request-type", "Conditional router: query parameters and the request type",
    "A condition can read query parameters and the request type. A streamed chat request carries request_type chat_completion_stream, so a condition on chat_completion does not take it.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "router", ref: "r", cel: h.and(`params["mr"] == "on"`, `request_type == "chat_completion"`), priority: 10, targets: [h.target("b", h.m("ok", "b"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), query: [{ key: "mr", value: "on" }], expect: { provider: "b" }, label: "the parameter and the request type match" },
      { type: "send", model: h.route("a", h.m("ok", "a")), query: [{ key: "mr", value: "off" }], expect: { provider: "a" }, label: "another value of the parameter is not taken" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "a" }, label: "without the parameter the router passes" },
      { type: "trail", has: [`Model router '${h.routerName("r")}'`, "→ no match", "mr=<missing>"], label: "the trail shows the router passed over with the parameter missing" },
      { type: "send", model: h.route("a", h.m("ok", "a")), query: [{ key: "mr", value: "on" }], stream: true, expect: { provider: "a" }, label: "a streamed request is chat_completion_stream and passes" },
      { type: "cleanup" },
    ]),

  scenario("cel-model-provider", "Conditional router: the requested model and provider",
    "A condition on the requested model and provider takes only that pair: another model on the same provider, or the same model on another provider, is not taken.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "provider", ref: "c" },
      { type: "router", ref: "r", cel: h.and(`model == "${h.m("ok", "x")}"`, `provider == "${h.p("a")}"`), priority: 10, targets: [h.target("c", h.m("ok", "c"))] },
      { type: "send", model: h.route("a", h.m("ok", "x")), expect: { provider: "c", model: h.m("ok", "c") }, label: "the model on the named provider is taken" },
      { type: "send", model: h.route("a", h.m("ok", "y")), expect: { provider: "a", model: h.m("ok", "y") }, label: "another model on that provider is not" },
      { type: "send", model: h.route("b", h.m("ok", "x")), expect: { provider: "b", model: h.m("ok", "x") }, label: "the model on another provider is not" },
      { type: "cleanup" },
    ]),

  scenario("cel-virtual-key", "Conditional router: the caller's virtual key",
    "A condition can name the caller's virtual key: a request made with it is taken, the same request without it is not.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "vk", ref: "vk", providers: [{ ref: "a" }, { ref: "b" }] },
      { type: "router", ref: "r", cel: h.and(`virtual_key_name == "${h.p("vk")}"`), priority: 10, targets: [h.target("b", h.m("ok", "b"))] },
      { type: "send", vkRef: "vk", model: h.route("a", h.m("ok", "a")), expect: { provider: "b" }, label: "with the virtual key the router takes it" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "a" }, label: "without it the router passes" },
      { type: "cleanup" },
    ]),

  // ----- Scope and priority ------------------------------------------------- //
  scenario("scope-ladder", "Router scopes: virtual key, then team, then customer, then global",
    "A virtual key that belongs to a team of a customer is routed by its own router first, then its team's, its customer's and the global one. Deleting each in turn hands the request down the ladder, and with none left the requested model serves.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "pvk" },
      { type: "provider", ref: "pteam" },
      { type: "provider", ref: "pcust" },
      { type: "provider", ref: "pglob" },
      { type: "customer", ref: "cust" },
      { type: "team", ref: "team", customerRef: "cust" },
      { type: "vk", ref: "vk", teamRef: "team", providers: ["a", "pvk", "pteam", "pcust", "pglob"].map((ref) => ({ ref })) },
      { type: "router", ref: "rglob", cel: h.gate(), priority: 10, targets: [h.target("pglob", h.m("ok", "g"))] },
      { type: "router", ref: "rcust", scope: "customer", scopeRef: "cust", cel: h.gate(), priority: 10, targets: [h.target("pcust", h.m("ok", "c"))] },
      { type: "router", ref: "rteam", scope: "team", scopeRef: "team", cel: h.gate(), priority: 10, targets: [h.target("pteam", h.m("ok", "t"))] },
      { type: "router", ref: "rvk", scope: "virtual_key", scopeRef: "vk", cel: h.gate(), priority: 10, targets: [h.target("pvk", h.m("ok", "v"))] },
      { type: "send", vkRef: "vk", model: h.route("a", h.m("ok", "a")), expect: { provider: "pvk" }, label: "the virtual key's router wins" },
      { type: "deleteRouter", ref: "rvk" },
      { type: "send", vkRef: "vk", model: h.route("a", h.m("ok", "a")), expect: { provider: "pteam" }, label: "then the team's" },
      { type: "deleteRouter", ref: "rteam" },
      { type: "send", vkRef: "vk", model: h.route("a", h.m("ok", "a")), expect: { provider: "pcust" }, label: "then the customer's" },
      { type: "deleteRouter", ref: "rcust" },
      { type: "send", vkRef: "vk", model: h.route("a", h.m("ok", "a")), expect: { provider: "pglob" }, label: "then the global one" },
      { type: "log", expect: { router: "rglob" }, label: "the row names the global router" },
      { type: "deleteRouter", ref: "rglob" },
      { type: "send", vkRef: "vk", model: h.route("a", h.m("ok", "a")), expect: { provider: "a" }, label: "with none left the requested model serves" },
      { type: "cleanup" },
    ]),

  scenario("priority", "Router priority: the lower number is tried first, and a scope holds a priority once",
    "Two routers take the same request: the one with the lower priority routes it. Moving it after the other hands the request over. A scope holds each priority once: creating a router on a taken priority, or moving one onto it, is a 409.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "provider", ref: "c" },
      { type: "router", ref: "first", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("ok", "b"))] },
      { type: "router", ref: "second", cel: h.gate(), priority: 20, targets: [h.target("c", h.m("ok", "c"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "b" }, label: "priority 10 routes it" },
      { type: "routing", ref: "first", set: { priority: 30 }, label: "move the first router after the second" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "c" }, label: "now priority 20 routes it" },
      { type: "router", ref: "dup", cel: h.gate(), priority: 20, targets: [h.target("b", h.m("ok", "b"))], expectStatus: 409, expectSubstr: "priority", label: "a router on a taken priority is a 409" },
      { type: "routing", ref: "first", set: { priority: 20 }, expectStatus: 409, expectSubstr: "priority", label: "moving a router onto a taken priority is a 409" },
      { type: "vk", ref: "vk", providers: [{ ref: "a" }, { ref: "b" }] },
      { type: "router", ref: "vkfirst", scope: "virtual_key", scopeRef: "vk", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("ok", "b"))] },
      { type: "router", ref: "vkdup", scope: "virtual_key", scopeRef: "vk", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("ok", "b"))], expectStatus: 409, expectSubstr: "scope ID '{{scopeid_priority_vk}}'", label: "a taken priority under a virtual key is a 409 naming the virtual key" },
      { type: "cleanup" },
    ]),

  scenario("list-order", "The routers list: lowest priority first, the newer first when two scopes share a priority",
    "The routers list follows the priorities, as the routing rules list did. The routers are created in an order that neither their priorities nor their ids give, and a virtual key router shares priority 10 with a global router made before it. A page of the list, read with a search only this scenario's routers match, gives them lowest priority first with the newer of the two on 10 first; a later page holds the routers at its place in that order; the full list keeps this scenario's routers in the same order.",
    (h) => {
      const ids = (refs) => `[${refs.map((ref) => jsName("list-order", ref)).join(", ")}]`;
      const assertIds = (want, filtered) => [
        `var prefix = '${PREFIX}list-order-';`,
        "var got = ((pm.response.json() || {}).routers || []).map(function (r) { return r.id; })" + (filtered ? ".filter(function (id) { return id.indexOf(prefix) === 0; })" : "") + ";",
        `var want = ${ids(want)};`,
        "if (JSON.stringify(got) !== JSON.stringify(want)) { throw new Error('routers listed ' + JSON.stringify(got) + ', want ' + JSON.stringify(want)); }",
      ];
      const search = { key: "search", value: `${PREFIX}list-order-` };
      const list = ["api", "routing", "model-routers"];
      const order = ["scoped", "early", "mid", "late"];
      return [
        { type: "provider", ref: "a" },
        { type: "vk", ref: "vk", providers: [{ ref: "a" }] },
        { type: "router", ref: "early", cel: h.gate(), priority: 10, targets: [h.target("a", h.m("ok", "a"))] },
        { type: "router", ref: "late", cel: h.gate(), priority: 30, targets: [h.target("a", h.m("ok", "a"))] },
        { type: "router", ref: "mid", cel: h.gate(), priority: 20, targets: [h.target("a", h.m("ok", "a"))] },
        { type: "router", ref: "scoped", scope: "virtual_key", scopeRef: "vk", cel: h.gate(), priority: 10, targets: [h.target("a", h.m("ok", "a"))] },
        { type: "api", method: "GET", path: list, query: [search, { key: "limit", value: "10" }], expectStatus: 200, check: assertIds(order, false), label: "a page lists the routers lowest priority first, the newer first on a shared priority" },
        { type: "api", method: "GET", path: list, query: [search, { key: "limit", value: "2" }, { key: "offset", value: "1" }], expectStatus: 200, check: assertIds(order.slice(1, 3), false), label: "a later page holds the routers at its place in that order" },
        { type: "api", method: "GET", path: list, expectStatus: 200, check: assertIds(order, true), label: "the full list keeps the routers in that order" },
        { type: "cleanup" },
      ];
    }),

  // ----- Lifecycle ---------------------------------------------------------- //
  scenario("enabled-default", "A router whose routing leaves enabled out: a conditional router is on, a classifier router is off",
    "A conditional router created without enabled takes requests, as a routing rule that did not say otherwise did, and one that says enabled false does not. A classifier router created without it stays off until turned on, since with no targets yet it would take every request in its scope.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "provider", ref: "c" },
      { type: "provider", ref: "cx" },
      { type: "provider", ref: "cls" },
      { type: "router", ref: "on", cel: h.gate(), priority: 30, enabled: null, targets: [h.target("b", h.m("ok", "b"))], label: "create a conditional router without enabled" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "b" }, label: "it routes: a conditional router is on unless told otherwise" },
      { type: "router", ref: "off", cel: h.gate(), priority: 20, enabled: false, targets: [h.target("c", h.m("ok", "c"))], label: "create a conditional router that says enabled false, tried first" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "b" }, label: "it is off: the router after it still serves" },
      { type: "router", ref: "tiered", cel: h.gate(), priority: 10, enabled: null, classifier: { type: "decision" }, targets: [h.tierTarget("COMPLEX", "cx", h.m("ok", "cx"))], label: "create a classifier router without enabled, tried first" },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX@0.9", expect: { provider: "b" }, label: "it is off: a COMPLEX request still goes to the conditional router's target" },
      { type: "routing", ref: "tiered", set: { enabled: true }, label: "turn the classifier router on" },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX@0.9", expect: { provider: "cx" }, label: "on, it routes the COMPLEX request to its tier's target" },
      { type: "cleanup" },
    ]),

  scenario("lifecycle", "Router lifecycle: every change applies to the next request",
    "A router routes from the request after it is created. Turning it off, back on, changing its targets, changing its condition and deleting it each apply to the next request. A condition that does not compile is refused on create and on update.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "provider", ref: "c" },
      { type: "catalog" },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("ok", "b"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "b" }, label: "created: it routes" },
      { type: "routing", ref: "r", set: { enabled: false }, label: "turn it off" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "a" }, label: "off: the requested model serves" },
      { type: "routing", ref: "r", set: { enabled: true }, label: "turn it on" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "b" }, label: "on: it routes again" },
      { type: "targets", ref: "r", targets: [h.target("c", h.m("ok", "c"))], label: "point it at c" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "c", model: h.m("ok", "c") }, label: "its new target serves" },
      { type: "routing", ref: "r", set: { cel_expression: h.and(`model == "never"`) }, label: "change its condition so it takes nothing" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "a" }, label: "the new condition applies" },
      { type: "routing", ref: "r", set: { cel_expression: "model ==" }, expectStatus: 400, expectSubstr: "invalid CEL expression", label: "a condition that does not compile is refused on update" },
      { type: "routing", ref: "r", set: { cel_expression: h.gate() }, label: "restore the condition" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "c" }, label: "it routes once more" },
      { type: "deleteRouter", ref: "r" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "a" }, label: "deleted: the requested model serves" },
      { type: "router", ref: "bad", cel: "model ==", priority: 10, targets: [h.target("b", h.m("ok", "b"))], expectStatus: 400, expectSubstr: "invalid CEL expression", label: "a condition that does not compile is refused on create" },
      { type: "cleanup" },
    ]),

  // ----- Targets ------------------------------------------------------------ //
  scenario("target-shapes", "Conditional router targets: provider and model, either alone, or neither",
    "A target with a provider and a model replaces both. A target with only a provider keeps the requested model on that provider; one with only a model keeps the requested provider; one with neither keeps the request as it is, and the router's fallbacks still apply to it.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("ok", "b"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "b", model: h.m("ok", "b") }, label: "provider and model: both replaced" },
      { type: "targets", ref: "r", targets: [{ providerRef: "b", weight: 1 }], label: "a provider-only target" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "b", model: h.m("ok", "a") }, label: "provider only: the requested model on b" },
      { type: "targets", ref: "r", targets: [{ model: h.m("ok", "z"), weight: 1 }], label: "a model-only target" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "a", model: h.m("ok", "z") }, label: "model only: the requested provider with the target's model" },
      { type: "targets", ref: "r", targets: [{ weight: 1 }], label: "a target that names neither" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "a", model: h.m("ok", "a") }, label: "neither: the request is kept as it is" },
      { type: "log", expect: { router: "r" }, label: "and the router is still recorded as the one that took it" },
      { type: "targets", ref: "r", targets: [{ weight: 1 }], fallbacks: [`b/${h.m("ok", "b")}`], label: "a target that names neither, with a router fallback" },
      { type: "send", model: h.route("a", h.m("503", "a")), expect: { provider: "b", fallback: true, primaryProvider: "a" }, label: "the request's own route fails and the router's fallback serves" },
      { type: "trail", has: [`Model router '${h.routerName("r")}'`, `provider=${h.p("a")}, model=${h.m("503", "a")}`], label: "the trail shows the router kept the request's provider and model" },
      { type: "cleanup" },
    ]),

  scenario("weights", "Conditional router weights: a split serves from every target, and weights are validated",
    "Two weighted targets both serve over repeated requests, and nothing else does. A zero weight and weights that do not sum to 1 are refused.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "provider", ref: "c" },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("ok", "b"), { weight: 0.7 }), h.target("c", h.m("ok", "c"), { weight: 0.3 })] },
      { type: "distribution", n: 2000, model: h.route("a", h.m("ok", "a")), expectAll: ["b", "c"], share: { b: [0.65, 0.75] }, label: "2000 requests: b and c both serve, nothing else, with b's share near 70%" },
      { type: "targets", ref: "r", targets: [h.target("b", h.m("ok", "b"), { weight: 0 }), h.target("c", h.m("ok", "c"))], expectStatus: 400, expectSubstr: "weight", label: "a zero weight is refused" },
      { type: "targets", ref: "r", targets: [h.target("b", h.m("ok", "b"), { weight: 0.5 }), h.target("c", h.m("ok", "c"), { weight: 0.2 })], expectStatus: 400, expectSubstr: "weight", label: "weights that do not sum to 1 are refused" },
      { type: "cleanup" },
    ]),

  scenario("target-key-pin", "Conditional router key pins: a target's key wins over the caller's",
    "A target that pins a key is served by that key, even when the caller pins another key of the same provider.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b", keys: ["k1", "k2"] },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("ok", "b"), { keyRef: "b-k2" })] },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "b", keyRef: "b-k2" }, label: "the pinned key serves" },
      { type: "send", model: h.route("a", h.m("ok", "a")), pinKeyRef: "b-k1", expect: { provider: "b", keyRef: "b-k2" }, label: "the target's pin wins over the caller's" },
      { type: "cleanup" },
    ]),

  // ----- Fallbacks ---------------------------------------------------------- //
  scenario("fallbacks-replace-callers", "Router fallbacks replace the caller's, and none keeps the caller's",
    "When a router's target fails, the router's fallbacks are tried and the caller's are not. A router with no fallbacks leaves the caller's fallbacks in place.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "provider", ref: "c" },
      { type: "provider", ref: "d" },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("503", "b"))], fallbacks: [`c/${h.m("ok", "c")}`] },
      { type: "send", model: h.route("a", h.m("ok", "a")), fallbacks: [`d/${h.m("ok", "d")}`], expect: { provider: "c", fallback: true, primaryProvider: "b" }, label: "the router's fallback serves, not the caller's" },
      { type: "trail", has: [`Model router '${h.routerName("r")}'`], label: "the trail names the router" },
      { type: "targets", ref: "r", targets: [h.target("b", h.m("503", "b"))], fallbacks: [`c/${h.m("503", "c")}`], label: "the router's fallback fails too" },
      { type: "send", model: h.route("a", h.m("ok", "a")), fallbacks: [`d/${h.m("ok", "d")}`], expect: { status: 503, errorSubstr: "service unavailable", errorProvider: "b", fallbackAttempts: [{ provider: "c", status: 503 }] }, label: "the primary's error comes back: the caller's fallback was replaced, not tried after the router's" },
      { type: "targets", ref: "r", targets: [h.target("b", h.m("503", "b"))], fallbacks: [], label: "clear the router's fallbacks" },
      { type: "send", model: h.route("a", h.m("ok", "a")), fallbacks: [`d/${h.m("ok", "d")}`], expect: { provider: "d", fallback: true }, label: "now the caller's fallback serves" },
      { type: "cleanup" },
    ]),

  scenario("fallback-forms", "Router fallbacks: the string form, a provider-only fallback and a key-pinned fallback",
    "A fallback names a provider and model as a string, a provider alone (which keeps the requested model), or an object that pins one of the provider's keys.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b", keys: ["k1", "k2"] },
      { type: "provider", ref: "c", keys: ["k1", "k2"] },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("503", "b"))], fallbacks: [`c/${h.m("ok", "c")}`] },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "c", model: h.m("ok", "c"), fallback: true }, label: "a provider/model fallback serves" },
      { type: "targets", ref: "r", targets: [h.target("b", h.m("503", "b"))], fallbacks: ["c"], label: "a provider-only fallback" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "c", model: h.m("ok", "a"), fallback: true }, label: "it serves the requested model" },
      { type: "targets", ref: "r", targets: [h.target("b", h.m("503", "b"), { keyRef: "b-k2" })], fallbacks: [{ providerRef: "c", model: h.m("ok", "c"), keyRef: "c-k2" }], label: "a target pinned to b's key k2 that fails, and a fallback pinned to c's key k2" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "c", keyRef: "c-k2", fallback: true, primaryProvider: "b" }, label: "the fallback serves on its pinned key" },
      { type: "send", model: h.route("a", h.m("ok", "a")), stream: true, expect: { provider: "c", keyRef: "c-k2" }, label: "streamed: the fallback serves on its pinned key" },
      { type: "cleanup" },
    ]),

  scenario("fallback-skips", "Router fallbacks: one pinned to a missing key or naming a deleted provider is skipped",
    "A fallback pinned to a key the provider does not have is tried on that key and fails, and the trail shows the next fallback tried. One whose provider was deleted is skipped with a trail warning. Each time the next fallback serves.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "provider", ref: "c" },
      { type: "provider", ref: "d" },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("503", "b"))],
        fallbacks: [{ providerRef: "c", model: h.m("ok", "c"), keyRef: "unknown" }, `d/${h.m("ok", "d")}`] },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "d", fallback: true }, label: "the fallback pinned to a missing key is skipped" },
      // The fallback lines are written as the fallbacks run, so they are on the row of the attempt that served.
      { type: "fallbackLog", expect: { provider: "d" }, label: "the fallback that served has its own row" },
      { type: "trail", ofFallback: true, has: ["Fallback 1/2 pinned to provider key ", "-unknown-key-", `Trying fallback 2/2: ${h.p("d")}/${h.m("ok", "d")}`], label: "the trail shows the first fallback pinned to the missing key, then the next tried" },
      { type: "targets", ref: "r", targets: [h.target("b", h.m("503", "b"))], fallbacks: [`c/${h.m("ok", "c")}`, `d/${h.m("ok", "d")}`], label: "fallbacks c, then d" },
      { type: "deleteProvider", ref: "c" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "d", fallback: true }, label: "the deleted provider's fallback is skipped" },
      { type: "trail", has: [`fallback "${h.p("c")}/${h.m("ok", "c")}" skipped: it does not name a known provider`], label: "the trail says the deleted provider's fallback was skipped" },
      { type: "cleanup" },
    ]),

  scenario("fallback-round-trip", "Router fallbacks round-trip on each target, are replaced with the targets, and are validated",
    "A router's fallbacks are kept on each of its targets and read back there, in order. Setting the targets sets their fallbacks with them, so targets sent without any have none. A list on the router itself is refused, and so is a fallback without a provider.",
    (h) => {
      // The router's targets, by model, each with the fallbacks it must carry.
      const targetFallbacks = (models, want) => [
        `const want = JSON.stringify(${want});`,
        `const models = ${jsLiteral(models)};`,
        "if (router.fallbacks !== undefined) { throw new Error('the router itself carries fallbacks: ' + JSON.stringify(router.fallbacks)); }",
        "const targets = router.targets || [];",
        "if (JSON.stringify(targets.map(function (t) { return t.model; }).sort()) !== JSON.stringify(models.slice().sort())) { throw new Error('targets ' + JSON.stringify(targets) + ', want models ' + JSON.stringify(models)); }",
        "for (const target of targets) { if (JSON.stringify(target.fallbacks || []) !== want) { throw new Error('target fallbacks ' + JSON.stringify(target.fallbacks) + ', want ' + want); } }",
      ];
      const written = `[${resolved(`${h.p("b")}/${h.m("ok", "b")}`)}, "openai/gpt-4o-mini"]`;
      return [
        { type: "provider", ref: "a" },
        { type: "provider", ref: "b" },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("a", h.m("ok", "a"), { weight: 0.5 }), h.target("a", h.m("503", "a"), { weight: 0.5 })], fallbacks: [`b/${h.m("ok", "b")}`, { raw: "openai/gpt-4o-mini" }] },
        { type: "getRouter", ref: "r", check: targetFallbacks([h.m("ok", "a"), h.m("503", "a")], written), label: "a custom and a standard provider's fallback read back in order on every target" },
        { type: "targets", ref: "r", targets: [h.target("a", h.m("ok", "a"))], label: "set targets without fallbacks" },
        { type: "getRouter", ref: "r", check: targetFallbacks([h.m("ok", "a")], "[]"), label: "the targets were set without fallbacks, so they have none" },
        { type: "api", method: "PUT", path: ["api", "routing", "model-routers", h.p("r"), "targets"], body: { targets: [{ provider: h.p("a"), model: h.m("ok", "a"), weight: 1 }], fallbacks: [`${h.p("b")}/${h.m("ok", "b")}`] }, expectStatus: 400, expectSubstr: "unknown field", label: "a list of fallbacks on the router itself is refused" },
        { type: "targets", ref: "r", targets: [h.target("a", h.m("ok", "a"))], fallbacks: [{ raw: { model: h.m("ok", "b") } }], expectStatus: 400, label: "a fallback without a provider is refused" },
        { type: "targets", ref: "r", targets: [h.target("a", h.m("ok", "a"))], fallbacks: [{ raw: h.p("b") }], expectStatus: 400, expectSubstr: "known provider prefix", label: "a provider name without a slash is refused" },
        { type: "cleanup" },
      ];
    }),

  scenario("fallback-virtual-key", "Router targets and fallbacks are still bound by the caller's virtual key",
    "A target the virtual key does not allow is refused as provider_blocked. A primary the key blocks is refused, its fallback is tried, and one the key allows serves with the primary model reported.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "provider", ref: "c" },
      { type: "vk", ref: "vk", providers: [{ ref: "a", allowedModels: [h.m("ok", "a")] }, { ref: "c" }] },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("ok", "b"))] },
      { type: "send", vkRef: "vk", model: h.route("a", h.m("ok", "a")), expect: { status: 403, errorType: "provider_blocked", errorSubstr: "is not allowed for virtual key" }, label: "a target outside the virtual key is refused" },
      { type: "targets", ref: "r", targets: [h.target("a", h.m("ok", "blocked"))], fallbacks: [`c/${h.m("ok", "c")}`], label: "a blocked model with a fallback the key allows" },
      { type: "send", vkRef: "vk", model: h.route("a", h.m("ok", "a")), expect: { provider: "c", fallback: true, primaryModel: h.m("ok", "blocked") }, label: "the allowed fallback serves" },
      { type: "cleanup" },
    ]),

  // ----- Chains ------------------------------------------------------------- //
  scenario("chain", "Chained routers: the next router sees the chosen model, and chain off stops there",
    "A chained router's choice is walked again: a router that matches the chosen model routes it on, and the trail marks the chain. With the chain off the first choice stands.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "provider", ref: "c" },
      { type: "router", ref: "next", cel: h.and(`model == "${h.m("ok", "mid")}"`), priority: 10, targets: [h.target("c", h.m("ok", "c"))] },
      { type: "router", ref: "first", cel: h.and(`model == "${h.m("ok", "a")}"`), priority: 20, chain: true, targets: [h.target("b", h.m("ok", "mid"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "c", model: h.m("ok", "c") }, label: "the chained choice is routed on" },
      { type: "trail", has: ["[chain, continuing]", "Chain step 1"], label: "the trail marks the chain" },
      { type: "log", expect: { router: "next" }, label: "the last router to choose is recorded" },
      { type: "routing", ref: "first", set: { chain: false }, label: "turn the chain off" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "b", model: h.m("ok", "mid") }, label: "the first choice stands" },
      { type: "cleanup" },
    ]),

  scenario("chain-fires-once", "Chained routers fire once per request",
    "A chained router that matches its own choice is skipped on the next pass, so the walk moves on to the router after it rather than looping.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "c" },
      { type: "router", ref: "loop", cel: h.gate(), priority: 10, chain: true, targets: [h.target("a", h.m("ok", "a"))] },
      { type: "router", ref: "after", cel: h.gate(), priority: 20, targets: [h.target("c", h.m("ok", "c"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "c" }, label: "the walk moves past the router that fired" },
      { type: "trail", has: ["Chain step 1"], counts: [{ substring: `selected target (weight=1.00): provider=${h.p("a")}, model=${h.m("ok", "a")}`, count: 1 }], label: "the chained router selected its target once, and the next pass moved past it" },
      { type: "cleanup" },
    ]),

  scenario("chain-settings", "Chained routers: only the last router that chose a target sets the key and fallbacks",
    "After a chained router, a router that chooses a target applies its own key and fallbacks, not the chained router's. A router that keeps the request instead leaves the chained router's choice, key and record in place.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b", keys: ["k1", "k2"] },
      { type: "provider", ref: "c" },
      { type: "provider", ref: "d" },
      { type: "provider", ref: "cls" },
      { type: "router", ref: "first", cel: h.and(`model == "${h.m("ok", "a")}"`), priority: 10, chain: true,
        targets: [h.target("b", h.m("ok", "mid"), { keyRef: "b-k2" })], fallbacks: [`c/${h.m("ok", "c")}`] },
      { type: "router", ref: "next", cel: h.and(`model == "${h.m("ok", "mid")}"`), priority: 20, targets: [h.target("c", h.m("ok", "c"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "c", model: h.m("ok", "c") }, label: "the next router's own target serves, with no key pin from the first" },
      { type: "log", expect: { router: "next" }, label: "the next router is recorded" },
      { type: "targets", ref: "next", targets: [h.target("c", h.m("503", "c"))], fallbacks: [`d/${h.m("ok", "d")}`], label: "the next router's target fails, and it has a fallback of its own" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "d", fallback: true }, label: "the next router's fallback serves, not the first router's" },
      { type: "targets", ref: "next", targets: [h.target("c", h.m("503", "c"))], fallbacks: [`d/${h.m("503", "d")}`], label: "the next router's fallback fails too" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { status: 503, errorSubstr: "service unavailable", errorProvider: "c", fallbackAttempts: [{ provider: "d", model: h.m("503", "d"), status: 503 }] }, label: "the primary's error comes back with only the next router's fallback tried: the first router's fallback, which would serve, is not in the chain" },
      { type: "deleteRouter", ref: "next" },
      { type: "router", ref: "keeper", cel: h.and(`model == "${h.m("ok", "mid")}"`), priority: 20, classifier: { type: "llm" }, targets: [] },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX", expect: { provider: "b", model: h.m("ok", "mid"), keyRef: "b-k2" }, label: "a router that keeps it leaves the first router's choice and key" },
      { type: "log", expect: { router: "first" }, label: "and the first router is recorded" },
      { type: "trail", has: [`Chain step 1: re-evaluating with provider=${h.p("b")}, model=${h.m("ok", "mid")}`, `Model router '${h.routerName("keeper")}' has no model for tier=COMPLEX; keeping provider=${h.p("b")}, model=${h.m("ok", "mid")}`], label: "the keeper classified the request the first router rewrote, and kept it" },
      { type: "targets", ref: "first", targets: [h.target("b", h.m("503", "mid"), { keyRef: "b-k2" })], fallbacks: [`c/${h.m("ok", "c")}`], label: "the first router's target fails" },
      { type: "routing", ref: "keeper", set: { cel_expression: h.and(`model == "${h.m("503", "mid")}"`) }, label: "the keeper takes what the first router now chooses" },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX", expect: { provider: "c", fallback: true }, label: "a router that keeps it leaves the first router's fallback to serve" },
      { type: "cleanup" },
    ]),

  // ----- First-token cutoff ------------------------------------------------- //
  scenario("ttft-cutoff", "Router targets' first-token cutoff",
    "A target's first-token cutoff ends a stream whose first token is late and hands it to the fallback. A request that does not stream is never cut, and neither is the last attempt of a stream.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "provider", ref: "c" },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("slow", "b"), { ttft: 500 })], fallbacks: [`c/${h.m("ok", "c")}`] },
      { type: "send", model: h.route("a", h.m("ok", "a")), stream: true, expect: {}, label: "a stream with a late first token is cut" },
      { type: "fallbackLog", expect: { provider: "c" }, label: "the fallback served it" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "b", fallback: false }, label: "a request that does not stream waits for the target" },
      { type: "targets", ref: "r", targets: [h.target("b", h.m("ok", "b"), { ttft: 500 })], fallbacks: [`c/${h.m("ok", "c")}`], label: "a fast target with the same cutoff and fallback" },
      { type: "send", model: h.route("a", h.m("ok", "a")), stream: true, expect: {}, label: "a stream whose first token is on time is not cut" },
      { type: "log", expect: { provider: "b", status: "success" }, label: "the target served it" },
      { type: "targets", ref: "r", targets: [h.target("b", h.m("slow", "b"), { ttft: 500 })], fallbacks: [], label: "no fallbacks" },
      { type: "send", model: h.route("a", h.m("ok", "a")), stream: true, expect: {}, label: "the last attempt of a stream is never cut" },
      { type: "log", expect: { provider: "b", status: "success" }, label: "the target served it" },
      { type: "targets", ref: "r", targets: [h.target("b", h.m("slow", "b"), { ttft: 500 })], fallbacks: [`c/${h.m("slow", "c")}`], label: "a slow target whose one fallback is slow too" },
      { type: "send", model: h.route("a", h.m("ok", "a")), stream: true, expect: {}, label: "the target is cut, and its slow fallback, the last attempt, is not" },
      { type: "fallbackLog", expect: { provider: "c" }, label: "the slow fallback served it" },
      { type: "cleanup" },
    ]),

  // ----- Logs and old routes ------------------------------------------------ //
  scenario("log-filters", "Router logs: the row, the router filter and an old routing rule link",
    "A routed request's row names the router and the model-router engine. The logs list filtered by the router lists it, and an old link filtering by routing_rule_ids with the router's id lists it too.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("ok", "b"))] },
      { type: "send", gate: false, model: h.route("a", h.m("ok", "a")), expect: { provider: "a" }, label: "without the header: no router takes it, so the router filter leaves it out" },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "b" }, label: "a routed request" },
      { type: "log", expect: { router: "r", engine: "model-router", status: "success" }, label: "its row names the router" },
      { type: "logFilter", routerRef: "r", label: "the router filter lists it" },
      { type: "logFilter", routerRef: "r", param: "routing_rule_ids", label: "an old routing_rule_ids link lists it too" },
      { type: "cleanup" },
    ]),

  scenario("removed-routes", "Routing rule and Complexity Router paths are not served",
    "The gateway has no route for the routing rule or Complexity Router paths: a GET answers 404 and any other method 405, as for every path it does not serve.",
    () => [
      ...[
        ["GET", ["api", "routing", "rules"]],
        ["POST", ["api", "routing", "rules"]],
        ["GET", ["api", "routing", "rules", "any"]],
        ["PUT", ["api", "routing", "rules", "any"]],
        ["DELETE", ["api", "routing", "rules", "any"]],
        ["GET", ["api", "governance", "routing-rules"]],
        ["POST", ["api", "governance", "routing-rules"]],
        ["GET", ["api", "governance", "routing-rules", "any"]],
        ["PUT", ["api", "governance", "routing-rules", "any"]],
        ["DELETE", ["api", "governance", "routing-rules", "any"]],
        ["GET", ["api", "routing", "complexity-analyzer-config"]],
        ["PUT", ["api", "routing", "complexity-analyzer-config"]],
        ["POST", ["api", "routing", "complexity-analyzer-config", "reset"]],
        ["GET", ["api", "governance", "complexity-analyzer-config"]],
        ["GET", ["api", "routing", "complexity-analyzer-status"]],
      ].map(([method, path]) => ({
        type: "api", method, path, body: method === "GET" || method === "DELETE" ? null : {},
        ...(method === "GET" ? { expectStatus: 404, expectSubstr: "Route not found" } : { expectStatus: 405 }),
        label: `${method} /${path.join("/")} is not served`,
      })),
    ]),

  // ----- Virtual keys and sessions ------------------------------------------ //
  scenario("vk-scoped-router-over-weights", "A virtual key's router routes over the key's own load balancing",
    "A virtual key balances across its providers by weight. Its router takes the request first and routes it to the router's target, which the key's weights would never pick.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "vk", ref: "vk", providers: [{ ref: "a", weight: 1 }, { ref: "b", weight: 0 }] },
      { type: "send", vkRef: "vk", model: h.m("ok", "a"), expect: { provider: "a", model: h.m("ok", "a") }, label: "before the router, the key's weights pick a" },
      { type: "router", ref: "r", scope: "virtual_key", scopeRef: "vk", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("ok", "b"))] },
      { type: "send", vkRef: "vk", model: h.m("ok", "a"), expect: { provider: "b", model: h.m("ok", "b") }, label: "the router's target serves" },
      { type: "log", expect: { router: "r" }, label: "the row names the router" },
      { type: "cleanup" },
    ]),

  scenario("repeatable", "A router routes identical requests identically",
    "The same request sent repeatedly in one session gets the same provider, key and router every time.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b", keys: ["k1", "k2"] },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", h.m("ok", "b"), { keyRef: "b-k1" })] },
      ...Array.from({ length: 5 }, (_, i) => ({ type: "send", session: "s1", model: h.route("a", h.m("ok", "a")), expect: { provider: "b", keyRef: "b-k1" }, label: `request ${i + 1}: same provider and key` })),
      { type: "log", expect: { router: "r" }, label: "the router is recorded" },
      { type: "cleanup" },
    ]),

  // ----- Key pins, sessions and virtual keys ------------------------------------ //
  scenario("caller-pin-first-attempt", "A caller's key pin is tried on the first attempt only, on the provider the request starts on",
    "The caller pins a key of the fallback provider. The router's target, where the request starts, has no such key, so that attempt fails key selection without reaching the upstream, and the fallback serves on its own weighted key rather than the pin. When the router's target is the pinned key's provider, the pin serves.",
    (h) => {
      const M = h.m("ok", "m");
      return [
        { type: "provider", ref: "head" },
        { type: "provider", ref: "owner", keys: ["k1", "pinned"], keyWeights: { pinned: 0 } },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("head", M)], fallbacks: [`owner/${M}`] },
        { type: "send", model: M, pinKeyRef: "owner-pinned", expect: { provider: "owner", fallback: true, primaryProvider: "head", keyRef: "owner-k1" }, label: "the fallback serves on its own key, not the caller's pin" },
        { type: "log", expect: { provider: "head", status: "error", errorSubstr: "no supported key found with id" }, label: "the first attempt failed key selection on the provider it started on" },
        { type: "targets", ref: "r", targets: [h.target("owner", M)], fallbacks: [], label: "start the request on the pinned key's provider" },
        { type: "send", model: M, pinKeyRef: "owner-pinned", expect: { provider: "owner", fallback: false, keyRef: "owner-pinned" }, label: "the pin serves on the provider the request starts on" },
        { type: "cleanup" },
      ];
    }),

  scenario("vk-router-over-governance", "A router's target beats the virtual key's weights and leaves governance no fallbacks to attach",
    "A virtual key balances across three providers and would attach the others as fallbacks. A router's target serves every request instead, and governance records that it skipped load balancing. When that target fails, no virtual key fallback is attached: the target's own error comes back.",
    (h) => {
      const M = h.m("ok", "m");
      const bad = h.m("503", "b");
      return [
        { type: "provider", ref: "a" },
        { type: "provider", ref: "b" },
        { type: "provider", ref: "c" },
        { type: "vk", ref: "vk", providers: [{ ref: "a" }, { ref: "b" }, { ref: "c" }] },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", M)] },
        { type: "distribution", n: 10, vkRef: "vk", model: M, expectAll: ["b"], label: "10 requests: the router's target serves every one" },
        { type: "targets", ref: "r", targets: [h.target("b", bad)], label: "point the router at a failing model" },
        { type: "send", vkRef: "vk", model: M, expect: { status: 503, errorSubstr: "service unavailable", noFallbackAttempts: true }, label: "the target's error comes back with no virtual key fallback" },
        { type: "trail", has: [`Skipping load balancing for model ${bad}: provider ${h.p("b")} already set`], label: "governance skipped load balancing for the router's choice" },
        { type: "cleanup" },
      ];
    }),

  scenario("vk-target-shapes", "Under a virtual key: a provider-only target keeps the caller's model, and a model-only target leaves the provider to the key's weights",
    "A provider-only target serves the caller's model on that provider. A model-only target names no provider, so the virtual key's weights pick one, and every provider they pick serves the target's model.",
    (h) => {
      const M = h.m("ok", "m");
      const Z = h.m("ok", "z");
      return [
        { type: "provider", ref: "b" },
        { type: "provider", ref: "c" },
        { type: "vk", ref: "vk", providers: [{ ref: "b" }, { ref: "c" }] },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [{ providerRef: "b", weight: 1 }] },
        { type: "send", vkRef: "vk", model: M, expect: { provider: "b", model: M }, label: "a provider-only target serves the caller's model on b" },
        { type: "targets", ref: "r", targets: [{ model: Z, weight: 1 }], label: "a model-only target" },
        { type: "distribution", n: 20, vkRef: "vk", model: M, expectModel: Z, expectAll: ["b", "c"], label: "20 requests: the key's weights pick b and c, each serving the target's model" },
        { type: "cleanup" },
      ];
    }),

  scenario("pin-cannot-serve", "A target pinned to a key that cannot serve the model, or that the virtual key excludes, fails key selection",
    "Without a virtual key the pinned key serves. A virtual key whose key_ids leave the pinned key out makes the target fail key selection, so the router's fallback serves and the session binds it. A pin on a key whose models leave out the request's model fails the same way. With no fallback the caller gets 400 naming the pinned key, while a caller pin inside the key_ids serves.",
    (h) => {
      const M = h.m("ok", "m");
      const other = h.m("ok", "other");
      return [
        { type: "provider", ref: "a", keys: ["k1", "k2", "k3"], keyModels: { k2: [other] } },
        { type: "provider", ref: "b" },
        { type: "vk", ref: "vk", providers: [{ ref: "a", keyRefs: ["a-k1"] }, { ref: "b" }] },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("a", M, { keyRef: "a-k3" })], fallbacks: [`b/${M}`] },
        { type: "send", model: M, expect: { provider: "a", keyRef: "a-k3", fallback: false }, label: "without the virtual key the pin on k3 serves" },
        { type: "send", vkRef: "vk", session: "s1", model: M, expect: { provider: "b", fallback: true, primaryProvider: "a", keyRef: "b-k1" }, label: "with the virtual key k3 is outside its key_ids: the router's fallback serves" },
        { type: "send", vkRef: "vk", session: "s1", model: M, expect: { provider: "b", fallback: false, keyRef: "b-k1" }, label: "the session bound b, so its next turn starts on b" },
        { type: "targets", ref: "r", targets: [h.target("a", M, { keyRef: "a-k2" })], fallbacks: [`b/${M}`], label: "pin k2, whose models leave out the request's model" },
        { type: "send", model: M, expect: { provider: "b", fallback: true, primaryProvider: "a" }, label: "a pin on a key that cannot serve the model: the fallback serves" },
        { type: "targets", ref: "r", targets: [h.target("a", M, { keyRef: "a-k3" })], fallbacks: [], label: "pin k3 with no fallbacks" },
        { type: "send", vkRef: "vk", model: M, expect: { status: 400, errorSubstr: h.p("a-k3") }, label: "with no fallback the caller gets 400 naming the pinned key" },
        { type: "send", gate: false, vkRef: "vk", model: h.route("a", M), pinKeyRef: "a-k1", expect: { provider: "a", keyRef: "a-k1" }, label: "without the header, a caller pin inside the key_ids serves on that key" },
        { type: "cleanup" },
      ];
    }),

  scenario("named-provider-key-binding", "A router rewrites a request that named its provider, which binds the session's key but not its route",
    "A request that named provider a is routed to b, and routing_info and its header report a as the requested provider. Its session keeps the key that served it across turns, but a request that named its provider writes no route binding: the session's first bare turn finds none, and its second finds the one the first bare turn wrote.",
    (h) => {
      const M = h.m("ok", "m");
      return [
        { type: "provider", ref: "a" },
        { type: "provider", ref: "b", keys: ["k1", "k2"] },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", M)] },
        { type: "send", session: "s1", saveAs: "t1", model: h.route("a", M), expect: { provider: "b", requestedProvider: "a" }, label: "a request that named a is served by b, reporting a as requested" },
        { type: "send", session: "s1", model: h.route("a", M), expect: { provider: "b", keyVar: "t1" }, label: "turn 2 keeps the key that served turn 1" },
        { type: "send", session: "s1", model: h.route("a", M), expect: { provider: "b", keyVar: "t1" }, label: "turn 3 keeps it too" },
        { type: "send", session: "s1", model: M, expect: { provider: "b" }, label: "a bare turn in the same session" },
        { type: "trail", has: [], hasNot: ["Session stays on", "which this request cannot use"], label: "the turns that named a provider wrote no route binding" },
        { type: "send", session: "s1", model: M, expect: { provider: "b" }, label: "a second bare turn" },
        { type: "trail", has: [`Session stays on ${h.p("b")}/${M} for ${M}`], label: "it follows the route the first bare turn bound" },
        { type: "cleanup" },
      ];
    }),

  scenario("pinned-target-session", "A pinned target holds its key under a session, a pin added mid-session wins, and two pinned targets split between their keys",
    "A session on a pinned target stays on the pinned key. Pinning another key mid-session serves on that key without rebinding the session, so once the pin is removed the session is back on the key it bound. Two targets on one provider pinned to different keys serve from both keys and never from the provider's third key.",
    (h) => {
      const M = h.m("ok", "m");
      return [
        { type: "provider", ref: "b", keys: ["k1", "k2", "k3"] },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", M, { keyRef: "b-k1" })] },
        { type: "send", session: "s1", model: M, expect: { provider: "b", keyRef: "b-k1" }, label: "turn 1: the pinned key serves" },
        { type: "send", session: "s1", model: M, expect: { provider: "b", keyRef: "b-k1" }, label: "turn 2: the session holds the pinned key" },
        { type: "targets", ref: "r", targets: [h.target("b", M, { keyRef: "b-k2" })], label: "pin k2 mid-session" },
        { type: "send", session: "s1", model: M, expect: { provider: "b", keyRef: "b-k2" }, label: "the new pin wins over the session's key" },
        { type: "targets", ref: "r", targets: [h.target("b", M)], label: "remove the pin" },
        { type: "send", session: "s1", model: M, expect: { provider: "b", keyRef: "b-k1" }, label: "with the pin removed the session is back on k1: the pinned turn did not rebind it" },
        { type: "trail", has: [`Session reused key ${h.p("b-k1")} for ${h.p("b")}/${M}`], label: "the trail says the session reused k1" },
        { type: "targets", ref: "r", targets: [h.target("b", M, { keyRef: "b-k1", weight: 0.5 }), h.target("b", M, { keyRef: "b-k2", weight: 0.5 })], label: "two targets on b, pinned to k1 and k2" },
        { type: "distribution", n: 400, by: "key", model: M, expectAll: ["b-k1", "b-k2"], share: { "b-k1": [0.4, 0.6] }, label: "400 requests split evenly between the two pinned keys, never reaching k3" },
        { type: "cleanup" },
      ];
    }),

  scenario("fallback-disabled-key", "A fallback pinned to a disabled key cannot serve, so the primary's error comes back",
    "The router's target fails and its only fallback is pinned to a key that is disabled. The caller gets the primary's error, with the primary's routing header, and fallback_attempts reports the fallback that could not find its key. Once the key is enabled again the fallback serves on it.",
    (h) => {
      const M = h.m("ok", "m");
      const bad = h.m("503", "a");
      return [
        { type: "provider", ref: "a" },
        { type: "provider", ref: "b", keys: ["k1", "k2"] },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("a", bad)], fallbacks: [{ providerRef: "b", model: M, keyRef: "b-k1" }] },
        { type: "updateKey", providerRef: "b", keyRef: "b-k1", body: { name: h.p("b-k1"), enabled: false }, label: "disable b's key k1" },
        { type: "send", model: M, expect: { status: 503, errorSubstr: "service unavailable", errorNot: "no supported key found", headerProvider: "a", fallbackAttempts: [{ provider: "b", messageSubstr: "no supported key found" }] }, label: "the primary's error comes back, with the fallback's failed attempt" },
        { type: "updateKey", providerRef: "b", keyRef: "b-k1", body: { name: h.p("b-k1"), enabled: true }, label: "enable it again" },
        { type: "send", model: M, expect: { provider: "b", fallback: true, primaryProvider: "a", keyRef: "b-k1" }, label: "the fallback serves on its pinned key" },
        { type: "cleanup" },
      ];
    }),

  scenario("key-ladder", "The key selector ladder on one provider: a router pin, the caller's key id, its key name, the session, then the weights",
    "A target's pin wins over the caller's key id. Without a pin, the caller's key id picks the key, and so does its key name, even a key of weight 0; the id wins over the name. A caller's key id wins over the session's key. A session keeps the key its first turn took. Without any of these the weights pick, never a key of weight 0.",
    (h) => {
      const M = h.m("ok", "m");
      return [
        { type: "provider", ref: "b", keys: ["k1", "k2", "k3"], keyWeights: { k3: 0 } },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", M, { keyRef: "b-k1" })] },
        { type: "send", model: M, pinKeyRef: "b-k2", expect: { provider: "b", keyRef: "b-k1" }, label: "the router's pin wins over the caller's key id" },
        { type: "targets", ref: "r", targets: [h.target("b", M)], label: "remove the router's pin" },
        { type: "send", model: M, pinKeyRef: "b-k2", expect: { keyRef: "b-k2" }, label: "the caller's key id picks the key" },
        { type: "send", model: M, keyNameRef: "b-k3", expect: { keyRef: "b-k3" }, label: "the caller's key name picks the key, even of weight 0" },
        { type: "send", model: M, pinKeyRef: "b-k2", keyNameRef: "b-k3", expect: { keyRef: "b-k2" }, label: "the key id wins over the key name" },
        { type: "send", session: "s1", saveAs: "t1", model: M, expect: { provider: "b" }, label: "a session's first turn" },
        { type: "send", session: "s1", model: M, expect: { keyVar: "t1" }, label: "its second turn keeps that key" },
        { type: "trail", has: [`Session reused key ${h.saved("t1", "key")} for ${h.p("b")}/${M}`], label: "the trail says the session reused it" },
        { type: "send", session: "s1", model: M, pinKeyRef: "b-k3", expect: { keyRef: "b-k3" }, label: "a caller's key id wins over the session's key" },
        { type: "distribution", n: 20, by: "key", model: M, expectAll: ["b-k1", "b-k2"], label: "without a session or a pin the weights split between k1 and k2, never k3" },
        { type: "cleanup" },
      ];
    }),

  scenario("direct-keys", "A caller's direct key replaces a router target's key pin",
    "With direct keys allowed, a direct key is the top of the key ladder: it replaces the key the router's target pins. A direct key the provider refuses fails the target, and the fallback serves on its own pinned key, which the session does not bind. A working direct key serves on the target in place of the pinned key. Once the pin is removed, that session's next turn without a direct key stays on the target and takes the key its weights pick.",
    (h) => {
      const M = h.m("ok", "m");
      const direct = (key) => ({ "x-bf-direct-key": "true", Authorization: `Bearer ${key}` });
      return [
        { type: "provider", ref: "c", keys: ["k1", "k2"], keyWeights: { k1: 0 } },
        { type: "provider", ref: "e" },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("c", M, { keyRef: "c-k1" })], fallbacks: [{ providerRef: "e", model: M, keyRef: "e-k1" }] },
        { type: "directKeys" },
        { type: "send", model: M, expect: { provider: "c", keyRef: "c-k1" }, label: "without a direct key the router's pinned key serves" },
        { type: "send", session: "refused", model: M, headers: direct("not-a-key"), expect: { provider: "e", fallback: true, primaryProvider: "c", keyRef: "e-k1" }, label: "a refused direct key replaces the pin, c fails, and the fallback serves on its own pinned key" },
        { type: "send", session: "refused", model: M, expect: { provider: "c", keyRef: "c-k1" }, label: "the session did not bind the fallback that served the refused direct key" },
        { type: "send", session: "served", model: M, headers: direct("test-key"), expect: { provider: "c", keyNotRefs: ["c-k1", "c-k2"] }, label: "a working direct key serves on c in place of the pinned key" },
        { type: "targets", ref: "r", targets: [h.target("c", M)], fallbacks: [{ providerRef: "e", model: M, keyRef: "e-k1" }], label: "remove the target's pin" },
        { type: "send", session: "served", model: M, expect: { provider: "c", keyRef: "c-k2" }, label: "the session's next turn without the direct key is served on c by k2, the key its weights pick" },
        { type: "trail", has: [`Session stays on ${h.p("c")}/${M}`], hasNot: [`The key this session last used for ${h.p("c")}`], label: "the session kept the route and had no key binding to drop" },
        { type: "cleanup" },
      ];
    }),

  scenario("reordered-fallbacks-session", "Reordered router fallbacks reach requests without a session, while a bound session keeps its fallback",
    "The router's target fails and its first fallback serves a session, which binds it. After the fallbacks are reordered, a request with no session reaches the new first fallback while the session stays on the one it bound. A router with a lower priority number then takes the request, until its priority moves past the first router's.",
    (h) => {
      const M = h.m("ok", "m");
      const bad = h.m("503", "a");
      return [
        { type: "provider", ref: "a" },
        { type: "provider", ref: "c" },
        { type: "provider", ref: "d" },
        { type: "provider", ref: "e" },
        { type: "router", ref: "r1", cel: h.gate(), priority: 10, targets: [h.target("a", bad)], fallbacks: [`c/${M}`, `d/${M}`] },
        { type: "send", session: "s1", model: M, expect: { provider: "c", fallback: true, primaryProvider: "a" }, label: "session s1: a fails and c serves, so the session binds c" },
        { type: "targets", ref: "r1", targets: [h.target("a", bad)], fallbacks: [`d/${M}`, `c/${M}`], label: "reorder the fallbacks, d first" },
        { type: "send", model: M, expect: { provider: "d", fallback: true }, label: "a request without a session reaches d" },
        { type: "send", session: "s1", model: M, expect: { provider: "c" }, label: "session s1 stays on c" },
        { type: "trail", has: [`Session stays on ${h.p("c")}/${M} for ${M}; routing proposed ${h.p("a")}/${bad}`], label: "the session moved its fallback ahead of the router's target" },
        { type: "router", ref: "r2", cel: h.gate(), priority: 5, targets: [h.target("e", M)] },
        { type: "send", model: M, expect: { provider: "e" }, label: "a router with a lower priority number takes the request" },
        { type: "routing", ref: "r2", set: { priority: 30 }, label: "move it past the first router" },
        { type: "send", model: M, expect: { provider: "d", fallback: true }, label: "the first router routes again" },
        { type: "cleanup" },
      ];
    }),

  scenario("bare-rewrite-binds-route", "A router that rewrites a bare model binds the session's route under the model the caller asked for",
    "A bare model is rewritten to another provider and model. The session's next turn follows the binding, which is filed under the model the caller asked for.",
    (h) => {
      const M = h.m("ok", "m");
      const M2 = h.m("ok", "m2");
      return [
        { type: "provider", ref: "b" },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("b", M2)] },
        { type: "send", session: "s1", model: M, expect: { provider: "b", model: M2 }, label: "turn 1: the rewrite serves" },
        { type: "send", session: "s1", model: M, expect: { provider: "b", model: M2 }, label: "turn 2: the rewrite serves again" },
        { type: "trail", has: [`Session stays on ${h.p("b")}/${M2} for ${M}, which routing also proposed`], label: "the binding is filed under the model the caller asked for" },
        { type: "cleanup" },
      ];
    }),

  scenario("weighted-session-reroll", "Weighted router targets without fallbacks re-roll on every turn of a session",
    "With no fallbacks, a turn's route holds only the target its roll picked, so a binding to the other target is dropped whenever the roll moves and kept whenever it agrees. Both targets serve within one session.",
    (h) => {
      const M = h.m("ok", "m");
      return [
        { type: "provider", ref: "a" },
        { type: "provider", ref: "b" },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("a", M, { weight: 0.5 }), h.target("b", M, { weight: 0.5 })] },
        { type: "turns", n: 20, session: "s1", model: M, providers: ["a", "b"], mode: "reroll", label: "20 turns of one session" },
        { type: "cleanup" },
      ];
    }),

  scenario("weighted-session-hold", "Weighted router targets that are also fallbacks hold a session on the provider of its first turn",
    "Each target is also a fallback, so every turn's route offers both providers, and the session moves its bound provider first whenever the roll proposes the other.",
    (h) => {
      const M = h.m("ok", "m");
      return [
        { type: "provider", ref: "a" },
        { type: "provider", ref: "b" },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("a", M, { weight: 0.5 }), h.target("b", M, { weight: 0.5 })], fallbacks: [`a/${M}`, `b/${M}`] },
        { type: "turns", n: 22, session: "s1", model: M, providers: ["a", "b"], mode: "hold", label: "22 turns of one session" },
        { type: "cleanup" },
      ];
    }),

  scenario("edited-under-session", "A router edited under a bound session",
    "The session keeps its provider and key while the edited router still offers them, even as a fallback behind a new target. When the bound key stops serving the model the session drops it and keeps the route, binding the key that replaced it. When the router no longer offers the provider at all the session drops the route and rebinds where the next turn was served.",
    (h) => {
      const M = h.m("ok", "m");
      const other = h.m("ok", "other");
      return [
        { type: "provider", ref: "a", keys: ["k1", "k2", "k3"] },
        { type: "provider", ref: "b" },
        { type: "provider", ref: "c" },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("a", M)] },
        { type: "send", session: "s1", saveAs: "t1", model: M, expect: { provider: "a" }, label: "turn 1: a serves and the session binds a and its key" },
        { type: "targets", ref: "r", targets: [h.target("b", M)], fallbacks: [`a/${M}`], label: "edit: target b, fallback a" },
        { type: "send", session: "s1", model: M, expect: { provider: "a", keyVar: "t1" }, label: "a, now only a fallback, is kept first and serves on the bound key" },
        { type: "trail", has: [`Session stays on ${h.p("a")}/${M} for ${M}; routing proposed ${h.p("b")}/${M}`, `Session reused key ${h.saved("t1", "key")} for ${h.p("a")}/${M}`], label: "the session moved a ahead of the new target and reused its key" },
        { type: "send", session: "s1", model: M, expect: { provider: "a", keyVar: "t1" }, label: "the next turn: a again, on the same key" },
        { type: "updateKey", providerRef: "a", keyVar: "t1", body: { name: h.saved("t1", "key"), models: [other] }, label: "the bound key stops serving the model" },
        { type: "send", session: "s1", saveAs: "t2", model: M, expect: { provider: "a", keyNotVar: "t1" }, label: "a still serves, on another of its keys" },
        { type: "trail", has: [`The key this session last used for ${h.p("a")}/${M} is no longer eligible`, `Session stays on ${h.p("a")}/${M}`], label: "the session dropped the key binding and kept the route" },
        { type: "send", session: "s1", model: M, expect: { provider: "a", keyVar: "t2" }, label: "the next turn stays on the key that replaced it" },
        { type: "trail", has: [`Session reused key ${h.saved("t2", "key")} for ${h.p("a")}/${M}`], label: "that key is the session's now" },
        { type: "targets", ref: "r", targets: [h.target("c", M)], fallbacks: [`b/${M}`], label: "edit: target c, fallback b" },
        { type: "send", session: "s1", model: M, expect: { provider: "c" }, label: "c serves" },
        { type: "trail", has: [`Session was last served by ${h.p("a")}/${M} for ${M}, which this request cannot use`], label: "the binding to a, which the router no longer offers, is dropped" },
        { type: "send", session: "s1", model: M, expect: { provider: "c" }, label: "c again" },
        { type: "trail", has: [`Session stays on ${h.p("c")}/${M} for ${M}, which routing also proposed`], label: "the session rebound to c" },
        { type: "cleanup" },
      ];
    }),

  scenario("provider-readded", "A provider deleted and added back under the same name",
    "A session binding no turn has refused survives the provider being deleted and added back. Once a turn could not use the provider, because it was gone, the fallback that served becomes the session's provider and stays so after the provider returns.",
    (h) => {
      const M = h.m("ok", "m");
      return [
        { type: "provider", ref: "a" },
        { type: "provider", ref: "b" },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("a", M)], fallbacks: [`b/${M}`] },
        { type: "send", session: "s1", model: M, expect: { provider: "a" }, label: "session 1, turn 1: a serves and the session binds it" },
        { type: "deleteProvider", ref: "a" },
        { type: "provider", ref: "a", readd: true },
        { type: "targets", ref: "r", targets: [h.target("b", M)], fallbacks: [`a/${M}`], label: "edit: target b, fallback a" },
        { type: "send", session: "s1", model: M, expect: { provider: "a" }, label: "session 1, turn 2: the session returns to a, added back, ahead of the new target" },
        { type: "trail", has: [`Session stays on ${h.p("a")}/${M} for ${M}; routing proposed ${h.p("b")}/${M}`], label: "the binding to a survived the delete and the re-add" },
        { type: "targets", ref: "r", targets: [h.target("a", M)], fallbacks: [`b/${M}`], label: "edit: target a, fallback b" },
        { type: "send", session: "s2", model: M, expect: { provider: "a" }, label: "session 2, turn 1: a serves and the session binds it" },
        { type: "deleteProvider", ref: "a" },
        { type: "send", session: "s2", model: M, expect: { provider: "b", fallback: true, primaryProvider: "a" }, label: "session 2, turn 2: with a gone, a fails and b serves" },
        { type: "fallbackLog", expect: { provider: "b" }, label: "b's attempt has a row of its own" },
        { type: "trail", ofFallback: true, has: [`provider=${h.p("a")}, model=${M}`, `Session stays on ${h.p("a")}/${M} for ${M}, which routing also proposed`, `Primary ${h.p("a")}/${M} failed`], label: "the router and the binding both named a, so a was tried first" },
        { type: "provider", ref: "a", readd: true },
        { type: "send", session: "s2", model: M, expect: { provider: "b" }, label: "session 2, turn 3: with a back, the session stays on b" },
        { type: "trail", has: [`Session stays on ${h.p("b")}/${M} for ${M}; routing proposed ${h.p("a")}/${M}`], label: "the turn without a bound b in its place" },
        { type: "cleanup" },
      ];
    }),

  scenario("hundred-turns", "One hundred identical turns under a router, a virtual key and a session",
    "Every turn takes the same provider and key, and from turn 2 every routing trail is the same, timestamps aside, holding the session's route and key.",
    (h) => {
      const M = h.m("ok", "m");
      return [
        { type: "provider", ref: "a", keys: ["k1", "k2"] },
        { type: "provider", ref: "b", keys: ["k1", "k2"] },
        { type: "vk", ref: "vk", providers: [{ ref: "a" }, { ref: "b" }] },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("a", M)] },
        { type: "turns", n: 100, session: "s1", vkRef: "vk", model: M, providers: ["a"], mode: "same", label: "100 turns of one session" },
        { type: "cleanup" },
      ];
    }),

  scenario("fallback-refused-by-vk-reported", "A router fallback the virtual key refuses is reported on the primary's error",
    "The virtual key blocks the router's target model and does not include the fallback's provider. The caller gets the primary's 403 model_blocked, and fallback_attempts reports the fallback as tried and refused with provider_blocked.",
    (h) => {
      const M = h.m("ok", "m");
      const blocked = h.m("ok", "blocked");
      return [
        { type: "provider", ref: "a" },
        { type: "provider", ref: "c" },
        { type: "vk", ref: "vk", providers: [{ ref: "a", allowedModels: [M] }] },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, targets: [h.target("a", blocked)], fallbacks: [`c/${M}`] },
        { type: "send", vkRef: "vk", model: M, expect: { status: 403, errorType: "model_blocked", errorProvider: "a", fallbackAttempts: [{ provider: "c", model: M, status: 403, type: "provider_blocked", messageSubstr: "not allowed" }] }, label: "the primary's 403 reports the refused fallback" },
        { type: "cleanup" },
      ];
    }),

  // ----- Classifier routers ------------------------------------------------- //
  ...["llm", "decision", "semantic"].map((type) =>
    scenario(`classifier-${type}`, `Classifier router (${type}): each tier routes to its target`,
      `A ${type} classifier router classifies each request into a tier and routes it to that tier's target. The row records the tier and the classifier, and the classifier's call is in the routing metadata. A request it cannot classify gets no tier, and the router keeps the requested model.`,
      (h) => [
        { type: "provider", ref: "a" },
        { type: "provider", ref: "s" },
        { type: "provider", ref: "md" },
        { type: "provider", ref: "cx" },
        { type: "provider", ref: "cls" },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, classifier: { type },
          targets: [h.tierTarget("SIMPLE", "s", h.m("ok", "s")), h.tierTarget("MEDIUM", "md", h.m("ok", "md")), h.tierTarget("COMPLEX", "cx", h.m("ok", "cx"))] },
        ...(type === "semantic" ? [{ type: "waitReady", ref: "r" }] : []),
        { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=SIMPLE what is two plus two", expect: { provider: "s" }, label: "SIMPLE goes to the SIMPLE target" },
        { type: "log", expect: { router: "r", tier: "SIMPLE", classifierCall: CLASSIFIER_CALL[type] }, label: "the row records the SIMPLE tier and the classifier's call" },
        { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=MEDIUM refactor this module", expect: { provider: "md" }, label: "MEDIUM goes to the MEDIUM target" },
        { type: "log", expect: { router: "r", tier: "MEDIUM", classifierCall: CLASSIFIER_CALL[type] }, label: "the row records MEDIUM and the classifier's call" },
        { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX design a consensus protocol", expect: { provider: "cx" }, label: "COMPLEX goes to the COMPLEX target" },
        { type: "log", expect: { router: "r", tier: "COMPLEX", classifierCall: CLASSIFIER_CALL[type] }, label: "the row records COMPLEX and the classifier's call" },
        { type: "trail", has: [`Model router '${h.routerName("r")}'`, "tier=COMPLEX"], label: "the trail names the router and the tier" },
        { type: "send", model: h.route("a", h.m("ok", "a")), text: "nothing to see here", expect: { provider: "a", model: h.m("ok", "a") }, label: "a request it cannot classify keeps the requested model" },
        { type: "log", expect: { router: "r", tier: null }, label: "the row names the router and no tier" },
        { type: "cleanup" },
      ])),

  scenario("classifier-decision-signals", "Classifier router (decision): tier signals and examples, drafted and accepted",
    "A decision router's tier signals and examples are part of what its decision model reads, so adding one moves the requests it describes to its tier. A router given more than 30 signals in a tier is refused. Every example of a tier reaches the decision model, up to its 60, so a request that only the 13th or the 60th example names routes to that tier; a router given more than 60 examples in a tier is refused. Saving the signal through the router update, as the dashboard does, routes the request it names to its tier at once, through chat completions and Responses alike, and removing it the same way stops that on both without a restart; accepting a signal or an example through the phrases API, the route that adds a suggestion to a router, does the same for the request it names, until it is removed. A suggestion run needs the router's suggestions embedding model to cluster with, and an impact check is for decision routers only: a semantic router's is refused. An impact check needs the suggestions embedding model too, and is refused before anything is queued without it; with it, a draft is checked before the shared vector store a check reads its window through: a draft of signals alone is refused only for a missing store, while a draft the router could not hold, or one with neither examples nor signals, is refused for itself; a check the router does not have is not found. The fixture's decision answers the tier whose criteria hold fixture-signal:<word> or fixture-example:<word> for a word in the request.",
    (h) => {
      const checkPath = ["api", "routing", "model-routers", h.p("r"), "suggestions", "impact-examples"];
      const fullSignals = Array.from({ length: 30 }, (_, i) => `a held COMPLEX signal ${i + 1}`);
      // MEDIUM examples whose last, and only it, names the numbat request.
      const examplesEndingInNumbat = (n) => [...Array.from({ length: n - 1 }, (_, i) => `a held MEDIUM example ${i + 1}`), "fixture-example:numbat"];
      const phrasesPath = ["api", "routing", "model-routers", h.p("r"), "phrases"];
      return [
        { type: "provider", ref: "a" },
        { type: "provider", ref: "md" },
        { type: "provider", ref: "cx" },
        { type: "provider", ref: "cls" },
        { type: "router", ref: "r", cel: h.gate(), priority: 10, classifier: { type: "decision" },
          targets: [h.tierTarget("MEDIUM", "md", h.m("ok", "md")), h.tierTarget("COMPLEX", "cx", h.m("ok", "cx"))] },
        { type: "send", as: "q1", model: h.route("a", h.m("ok", "a")), text: "plan the quokka migration", expect: { provider: "a", model: h.m("ok", "a") }, label: "with no signal for it, the request gets no tier and keeps the requested model" },
        { type: "log", of: "q1", expect: { router: "r", tier: null }, label: "its row names the router and no tier" },
        { type: "send", as: "q2", model: h.route("a", h.m("ok", "a")), text: "answer the wombat question", expect: { provider: "a", model: h.m("ok", "a") }, label: "a second request with no tier" },
        { type: "log", of: "q2", expect: { router: "r", tier: null }, label: "its row names no tier either" },



        { type: "updateRouter", ref: "r", classifier: { type: "decision", criteria: { COMPLEX: { signals: fullSignals } } }, label: "the COMPLEX tier is given its 30 signals" },
        { type: "updateRouter", ref: "r", classifier: { type: "decision", criteria: { COMPLEX: { signals: [...fullSignals, "one too many"] } } }, expectStatus: 400,
          expectSubstr: "decision criteria COMPLEX signals must have at most 30 items, got 31", label: "a router given 31 signals in a tier is refused" },

        { type: "updateRouter", ref: "r", classifier: { type: "decision", criteria: { MEDIUM: { examples: examplesEndingInNumbat(13) } } }, label: "the MEDIUM tier is given 13 examples, only the 13th naming the numbat request" },
        { type: "send", model: h.route("a", h.m("ok", "a")), text: "answer the numbat question", expect: { provider: "md" }, label: "the request only the 13th example names routes to the MEDIUM target: examples past the 12th reach the decision model" },
        { type: "log", expect: { router: "r", tier: "MEDIUM", classifierCall: CLASSIFIER_CALL.decision }, label: "its row records MEDIUM and the decision call" },
        { type: "updateRouter", ref: "r", classifier: { type: "decision", criteria: { MEDIUM: { examples: examplesEndingInNumbat(60) } } }, label: "the MEDIUM tier is given its 60 examples, only the 60th naming the numbat request" },
        { type: "send", model: h.route("a", h.m("ok", "a")), text: "answer the numbat question", expect: { provider: "md" }, label: "the request only the 60th example names routes to the MEDIUM target" },
        { type: "updateRouter", ref: "r", classifier: { type: "decision", criteria: { MEDIUM: { examples: examplesEndingInNumbat(61) } } }, expectStatus: 400,
          expectSubstr: "decision criteria MEDIUM examples must have at most 60 items, got 61", label: "a router given 61 examples in a tier is refused" },

        { type: "updateRouter", ref: "r", classifier: { type: "decision" }, label: "the router goes back to the default criteria" },
        { type: "send", model: h.route("a", h.m("ok", "a")), text: "answer the numbat question", expect: { provider: "a", model: h.m("ok", "a") }, label: "the numbat request gets no tier again" },

        { type: "updateRouter", ref: "r", classifier: { type: "decision", criteria: { COMPLEX: { signals: ["fixture-signal:quokka"] } } }, label: "the signal is saved into the COMPLEX tier through the router update, as the dashboard saves it" },
        { type: "send", model: h.route("a", h.m("ok", "a")), text: "plan the quokka migration", expect: { provider: "cx" }, label: "the request it names routes to the COMPLEX target at once" },
        { type: "log", expect: { router: "r", tier: "COMPLEX", classifierCall: CLASSIFIER_CALL.decision }, label: "its row records COMPLEX and the decision call" },
        { type: "send", endpoint: "responses", model: h.route("a", h.m("ok", "a")), text: "plan the quokka migration", expect: { provider: "cx" }, label: "Responses: the request it names routes to the COMPLEX target too" },
        { type: "log", expect: { router: "r", tier: "COMPLEX", classifierCall: CLASSIFIER_CALL.decision }, label: "the Responses row records COMPLEX and the decision call" },
        { type: "send", stream: true, model: h.route("a", h.m("ok", "a")), text: "plan the quokka migration", expect: { provider: "cx" }, label: "streamed chat: the request the saved signal names routes to the COMPLEX target too" },
        { type: "log", expect: { router: "r", tier: "COMPLEX", classifierCall: CLASSIFIER_CALL.decision }, label: "the streamed row records COMPLEX and the decision call" },
        { type: "updateRouter", ref: "r", classifier: { type: "decision" }, label: "the signal is removed through the router update" },
        { type: "send", model: h.route("a", h.m("ok", "a")), text: "plan the quokka migration", expect: { provider: "a", model: h.m("ok", "a") }, label: "the same request gets no tier again, without a restart" },
        { type: "log", expect: { router: "r", tier: null }, label: "its row names no tier" },
        { type: "send", endpoint: "responses", model: h.route("a", h.m("ok", "a")), text: "plan the quokka migration", expect: { provider: "a", model: h.m("ok", "a") }, label: "Responses: the same request gets no tier again either" },
        { type: "log", expect: { router: "r", tier: null }, label: "the Responses row names no tier" },
        { type: "send", stream: true, model: h.route("a", h.m("ok", "a")), text: "plan the quokka migration", expect: { provider: "a", model: h.m("ok", "a") }, label: "streamed chat: the same request gets no tier once the signal is removed, before it is accepted through the phrases API" },
        { type: "log", expect: { router: "r", tier: null }, label: "the streamed row records no tier" },

        { type: "api", method: "POST", path: phrasesPath, body: { phrases: {}, signals: { COMPLEX: ["fixture-signal:quokka"] } }, expectStatus: 200,
          check: [
            "var out = pm.response.json() || {};",
            "var added = ((out.signals || {}).added || {}).COMPLEX || [];",
            "if (added.indexOf('fixture-signal:quokka') < 0) { throw new Error('signals.added=' + pm.response.text()); }",
            "var held = ((((out.router || {}).decision || {}).criteria || {}).COMPLEX || {}).signals || [];",
            "if (held.indexOf('fixture-signal:quokka') < 0) { throw new Error('the saved router lacks the signal: ' + pm.response.text()); }",
          ],
          label: "the signal is accepted into the COMPLEX tier through the phrases API" },
        { type: "getRouter", ref: "r", check: ["var held = ((((router.decision || {}).criteria || {}).COMPLEX || {}).signals || []); if (held.indexOf('fixture-signal:quokka') < 0) { throw new Error('signals=' + JSON.stringify(held)); }"], label: "the router as stored holds it" },
        { type: "send", model: h.route("a", h.m("ok", "a")), text: "plan the quokka migration", expect: { provider: "cx" }, label: "the request it names now routes to the COMPLEX target" },
        { type: "log", expect: { router: "r", tier: "COMPLEX", classifierCall: CLASSIFIER_CALL.decision }, label: "its row records COMPLEX and the decision call" },
        { type: "send", endpoint: "responses", model: h.route("a", h.m("ok", "a")), text: "plan the quokka migration", expect: { provider: "cx" }, label: "Responses: the request the accepted signal names routes to the COMPLEX target" },
        { type: "log", expect: { router: "r", tier: "COMPLEX", classifierCall: CLASSIFIER_CALL.decision }, label: "the Responses row records COMPLEX and the decision call" },
        { type: "send", stream: true, model: h.route("a", h.m("ok", "a")), text: "plan the quokka migration", expect: { provider: "cx" }, label: "streamed chat: the request the accepted signal names routes to the COMPLEX target" },
        { type: "log", expect: { router: "r", tier: "COMPLEX", classifierCall: CLASSIFIER_CALL.decision }, label: "the streamed row records COMPLEX and the decision call" },
        { type: "send", model: h.route("a", h.m("ok", "a")), text: "answer the wombat question", expect: { provider: "a", model: h.m("ok", "a") }, label: "a request the signal does not name still gets no tier" },
        { type: "updateRouter", ref: "r", classifier: { type: "decision" }, label: "the accepted signal is removed" },
        { type: "send", model: h.route("a", h.m("ok", "a")), text: "plan the quokka migration", expect: { provider: "a", model: h.m("ok", "a") }, label: "and the request it named gets no tier again" },
        { type: "log", expect: { router: "r", tier: null }, label: "its row names no tier" },
        { type: "send", endpoint: "responses", model: h.route("a", h.m("ok", "a")), text: "plan the quokka migration", expect: { provider: "a", model: h.m("ok", "a") }, label: "Responses: the request the removed signal named gets no tier again" },
        { type: "log", expect: { router: "r", tier: null }, label: "the Responses row records no tier" },
        { type: "send", stream: true, model: h.route("a", h.m("ok", "a")), text: "plan the quokka migration", expect: { provider: "a", model: h.m("ok", "a") }, label: "streamed chat: the request the removed signal named gets no tier again" },
        { type: "log", expect: { router: "r", tier: null }, label: "the streamed row records no tier" },
        { type: "api", method: "POST", path: phrasesPath, body: { phrases: { MEDIUM: ["fixture-example:wombat"] } }, expectStatus: 200,
          check: [
            "var out = pm.response.json() || {};",
            "var added = (out.added || {}).MEDIUM || [];",
            "if (added.indexOf('fixture-example:wombat') < 0) { throw new Error('added=' + pm.response.text()); }",
            "var held = ((((out.router || {}).decision || {}).criteria || {}).MEDIUM || {}).examples || [];",
            "if (held.indexOf('fixture-example:wombat') < 0) { throw new Error('the saved router lacks the example: ' + pm.response.text()); }",
          ],
          label: "an example is accepted into the MEDIUM tier through the phrases API" },
        { type: "getRouter", ref: "r", check: ["var held = ((((router.decision || {}).criteria || {}).MEDIUM || {}).examples || []); if (held.indexOf('fixture-example:wombat') < 0) { throw new Error('examples=' + JSON.stringify(held)); }"], label: "the router as stored holds the example" },
        { type: "send", model: h.route("a", h.m("ok", "a")), text: "answer the wombat question", expect: { provider: "md" }, label: "the request the example names now routes to the MEDIUM target" },
        { type: "log", expect: { router: "r", tier: "MEDIUM", classifierCall: CLASSIFIER_CALL.decision }, label: "its row records MEDIUM and the decision call" },
        { type: "updateRouter", ref: "r", classifier: { type: "decision" }, label: "the accepted example is removed" },
        { type: "send", model: h.route("a", h.m("ok", "a")), text: "answer the wombat question", expect: { provider: "a", model: h.m("ok", "a") }, label: "and the request it named gets no tier again" },
        { type: "log", expect: { router: "r", tier: null }, label: "its row names no tier" },
        { type: "updateRouter", ref: "r", classifier: { type: "decision", suggestions: { enabled: false } }, label: "the router is given suggestion settings without an embedding model" },
        { type: "api", method: "POST", path: ["api", "routing", "model-routers", h.p("r"), "suggestions", "runs"], body: {}, expectStatus: 409,
          expectSubstr: "decision-model suggestions need an embedding model to cluster requests with", label: "a suggestion run for a decision router with no embedding model is refused" },
        { type: "api", method: "POST", path: checkPath, body: { signals: [{ tier: "COMPLEX", text: "fixture-signal:quokka" }], max_requests: 80 }, expectStatus: 409,
          expectSubstr: "decision-model suggestions need an embedding model to cluster requests with", label: "an impact check of a draft is refused the same way, before anything is queued" },
        { type: "api", method: "POST", path: checkPath, body: { examples: [], signals: [] }, expectStatus: 400,
          expectSubstr: "the draft adds no examples or signals", label: "an impact check of an empty draft is refused" },
        { type: "api", method: "GET", path: [...checkPath, "no-such-check"], expectStatus: 404,
          expectSubstr: "impact check not found", label: "reading a check the router does not have answers 404" },
        { type: "api", method: "POST", path: [...checkPath, "no-such-check", "cancel"], expectStatus: 404,
          expectSubstr: "impact check not found", label: "cancelling a check the router does not have answers 404" },
        // A started check keeps the requests it reads in a shared vector store, which this suite does not run. The draft
        // is checked before what the gateway lacks, so a draft of signals alone that the router could hold is refused
        // only for the store, and one it could not hold is refused for the draft.
        { type: "updateRouter", ref: "r", classifier: { type: "decision", suggestions: SUGGESTION_SETTINGS(h) }, label: "the router is given its suggestions embedding model" },
        { type: "api", method: "POST", path: checkPath, body: { signals: [{ tier: "COMPLEX", text: "fixture-signal:quokka" }], max_requests: 10 }, expectStatus: 503,
          expectSubstr: "phrase suggestions need a shared vector store", label: "an impact check of signals alone passes the draft checks and waits only on a shared vector store" },
        { type: "api", method: "POST", path: checkPath, body: { signals: Array.from({ length: 31 }, (_, i) => ({ tier: "COMPLEX", text: `a drafted COMPLEX signal ${i + 1}` })) }, expectStatus: 400,
          expectSubstr: "COMPLEX would hold 35 signals; the limit is 30 per tier", label: "an impact check of a draft the router could not hold is refused for the draft, on a gateway with no shared vector store" },
        { type: "updateRouter", ref: "r", classifier: { type: "semantic" }, label: "the router moves to the semantic classifier" },
        { type: "api", method: "POST", path: checkPath, body: { signals: [{ tier: "COMPLEX", text: "fixture-signal:quokka" }] }, expectStatus: 409,
          expectSubstr: "for decision-model routers", label: "an impact check on a semantic router is refused: its draft is replayed for free instead" },
        { type: "cleanup" },
      ];
    }),

  scenario("conditional-no-target", "A conditional router with no targets passes the request to the next router",
    "A conditional router whose condition takes the request but that has no targets passes it on, and the next router routes it.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "router", ref: "first", cel: h.gate(), priority: 10, targets: [] },
      { type: "router", ref: "second", cel: h.gate(), priority: 20, targets: [h.target("b", h.m("ok", "b"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), expect: { provider: "b" }, label: "the second router routes the request" },
      { type: "trail", has: [`Model router '${h.routerName("first")}' has no target; trying the next router`, `Model router '${h.routerName("second")}'`, `provider=${h.p("b")}, model=${h.m("ok", "b")}`], label: "the first router passed it on and the second chose" },
      { type: "log", expect: { router: "second" }, label: "the second router is recorded" },
      { type: "cleanup" },
    ]),

  scenario("classifier-same-settings", "Classifier routers with the same classifier settings classify a request once",
    "Two classifier routers with identical classifier settings and no targets each pass the request on, and a conditional router after them routes it. The second router reuses the first one's answer, whether it named a tier or not: the trail holds one classification and each router's own line.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "provider", ref: "cls" },
      { type: "router", ref: "r1", cel: h.gate(), priority: 10, classifier: { type: "llm" }, emptyTarget: "next_router", targets: [] },
      { type: "router", ref: "r2", cel: h.gate(), priority: 20, classifier: { type: "llm" }, emptyTarget: "next_router", targets: [] },
      { type: "router", ref: "r3", cel: h.gate(), priority: 30, targets: [h.target("b", h.m("ok", "b"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX", expect: { provider: "b" }, label: "a classified request: both classifier routers pass it on and the third routes it" },
      { type: "trail", has: [`Model router '${h.routerName("r1")}' has no model for tier=COMPLEX; trying the next router`, `Model router '${h.routerName("r2")}' has no model for tier=COMPLEX; trying the next router`, `Model router '${h.routerName("r3")}'`], counts: [{ substring: "LLM complexity", count: 1 }], label: "one classification, used by both classifier routers" },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "nothing to classify", expect: { provider: "b" }, label: "a request the classifier names no tier for" },
      { type: "trail", has: [`Model router '${h.routerName("r1")}' produced no tier; trying the next router`, `Model router '${h.routerName("r2")}' produced no tier; trying the next router`], counts: [{ substring: "LLM complexity", count: 1 }], label: "the failed classification is not repeated either" },
      { type: "cleanup" },
    ]),

  scenario("classifier-different-settings", "Classifier routers with different classifier settings each classify the request",
    "Two classifier routers whose classifiers differ (they ask different models) each classify a request that passes through both; neither reuses the other's answer.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "provider", ref: "cls" },
      { type: "provider", ref: "cls2" },
      { type: "router", ref: "r1", cel: h.gate(), priority: 10, classifier: { type: "llm" }, emptyTarget: "next_router", targets: [] },
      { type: "router", ref: "r2", cel: h.gate(), priority: 20, classifier: { type: "llm", providerRef: "cls2" }, emptyTarget: "next_router", targets: [] },
      { type: "router", ref: "r3", cel: h.gate(), priority: 30, targets: [h.target("b", h.m("ok", "b"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX", expect: { provider: "b" }, label: "both classifier routers pass the request on and the third routes it" },
      { type: "trail", has: [`Model router '${h.routerName("r1")}' has no model for tier=COMPLEX; trying the next router`, `Model router '${h.routerName("r2")}' has no model for tier=COMPLEX; trying the next router`], counts: [{ substring: "LLM complexity", count: 2 }], label: "two classifications, one for each router" },
      { type: "cleanup" },
    ]),

  scenario("classifier-shared-session-tiers", "Classifier routers that share a classification keep their own session tiers",
    "Two classifier routers have the same classifier settings, so they share one classification of a request; only the first keeps a session tier. Once a session is COMPLEX, the first router stays COMPLEX on a SIMPLE turn and passes the request on, and the second routes the turn on its own SIMPLE answer.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "s" },
      { type: "provider", ref: "cx" },
      { type: "provider", ref: "cls" },
      { type: "router", ref: "r1", cel: h.gate(), priority: 10, classifier: { type: "llm", session: true }, emptyTarget: "next_router", targets: [] },
      { type: "router", ref: "r2", cel: h.gate(), priority: 20, classifier: { type: "llm" },
        targets: [h.tierTarget("SIMPLE", "s", h.m("ok", "s")), h.tierTarget("COMPLEX", "cx", h.m("ok", "cx"))] },
      { type: "send", session: "s1", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX", expect: { provider: "cx" }, label: "turn 1 is COMPLEX: the first router passes it on and the second sends it to its COMPLEX target" },
      // The first router keeps a session tier, so its classification is logged as the session's first
      // turn; the second router reuses that answer and logs no classification of its own.
      { type: "trail", has: [`Model router '${h.routerName("r1")}' has no model for tier=COMPLEX; trying the next router`, "source=llm"], counts: [{ substring: "Session complexity initialized", count: 1 }, { substring: "LLM complexity", count: 0 }], label: "one classification, used by both routers" },
      { type: "send", session: "s1", model: h.route("a", h.m("ok", "a")), text: "TIER=SIMPLE", expect: { provider: "s" }, label: "turn 2 is SIMPLE: the second router, which keeps no session tier, sends it to its SIMPLE target" },
      { type: "trail", has: [`Model router '${h.routerName("r1")}' has no model for tier=COMPLEX; trying the next router`], counts: [{ substring: "LLM complexity", count: 1 }], label: "the first router stayed COMPLEX for the session" },
      { type: "log", expect: { router: "r2", tier: "SIMPLE" }, label: "the row names the second router with its own tier" },
      { type: "cleanup" },
    ]),

  scenario("classifier-chain-tier", "A chained classifier router's tier stays on the request",
    "A chained classifier router routes the request on its tier. A later classifier router with other settings classifies the rewritten request, gets no tier and does not take it, keeping the request or passing it on. The request goes on with the chained router's target, and its log row names that router with the tier it chose on.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "provider", ref: "cls" },
      { type: "router", ref: "first", cel: h.and(`model == "${h.m("ok", "a")}"`), priority: 10, chain: true, classifier: { type: "llm" }, targets: [h.tierTarget("COMPLEX", "b", h.m("ok", "b"))] },
      { type: "router", ref: "later", cel: h.and(`model == "${h.m("ok", "b")}"`), priority: 20, classifier: { type: "decision", minConfidence: 0.9 }, targets: [h.tierTarget("COMPLEX", "b", h.m("ok", "later"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX@0.5", expect: { provider: "b", model: h.m("ok", "b") }, label: "the chained router's COMPLEX target serves" },
      { type: "trail", has: ["[chain, continuing]", `Model router '${h.routerName("later")}' produced no tier; keeping`], label: "the later router classified the rewritten request, got no tier and kept it" },
      { type: "log", expect: { router: "first", tier: "COMPLEX", mechanism: "llm" }, label: "the row names the chained router with the tier it chose on" },
      { type: "routing", ref: "later", set: { empty_target: "next_router" }, label: "the later router passes on what it cannot place" },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX@0.5", expect: { provider: "b", model: h.m("ok", "b") }, label: "the chained router's COMPLEX target still serves" },
      { type: "trail", has: [`Model router '${h.routerName("later")}' produced no tier; trying the next router`], label: "the later router got no tier and passed the request on" },
      { type: "log", expect: { router: "first", tier: "COMPLEX", mechanism: "llm" }, label: "the row still names the chained router with the tier it chose on" },
      { type: "cleanup" },
    ]),

  scenario("classifier-empty-target", "Classifier router: a tier with no model keeps the request, or passes it on",
    "A tier the router has no model for keeps the requested model by default, and the router is recorded with the tier. With empty_target next_router the request goes on to the next router.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "s" },
      { type: "provider", ref: "next" },
      { type: "provider", ref: "cls" },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, classifier: { type: "llm" }, targets: [h.tierTarget("SIMPLE", "s", h.m("ok", "s"))] },
      { type: "router", ref: "after", cel: h.gate(), priority: 20, targets: [h.target("next", h.m("ok", "next"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=MEDIUM", expect: { provider: "a", model: h.m("ok", "a") }, label: "MEDIUM has no model: the requested model is kept" },
      { type: "log", expect: { router: "r", tier: "MEDIUM" }, label: "the router is recorded with the tier" },
      { type: "trail", has: [`Model router '${h.routerName("r")}' has no model for tier=MEDIUM; keeping provider=${h.p("a")}, model=${h.m("ok", "a")}`], hasNot: [`Model router '${h.routerName("after")}'`], label: "the trail says it kept the request, and the next router was not asked" },
      { type: "routing", ref: "r", set: { empty_target: "next_router" }, label: "pass on what it has no model for" },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=MEDIUM", expect: { provider: "next" }, label: "MEDIUM goes on to the next router" },
      { type: "log", expect: { router: "after" }, label: "the next router is recorded" },
      { type: "trail", has: [`Model router '${h.routerName("r")}' has no model for tier=MEDIUM; trying the next router`, `Model router '${h.routerName("after")}'`], label: "the trail says it passed the request on" },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "nothing", expect: { provider: "next" }, label: "a request with no tier goes on too" },
      { type: "trail", has: [`Model router '${h.routerName("r")}' produced no tier; trying the next router`], label: "the trail says it produced no tier and passed the request on" },
      { type: "cleanup" },
    ]),

  scenario("classifier-tier-fallbacks", "Classifier router: a tier's fallbacks and first-token cutoff",
    "When a tier's target fails, that target's fallbacks serve. A tier target's first-token cutoff ends a late stream and hands it to its fallback.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "cx" },
      { type: "provider", ref: "fb" },
      { type: "provider", ref: "cls" },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, classifier: { type: "llm" },
        targets: [h.tierTarget("COMPLEX", "cx", h.m("503", "cx"), { fallbacks: [`fb/${h.m("ok", "fb")}`] })] },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX", expect: { provider: "fb", fallback: true, primaryProvider: "cx" }, label: "the tier's fallback serves" },
      { type: "targets", ref: "r", targets: [h.tierTarget("COMPLEX", "cx", h.m("slow", "cx"), { ttft: 500, fallbacks: [`fb/${h.m("ok", "fb")}`] })], label: "a slow tier target with a first-token cutoff" },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX", stream: true, expect: {}, label: "a late stream is cut" },
      { type: "fallbackLog", expect: { provider: "fb" }, label: "the tier's fallback served it" },
      { type: "targets", ref: "r", targets: [h.tierTarget("COMPLEX", "cx", h.m("ok", "cx"), { ttft: 500, fallbacks: [`fb/${h.m("ok", "fb")}`] })], label: "a fast tier target with the same cutoff and fallback" },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX", stream: true, expect: {}, label: "a stream whose first token is on time is not cut" },
      { type: "log", expect: { provider: "cx", status: "success" }, label: "the tier's target served it" },
      { type: "cleanup" },
    ]),

  scenario("classifier-request-types", "Classifier router: chat and Responses classify, embeddings do not",
    "A chat request and a Responses request are classified and routed by tier. An embeddings request has nothing to classify, so the router keeps its model.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "cx" },
      { type: "provider", ref: "cls" },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, classifier: { type: "llm" }, targets: [h.tierTarget("COMPLEX", "cx", h.m("ok", "cx"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX", expect: { provider: "cx" }, label: "chat: classified and routed" },
      { type: "log", expect: { tier: "COMPLEX", classifierCall: CLASSIFIER_CALL.llm }, label: "the chat row records the tier and the classifier's call" },
      { type: "send", endpoint: "responses", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX", expect: { provider: "cx" }, label: "Responses: classified and routed" },
      { type: "send", endpoint: "embeddings", model: h.route("a", "embed"), text: "TIER=COMPLEX", expect: { provider: "a" }, label: "embeddings: not classified, the requested model serves" },
      { type: "log", expect: { tier: null, noClassifierCall: true }, label: "the embeddings row records no tier and no classifier call" },
      { type: "cleanup" },
    ]),

  scenario("classifier-session-tier", "Classifier router: a session's tier only rises",
    "With session-aware routing on, a session classified COMPLEX stays COMPLEX when a later turn is SIMPLE. Another session starts from its own tier.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "s" },
      { type: "provider", ref: "cx" },
      { type: "provider", ref: "cls" },
      { type: "router", ref: "r", cel: h.gate(), priority: 10, classifier: { type: "llm", session: true },
        targets: [h.tierTarget("SIMPLE", "s", h.m("ok", "s")), h.tierTarget("COMPLEX", "cx", h.m("ok", "cx"))] },
      { type: "send", session: "s1", model: h.route("a", h.m("ok", "a")), text: "TIER=SIMPLE", expect: { provider: "s" }, label: "session s1 starts SIMPLE" },
      { type: "send", session: "s1", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX", expect: { provider: "cx" }, label: "it rises to COMPLEX" },
      { type: "send", session: "s1", model: h.route("a", h.m("ok", "a")), text: "TIER=SIMPLE", expect: { provider: "cx" }, label: "a SIMPLE turn stays COMPLEX" },
      { type: "send", session: "s2", model: h.route("a", h.m("ok", "a")), text: "TIER=SIMPLE", expect: { provider: "s" }, label: "session s2 is SIMPLE" },
      { type: "cleanup" },
    ]),

  scenario("classifier-after-chain", "A classifier router after a chained conditional router",
    "A chained conditional router rewrites the model; a classifier router whose condition names the rewritten model classifies the request and routes it by tier. Only the first router that matches each pass is tried.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "b" },
      { type: "provider", ref: "cx" },
      { type: "provider", ref: "other" },
      { type: "provider", ref: "cls" },
      { type: "router", ref: "rewrite", cel: h.and(`model == "${h.m("ok", "a")}"`), priority: 10, chain: true, targets: [h.target("b", h.m("ok", "assistant"))] },
      { type: "router", ref: "tiers", cel: h.and(`model == "${h.m("ok", "assistant")}"`), priority: 20, classifier: { type: "llm" }, targets: [h.tierTarget("COMPLEX", "cx", h.m("ok", "cx"))] },
      { type: "router", ref: "later", cel: h.and(`model == "${h.m("ok", "assistant")}"`), priority: 30, targets: [h.target("other", h.m("ok", "other"))] },
      { type: "send", model: h.route("a", h.m("ok", "a")), text: "TIER=COMPLEX", expect: { provider: "cx" }, label: "the rewritten request is classified and routed" },
      { type: "trail", has: ["[chain, continuing]", "tier=COMPLEX"], hasNot: [`Model router '${h.routerName("later")}' [`], label: "the trail shows the chain and the tier, and the later router was never tried" },
      { type: "log", expect: { router: "tiers", tier: "COMPLEX" }, label: "the classifier router is recorded" },
      { type: "cleanup" },
    ]),

  scenario("router-validation", "Router validation: modes, tiers and phrases",
    "A classifier router needs phrases for each tier and a tier on each target; a conditional router's targets take no tier. A router's mode is classifier or conditional, a name is held once per scope, and a conditional router has no classifier to reset.",
    (h) => [
      { type: "provider", ref: "a" },
      { type: "provider", ref: "cls" },
      ...["simple", "medium", "complex"].map((tier) => ({
        type: "router", ref: `nophrases-${tier}`, cel: h.gate(), priority: 10, classifier: { type: "llm" },
        keywords: { simple_keywords: ["hello"], medium_keywords: ["summarize this"], complex_keywords: ["design a system"], [`${tier}_keywords`]: [] },
        targets: [h.tierTarget("SIMPLE", "a", h.m("ok", "a"))], expectStatus: 400, expectSubstr: `keyword lists must be non-empty: ${tier}_keywords`,
        label: `a classifier router without ${tier.toUpperCase()} phrases is refused`,
      })),
      { type: "router", ref: "notier", cel: h.gate(), priority: 10, classifier: { type: "llm" }, targets: [h.target("a", h.m("ok", "a"))], expectStatus: 400, expectSubstr: "tier", label: "a classifier target without a tier is refused" },
      { type: "router", ref: "condtier", cel: h.gate(), priority: 10, targets: [h.tierTarget("SIMPLE", "a", h.m("ok", "a"))], expectStatus: 400, expectSubstr: "tier", label: "a conditional target with a tier is refused" },
      { type: "router", ref: "badmode", mode: "weighted", cel: h.gate(), priority: 10, targets: [h.target("a", h.m("ok", "a"))], expectStatus: 400, expectSubstr: 'invalid mode "weighted": must be one of: classifier, conditional', label: "an unknown mode is refused" },
      { type: "router", ref: "named", cel: h.gate(), priority: 10, targets: [h.target("a", h.m("ok", "a"))] },
      { type: "router", ref: "dup", name: h.routerName("named"), cel: h.gate(), priority: 20, targets: [h.target("a", h.m("ok", "a"))], expectStatus: 409, expectSubstr: `a model router named "${h.routerName("named")}" already exists in this scope`, label: "a name another router in the scope has is refused" },
      { type: "api", method: "POST", path: ["api", "routing", "model-routers", h.p("named"), "reset"], expectStatus: 400, expectSubstr: "is a conditional router and has no classifier to reset", label: "a conditional router has no classifier to reset" },
      { type: "cleanup" },
    ]),
];

const collection = buildCollection({
  id: "bifrost-model-router-wiring",
  name: "Bifrost Model Router Wiring",
  description:
    "Model router wiring. Each scenario stands up run-namespaced providers backed by the provider error fixture, " +
    "routers, and where it needs them a virtual key, team and customer, then drives requests and asserts the route via " +
    "extra_fields.routing_info, the stored log row and the routing trail. Classifiers answer from the fixture, so every " +
    "case is deterministic and needs no provider credentials. Machine-generated by runners/build-model-router-wiring.mjs — do not hand-edit.",
  expandedScenarios: SCENARIOS.map(expandScenario),
  extraVariables: [{ key: "fixture_url", value: "http://127.0.0.1:8791", type: "string" }],
  setupToken: true,
});

writeCollection(resolveOutPath(DEFAULT_OUT), collection, SCENARIOS.map((s) => s.id));
