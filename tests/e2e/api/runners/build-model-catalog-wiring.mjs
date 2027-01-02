#!/usr/bin/env node
// Generate the model-catalog wiring Postman collection.
//
// Live-upstream scenarios stand up isolated, run-namespaced custom providers
// (OpenAI, Anthropic, or Gemini). The vLLM fixture needs a dedicated gateway.
// Each scenario drives provider/key mutations
// through the management API, and asserts the catalog read endpoints reflect
// each mutation. The live-model cache is populated asynchronously by the key
// hooks, so every post-mutation catalog read polls with exponential backoff; an
// inference request is sent once, after a read has seen the catalog ready. Output is
// machine-generated — edit this script and re-run it; do not hand-edit the JSON.
//
//   node build-model-catalog-wiring.mjs [--out path.json]

import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import {
  url,
  events,
  request,
  item,
  folderPrerequest,
  pollPrerequest,
  pollTest,
  singleTest,
  mutationTest,
  cleanupTest,
  buildCollection,
  writeCollection,
  resolveOutPath,
} from "./lib/collection-builder.mjs";

const HERE = dirname(fileURLToPath(import.meta.url));
const DEFAULT_OUT = join(HERE, "..", "collections", "bifrost-model-catalog-wiring.postman_collection.json");

// Each entry generates every per-provider scenario against a custom provider
// whose base_provider_type is `type`. Key values use Bifrost's `env.<NAME>`
// resolution: the credential is read from the Bifrost process env at request
// time, so the collection carries no secret and the runner injects nothing.
// base_url is omitted — the base provider type's default applies.
const PROVIDERS = [
  { type: "openai", keyEnv: "OPENAI_API_KEY", modelA: "gpt-4o", modelB: "gpt-4o-mini", inferenceModel: "gpt-4o-mini" },
  { type: "anthropic", keyEnv: "ANTHROPIC_API_KEY", modelA: "claude-sonnet-4-5", modelB: "claude-haiku-4-5", inferenceModel: "claude-haiku-4-5" },
  { type: "gemini", keyEnv: "GEMINI_API_KEY", modelA: "gemini-2.5-flash", modelB: "gemini-2.5-flash-lite", inferenceModel: "gemini-2.5-flash-lite" },
];

// --------------------------------------------------------------------------- //
// Scenario spec helpers
// --------------------------------------------------------------------------- //

// A key carried through add/update. Updates resend the full intended state
// (value, models, enabled, aliases) because a key PUT is a full-field replace
// and upstreams reject an empty credential value.
function key({ id, models = [], blacklisted = [], enabled = true, aliases = {} }) {
  return { id, models, blacklisted, enabled, aliases };
}

// Key names and ids must be unique across all providers, so namespace by
// scenario (which embeds the provider type) + key id + run id. Two same-named
// keys (e.g. an empty name) collide otherwise.
function keyBody(k, sid, name, keyEnv) {
  const out = {
    id: keyId(sid, k.id),
    name,
    value: `env.${keyEnv}`,
    models: [...k.models],
    enabled: k.enabled,
  };
  if (k.blacklisted.length) out.blacklisted_models = [...k.blacklisted];
  if (Object.keys(k.aliases).length) out.aliases = { ...k.aliases };
  return out;
}

const keyId = (sid, kid) => `${sid}-${kid}-{{run_id}}`;
// Updates resend this same name: a PUT with no name clears it to "", and empty
// names collide with each other across providers (names are globally unique).
const keyName = (sid, kid) => `catwiring-mc-${sid}-${kid}-{{run_id}}`;
const providerSeg = (sid) => `catwiring-${sid}-{{run_id}}`;
const jsProviderName = (sid) => `'catwiring-${sid}-' + pm.variables.get('run_id')`;

// --------------------------------------------------------------------------- //
// Assertion line builders
// --------------------------------------------------------------------------- //

function listModelsAssertLines(sid, { subset = [], superset = [], absent = [], absentVars = [], empty = false, nonEmpty = false }) {
  return [
    `var providerName = ${jsProviderName(sid)};`,
    `var expectSubset = ${JSON.stringify(subset)};`,
    `var expectSuperset = ${JSON.stringify(superset)};`,
    `var expectAbsent = ${JSON.stringify(absent)};`,
    `var expectAbsentVars = ${JSON.stringify(absentVars)};`,
    `var expectEmpty = ${empty ? "true" : "false"};`,
    `var expectNonEmpty = ${nonEmpty ? "true" : "false"};`,
    "if (pm.response.code !== 200) { throw new Error('list models status ' + pm.response.code + ' body ' + pm.response.text()); }",
    "var body = pm.response.json();",
    "var names = (body.models || []).filter(function (m) { return m.provider === providerName; })",
    "  .map(function (m) { return m.name; });",
    "if (expectEmpty && names.length !== 0) { throw new Error('expected no models for ' + providerName + ' but got ' + JSON.stringify(names)); }",
    "if (expectNonEmpty && names.length === 0) { throw new Error('expected a non-empty catalog for ' + providerName); }",
    "expectSubset.concat(expectSuperset).forEach(function (m) {",
    "  if (names.indexOf(m) < 0) { throw new Error('expected model ' + m + ' in ' + JSON.stringify(names)); }",
    "});",
    "expectAbsentVars.forEach(function (v) {",
    "  var captured = pm.variables.get(v);",
    "  if (!captured) { throw new Error('captured variable ' + v + ' is empty'); }",
    "  expectAbsent = expectAbsent.concat([captured]);",
    "});",
    "expectAbsent.forEach(function (m) {",
    "  if (names.indexOf(m) >= 0) { throw new Error('expected model ' + m + ' absent but found in ' + JSON.stringify(names)); }",
    "});",
  ];
}

// GET /v1/models rows for the provider: each name in `marked` carries the decisions output
// modality and each name in `unmarked` is listed without it.
function decisionModalityAssertLines(sid, { marked = [], unmarked = [] }) {
  return [
    `var providerName = ${jsProviderName(sid)};`,
    `var expectMarked = ${JSON.stringify(marked)};`,
    `var expectUnmarked = ${JSON.stringify(unmarked)};`,
    "if (pm.response.code !== 200) { throw new Error('/v1/models status ' + pm.response.code + ' body ' + pm.response.text()); }",
    "var rows = pm.response.json().data || [];",
    "function modalitiesOf(name) {",
    "  var row = rows.filter(function (m) { return m.id === providerName + '/' + name; })[0];",
    "  if (!row) { throw new Error('model ' + name + ' not listed in ' + JSON.stringify(rows.map(function (m) { return m.id; }))); }",
    "  return (row.architecture && row.architecture.output_modalities) || [];",
    "}",
    "expectMarked.forEach(function (m) {",
    "  if (modalitiesOf(m).indexOf('decisions') < 0) { throw new Error('expected ' + m + ' marked with the decisions modality'); }",
    "});",
    "expectUnmarked.forEach(function (m) {",
    "  if (modalitiesOf(m).indexOf('decisions') >= 0) { throw new Error('expected ' + m + ' without the decisions modality'); }",
    "});",
  ];
}

// Use a discovered model so the blacklist check survives upstream model retirements.
function captureModelAssertLines(sid, varName) {
  return [
    `var providerName = ${jsProviderName(sid)};`,
    "if (pm.response.code !== 200) { throw new Error('list models status ' + pm.response.code); }",
    "var body = pm.response.json();",
    "var names = (body.models || []).filter(function (m) { return m.provider === providerName; })",
    "  .map(function (m) { return m.name; });",
    "var hit = names.find(function (name) { return typeof name === 'string' && name.length > 0 && name !== '*'; });",
    "if (!hit) { throw new Error('no live model in ' + JSON.stringify(names.slice(0, 20))); }",
    `pm.collectionVariables.set(${JSON.stringify(varName)}, hit);`,
  ];
}

function providersAssertLines(sid) {
  return [
    `var providerName = ${jsProviderName(sid)};`,
    "if (pm.response.code !== 200) { throw new Error('list providers status ' + pm.response.code); }",
    "var body = pm.response.json();",
    "var names = (body.providers || []).map(function (p) { return p.name; });",
    "if (names.indexOf(providerName) < 0) { throw new Error('expected provider ' + providerName + ' in providers list'); }",
  ];
}

function baseModelsAssertLines(target) {
  return [
    `var target = ${JSON.stringify(target)};`,
    "if (pm.response.code !== 200) { throw new Error('list base models status ' + pm.response.code); }",
    "var body = pm.response.json();",
    "var names = body.models || [];",
    "if (names.indexOf(target) < 0) { throw new Error('expected base model ' + target + ' in ' + JSON.stringify(names)); }",
  ];
}

function inferenceSuccessLines() {
  return [
    "if (pm.response.code !== 200) { throw new Error('inference status ' + pm.response.code + ' body ' + pm.response.text()); }",
    "var body = pm.response.json();",
    "if (!body.choices || body.choices.length === 0) { throw new Error('inference returned no choices'); }",
  ];
}

function inferenceAssertLines(resolvedModel) {
  return [
    ...inferenceSuccessLines(),
    "var used = body.model || '';",
    `if (used.indexOf(${JSON.stringify(resolvedModel)}) < 0) { throw new Error('expected resolved model ${resolvedModel} in response.model=' + used); }`,
  ];
}

// GET /v1/models with no provider runs the aggregate listing. Rows of this
// scenario's provider are `<provider>/<model>`; `failedStatus` requires a
// list_models_failed key status carrying an error for the provider;
// `minResponseMs` requires the listing to have taken at least that long, which
// proves a poll was held until the page deadline rather than failing fast;
// `maxResponseMs` requires it to have answered before that bound, which proves
// the page deadline cut the poll off rather than the provider's own timeout. The
// aggregate also waits on every other configured provider, so that bound holds
// only on a server the runner booted clean (`clean_server` is "true", set by
// the runner's --binary mode); on an existing gateway it is skipped.
function listAllModelsAssertLines(sid, { subset = [], failedStatus = false, minResponseMs = 0, maxResponseMs = 0 }) {
  return [
    `var providerName = ${jsProviderName(sid)};`,
    `var expectSubset = ${JSON.stringify(subset)};`,
    `var expectFailedStatus = ${failedStatus ? "true" : "false"};`,
    `var minResponseMs = ${minResponseMs};`,
    `var maxResponseMs = ${maxResponseMs};`,
    "if (pm.response.code !== 200) { throw new Error('/v1/models status ' + pm.response.code + ': ' + pm.response.text()); }",
    "if (pm.response.responseTime < minResponseMs) { throw new Error('/v1/models answered in ' + pm.response.responseTime + 'ms, before the ' + minResponseMs + 'ms page deadline: the upstream failed fast instead of hanging, so the deadline path was not exercised'); }",
    "if (maxResponseMs > 0 && pm.variables.get('clean_server') === 'true' && pm.response.responseTime >= maxResponseMs) { throw new Error('/v1/models answered in ' + pm.response.responseTime + 'ms, at or after the ' + maxResponseMs + 'ms bound: the page deadline did not cut the poll off, so the listing waited on the provider timeout instead'); }",
    "var body = pm.response.json();",
    "var ids = (body.data || []).map(function (m) { return m.id; })",
    "  .filter(function (id) { return id.indexOf(providerName + '/') === 0; });",
    "expectSubset.forEach(function (m) {",
    "  if (ids.indexOf(providerName + '/' + m) < 0) { throw new Error('expected ' + providerName + '/' + m + ' in ' + JSON.stringify(ids)); }",
    "});",
    "if (expectFailedStatus) {",
    "  var failed = (body.key_statuses || []).filter(function (ks) {",
    "    return ks.provider === providerName && ks.status === 'list_models_failed' && ks.error;",
    "  });",
    "  if (failed.length === 0) { throw new Error('no list_models_failed key status with an error for ' + providerName + ': ' + JSON.stringify(body.key_statuses || [])); }",
    "}",
  ];
}

// --------------------------------------------------------------------------- //
// Step expansion
// --------------------------------------------------------------------------- //

function expandScenario(sc) {
  const sid = sc.id;
  const provider = sc.provider;
  const seg = providerSeg(sid);
  // A scenario that saves a datasheet entry deletes it in teardown first: deleting the provider
  // leaves its entries behind, and a failed check jumps straight to the first teardown item.
  const savesDatasheetEntry = sc.steps.some((step) => step.type === "saveDatasheetOverride");
  const cleanupOverrideName = `cleanup: delete datasheet override [${sid}]`;
  const cleanupProviderName = `cleanup: delete provider [${sid}]`;
  const cleanupName = savesDatasheetEntry ? cleanupOverrideName : cleanupProviderName;
  const items = [];
  let counter = 0;
  let ordinal = 0;
  const nextId = (tag) => `catwiring-${sid}-${String(++counter).padStart(2, "0")}-${tag}`;
  const uniq = (label) => `${String(++ordinal).padStart(2, "0")}. ${label} [${sid}]`;

  const addKey = (k) => {
    const name = uniq("add key " + k.id);
    return item(
      nextId("add-key"),
      name,
      request("POST", url(["api", "providers", seg, "keys"]), keyBody(k, sid, keyName(sid, k.id), provider.keyEnv)),
      events(null, mutationTest(name, [200, 201], cleanupName))
    );
  };

  for (const step of sc.steps) {
    switch (step.type) {
      case "addProvider": {
        const customProviderConfig = { base_provider_type: provider.type, is_key_less: !!step.keyless };
        if (step.allowedRequests) customProviderConfig.allowed_requests = step.allowedRequests;
        const body = { provider: seg, custom_provider_config: customProviderConfig };
        if (step.baseUrl) body.network_config = { base_url: step.baseUrl };
        if (step.requestTimeoutSeconds) body.network_config = { ...body.network_config, default_request_timeout_in_seconds: step.requestTimeoutSeconds };
        const name = uniq("add provider");
        items.push(item(nextId("add-provider"), name, request("POST", url(["api", "providers"]), body),
          events(null, mutationTest(name, [200, 201], cleanupName))));
        for (const k of step.keys || []) items.push(addKey(k));
        break;
      }
      case "addKey":
        items.push(addKey(step.key));
        break;
      case "updateKey": {
        const name = uniq("update key " + step.key.id);
        items.push(item(nextId("update-key"), name,
          request("PUT", url(["api", "providers", seg, "keys", keyId(sid, step.key.id)]), keyBody(step.key, sid, keyName(sid, step.key.id), provider.keyEnv)),
          events(null, mutationTest(name, [200], cleanupName))));
        break;
      }
      case "deleteKey": {
        const name = uniq("delete key " + step.id);
        items.push(item(nextId("delete-key"), name,
          request("DELETE", url(["api", "providers", seg, "keys", keyId(sid, step.id)]), null),
          events(null, mutationTest(name, [200, 204], cleanupName))));
        break;
      }
      case "deleteProvider": {
        const name = uniq("delete provider");
        items.push(item(nextId("delete-provider"), name,
          request("DELETE", url(["api", "providers", seg]), null),
          events(null, mutationTest(name, [200, 204], cleanupName))));
        break;
      }
      case "assertModels": {
        const name = uniq(step.label);
        // query adds list filters to the read, e.g. decisions=true.
        const query = [{ key: "provider", value: seg }, { key: "limit", value: "1000" }, ...(step.query || [])];
        items.push(item(nextId("assert-models"), name, request("GET", url(["api", "models"], query), null),
          events(pollPrerequest(step.waitSeconds), pollTest(name, listModelsAssertLines(sid, step), cleanupName))));
        break;
      }
      case "assertListAllModels": {
        const name = uniq(step.label);
        items.push(item(nextId("assert-list-all-models"), name, request("GET", url(["v1", "models"]), null),
          events(null, singleTest(name, listAllModelsAssertLines(sid, step), cleanupName))));
        break;
      }
      case "assertDecisionModalities": {
        const name = uniq(step.label);
        items.push(item(nextId("assert-decision-modalities"), name, request("GET", url(["v1", "models"], [{ key: "provider", value: seg }]), null),
          events(pollPrerequest(step.waitSeconds), pollTest(name, decisionModalityAssertLines(sid, step), cleanupName))));
        break;
      }
      case "captureModel": {
        const name = uniq(step.label);
        const query = [{ key: "provider", value: seg }, { key: "limit", value: "2000" }];
        items.push(item(nextId("capture-model"), name, request("GET", url(["api", "models"], query), null),
          events(pollPrerequest(step.waitSeconds), pollTest(name, captureModelAssertLines(sid, step.varName), cleanupName))));
        break;
      }
      case "assertModelDetails": {
        const name = uniq(step.label);
        const query = [{ key: "provider", value: seg }, { key: "limit", value: "1000" }];
        items.push(item(nextId("assert-model-details"), name, request("GET", url(["api", "models", "details"], query), null),
          events(pollPrerequest(step.waitSeconds), pollTest(name, listModelsAssertLines(sid, step), cleanupName))));
        break;
      }
      case "assertProviders": {
        const name = uniq(step.label);
        items.push(item(nextId("assert-providers"), name, request("GET", url(["api", "providers"]), null),
          events(pollPrerequest(step.waitSeconds), pollTest(name, providersAssertLines(sid), cleanupName))));
        break;
      }
      case "assertBaseModels": {
        const name = uniq(step.label);
        const query = [{ key: "query", value: step.model }, { key: "limit", value: "1000" }];
        items.push(item(nextId("assert-base-models"), name, request("GET", url(["api", "models", "base"], query), null),
          events(pollPrerequest(step.waitSeconds), pollTest(name, baseModelsAssertLines(step.model), cleanupName))));
        break;
      }
      case "assertInference": {
        const name = uniq(step.label);
        const body = {
          model: `${seg}/${step.requestModel}`,
          messages: [{ role: "user", content: "Reply with the single word: ok." }],
          max_tokens: 5,
        };
        // Sent once: the catalog read before it already waited for the alias to be listed, and a
        // poll that re-sent the request would only prove the alias resolved once in several tries.
        items.push(item(nextId("assert-inference"), name, request("POST", url(["v1", "chat", "completions"]), body),
          events(null, singleTest(name, inferenceAssertLines(step.expectResolved), cleanupName))));
        break;
      }
      case "saveDatasheetOverride": {
        // A datasheet entry for this provider's own name (is_custom: no upstream row exists for a
        // run-scoped custom provider); its id is kept so a later step can delete it.
        const name = uniq(step.label);
        const body = { provider: seg, model: step.model, mode: step.mode || "chat", is_custom: true, params_patch: step.paramsPatch };
        items.push(item(nextId("save-datasheet-override"), name,
          request("PUT", url(["api", "models", "datasheet", "overrides"]), body),
          events(null, singleTest(name, [
            "if (pm.response.code !== 200) { throw new Error('save datasheet override status ' + pm.response.code + ' body ' + pm.response.text()); }",
            "var body = pm.response.json();",
            "if (!body.override || !body.override.id) { throw new Error('no override id in ' + pm.response.text()); }",
            `pm.collectionVariables.set('dsoid_${sid}', body.override.id);`,
          ], cleanupName))));
        break;
      }
      case "cleanup":
        break; // teardown folder is always appended
      default:
        throw new Error("unknown step type: " + step.type);
    }
  }

  const cleanupItems = [];
  if (savesDatasheetEntry) {
    // 404 when the entry was never saved (the id variable is unset) or is already gone.
    cleanupItems.push(item(
      `catwiring-${sid}-cleanup-datasheet-override`,
      cleanupOverrideName,
      request("DELETE", url(["api", "models", "datasheet", "overrides", `{{dsoid_${sid}}}`]), null),
      events(null, singleTest(cleanupOverrideName, [
        "if ([200, 204, 404].indexOf(pm.response.code) < 0) { throw new Error('cleanup status ' + pm.response.code + ' body ' + pm.response.text()); }",
      ], cleanupProviderName))
    ));
  }
  cleanupItems.push(item(
    `catwiring-${sid}-cleanup`,
    cleanupProviderName,
    request("DELETE", url(["api", "providers", seg]), null),
    events(null, cleanupTest(cleanupProviderName))
  ));

  return {
    name: sc.title,
    description: sc.description,
    item: [...items, { name: "Cleanup", item: cleanupItems }],
    event: events(folderPrerequest(sc.requires || []), null),
  };
}

// --------------------------------------------------------------------------- //
// Scenarios — six canonical wiring contracts, generated per provider
// --------------------------------------------------------------------------- //

function scenariosFor(provider) {
  const p = provider.type;
  const MODEL_A = provider.modelA;
  const MODEL_B = provider.modelB;
  const INFERENCE_MODEL = provider.inferenceModel;
  const ALIAS = `catwiring-alias-${p}-{{run_id}}`;
  // Collection variable holding the live model captured for the blacklist
  // re-gate scenario; unique per provider so suites never cross-read.
  const BL_VAR = `bl_target_${p}`;

  return [
    {
      id: `${p}-add-provider-and-key`,
      title: `Add provider and key surfaces models (${p})`,
      description: "A fresh provider plus one gated key surfaces that key's allowed model in the catalog.",
      steps: [
        { type: "addProvider" },
        { type: "addKey", key: key({ id: "k1", models: [MODEL_A] }) },
        { type: "assertModels", subset: [MODEL_A], waitSeconds: 2, label: "key model appears in catalog" },
        { type: "cleanup" },
      ],
    },
    {
      id: `${p}-update-key-models`,
      title: `Updating key model set re-gates the catalog (${p})`,
      description: "Changing a key's allow-list invalidates the stale live entry and re-gates the surfaced models.",
      steps: [
        { type: "addProvider", keys: [key({ id: "k1", models: [MODEL_A] })] },
        { type: "assertModels", subset: [MODEL_A], waitSeconds: 2, label: "initial model gated in" },
        { type: "updateKey", key: key({ id: "k1", models: [MODEL_B] }) },
        { type: "assertModels", subset: [MODEL_B], absent: [MODEL_A], waitSeconds: 2, label: "new model gated in, old gated out" },
        { type: "cleanup" },
      ],
    },
    {
      id: `${p}-disable-reenable-key`,
      title: `Disabled key drops models, re-enable restores (${p})`,
      description: "A disabled key is skipped during aggregation; re-enabling it brings its models back.",
      steps: [
        { type: "addProvider", keys: [key({ id: "k1", models: [MODEL_A] })] },
        { type: "assertModels", subset: [MODEL_A], waitSeconds: 2, label: "model present while enabled" },
        { type: "updateKey", key: key({ id: "k1", models: [MODEL_A], enabled: false }) },
        { type: "assertModels", absent: [MODEL_A], waitSeconds: 2, label: "model gone while disabled" },
        { type: "updateKey", key: key({ id: "k1", models: [MODEL_A], enabled: true }) },
        { type: "assertModels", subset: [MODEL_A], waitSeconds: 2, label: "model returns when re-enabled" },
        { type: "cleanup" },
      ],
    },
    {
      id: `${p}-delete-key-sibling-survives`,
      title: `Deleting one key leaves sibling models intact (${p})`,
      description: "With two keys gating distinct models, deleting one removes only its models; the sibling's survive.",
      steps: [
        { type: "addProvider", keys: [key({ id: "k1", models: [MODEL_A] }), key({ id: "k2", models: [MODEL_B] })] },
        { type: "assertModels", superset: [MODEL_A, MODEL_B], waitSeconds: 2, label: "both keys' models present" },
        { type: "deleteKey", id: "k1" },
        { type: "assertModels", subset: [MODEL_B], absent: [MODEL_A], waitSeconds: 2, label: "sibling model survives delete" },
        { type: "cleanup" },
      ],
    },
    {
      id: `${p}-delete-provider`,
      title: `Deleting provider removes it from the catalog (${p})`,
      description: "Removing the provider drops all of its models from the catalog read endpoints.",
      steps: [
        { type: "addProvider", keys: [key({ id: "k1", models: [MODEL_A] })] },
        { type: "assertModels", subset: [MODEL_A], waitSeconds: 2, label: "model present before delete" },
        { type: "deleteProvider" },
        { type: "assertModels", empty: true, waitSeconds: 1, label: "no models after provider delete" },
        { type: "cleanup" },
      ],
    },
    {
      id: `${p}-alias-resolution`,
      title: `Alias resolves to underlying model at inference (${p})`,
      description: "A key alias routes an inference request to the underlying wire model rather than being rejected.",
      steps: [
        { type: "addProvider", keys: [key({ id: "k1", models: [ALIAS, INFERENCE_MODEL], aliases: { [ALIAS]: INFERENCE_MODEL } })] },
        { type: "assertModels", subset: [INFERENCE_MODEL], waitSeconds: 2, label: "aliased key model present" },
        { type: "assertInference", requestModel: ALIAS, expectResolved: INFERENCE_MODEL, label: "alias resolves to underlying model" },
        { type: "cleanup" },
      ],
    },
    {
      id: `${p}-blacklist-regate`,
      title: `Blacklisting a model re-gates a wildcard catalog (${p})`,
      description:
        "A wildcard key surfaces the upstream's live model list; adding one of those models to the key's " +
        "blacklist drops it from the catalog while the rest of the list stays. The target model is captured " +
        "from the live list at run time because some upstreams only report dated ids.",
      steps: [
        { type: "addProvider", keys: [key({ id: "k1", models: ["*"] })] },
        { type: "captureModel", varName: BL_VAR, waitSeconds: 2, label: "wildcard catalog serves live models" },
        { type: "updateKey", key: key({ id: "k1", models: ["*"], blacklisted: [`{{${BL_VAR}}}`] }) },
        { type: "assertModels", absentVars: [BL_VAR], nonEmpty: true, waitSeconds: 2, label: "blacklisted model gated out, catalog still populated" },
        { type: "cleanup" },
      ],
    },
    {
      id: `${p}-multi-key-union`,
      title: `Catalog aggregates the union across enabled keys (${p})`,
      description: "Two keys gating distinct models both contribute: the catalog lists the union of their allow-lists.",
      steps: [
        { type: "addProvider", keys: [key({ id: "k1", models: [MODEL_A] }), key({ id: "k2", models: [MODEL_B] })] },
        { type: "assertModels", superset: [MODEL_A, MODEL_B], waitSeconds: 2, label: "catalog lists union of both keys' models" },
        { type: "cleanup" },
      ],
    },
    {
      id: `${p}-model-details-gating`,
      title: `Model details endpoint respects the key gate (${p})`,
      description: "/api/models/details lists only the models the provider's keys allow, like the plain list endpoint.",
      steps: [
        { type: "addProvider", keys: [key({ id: "k1", models: [MODEL_A] })] },
        { type: "assertModelDetails", subset: [MODEL_A], absent: [MODEL_B], waitSeconds: 2, label: "details list gated to key models" },
        { type: "cleanup" },
      ],
    },
    {
      id: `${p}-base-models-stable`,
      title: `Base model list is unaffected by key changes (${p})`,
      description:
        "/api/models/base reflects the datasheet's distinct base names; removing a model from a key's " +
        "allow-list must not remove its base name from that list.",
      steps: [
        { type: "addProvider", keys: [key({ id: "k1", models: [MODEL_A] })] },
        { type: "assertBaseModels", model: MODEL_A, waitSeconds: 1, label: "base name listed while key allows it" },
        { type: "updateKey", key: key({ id: "k1", models: [MODEL_B] }) },
        { type: "assertBaseModels", model: MODEL_A, waitSeconds: 1, label: "base name still listed after key change" },
        { type: "cleanup" },
      ],
    },
  ].map((sc) => ({ ...sc, provider }));
}

// Scenarios whose wiring is base-type independent run once instead of per
// provider; they all use the first provider entry as an arbitrary base type.
const GLOBAL_SCENARIOS = [
  // A keyless custom provider is gate-unrestricted at request time but
  // contributes no rows to the catalog read: there is no live discovery
  // without keys, and datasheet rows are keyed by standard provider names only.
  {
    id: "keyless-provider",
    title: "Keyless provider is listed but contributes no catalog rows",
    description:
      "A custom provider created with is_key_less=true appears in the providers list; its catalog read " +
      "succeeds and is empty (no live discovery without keys, no datasheet rows under the custom name).",
    provider: PROVIDERS[0],
    steps: [
      { type: "addProvider", keyless: true },
      { type: "assertProviders", waitSeconds: 1, label: "keyless provider appears in providers list" },
      { type: "assertModels", empty: true, waitSeconds: 1, label: "keyless provider has no catalog rows" },
      { type: "cleanup" },
    ],
  },
  // Discovery failure must degrade, not blank: when the upstream's list-models
  // endpoint is unreachable, the catalog still serves the models aggregated
  // from the keys' explicit allow-lists. Port 9 (discard) is never listening,
  // so the failure is deterministic and no request leaves the host.
  {
    id: "list-models-failing",
    title: "Unreachable list-models upstream keeps key allow-list models",
    description:
      "A provider whose base_url points at a dead port cannot complete live model discovery; the catalog " +
      "still surfaces the models explicitly allowed by its keys.",
    provider: PROVIDERS[0],
    steps: [
      { type: "addProvider", baseUrl: "http://127.0.0.1:9", keys: [key({ id: "k1", models: [PROVIDERS[0].modelA] })] },
      { type: "assertModels", subset: [PROVIDERS[0].modelA], waitSeconds: 2, label: "key allow-list survives discovery failure" },
      { type: "cleanup" },
    ],
  },
  // A list-models upstream that never answers is cut off by the aggregate's
  // per-page deadline (10s) before its worker can fall back to the catalog.
  // The runner serves {{silent_upstream_url}} from runners/lib/silent-upstream.mjs,
  // a loopback listener that accepts and never responds, so the hang does not
  // depend on how the host's network treats an unrouted address; the scenario
  // is skipped when that variable is unset. The page deadline is a fixed 10s,
  // so proving the deadline path costs that long. The listing must take at
  // least the page deadline, so a poll that failed fast instead fails the step,
  // and must answer well before the provider's own 15s request timeout, so a
  // listing that waited on that timeout instead of the page deadline fails too.
  // That timeout bounds the hung discovery, so cleanup does not wait on it.
  // GET /v1/models with no provider must still list the key's allowed model for
  // this provider and report a list_models_failed key status for it.
  {
    id: "list-models-timeout",
    title: "List-models upstream cut off by the page deadline keeps last-known models in /v1/models",
    description:
      "A provider whose base_url never answers is cut off by the aggregate /v1/models page deadline; the " +
      "aggregate still lists the models its keys allow, with a list_models_failed key status for the provider.",
    provider: PROVIDERS[0],
    requires: ["silent_upstream_url"],
    steps: [
      { type: "addProvider", baseUrl: "{{silent_upstream_url}}", requestTimeoutSeconds: 15, keys: [key({ id: "k1", models: [PROVIDERS[0].modelA] })] },
      { type: "assertModels", subset: [PROVIDERS[0].modelA], waitSeconds: 2, label: "catalog holds the key allow-list" },
      { type: "assertListAllModels", subset: [PROVIDERS[0].modelA], failedStatus: true, minResponseMs: 9500, maxResponseMs: 13000, label: "aggregate keeps last-known models and reports the failed poll" },
      { type: "cleanup" },
    ],
  },
  // With list_models excluded from allowed_requests, discovery never runs: a
  // wildcard key has no live list to expand against and surfaces nothing,
  // while an explicit allow-list still surfaces through the key aggregates.
  // The wait before the empty read is deliberately longer than discovery
  // normally takes, so a wrongly-attempted discovery would be caught.
  {
    id: "list-models-disabled",
    title: "Disallowed list-models blocks discovery but not explicit allow-lists",
    description:
      "A provider whose allowed_requests excludes list_models performs no live discovery: a wildcard key " +
      "surfaces no catalog rows, while a key with an explicit allow-list still surfaces its models.",
    provider: PROVIDERS[0],
    steps: [
      {
        type: "addProvider",
        allowedRequests: { chat_completion: true, chat_completion_stream: true },
        keys: [key({ id: "k1", models: ["*"] })],
      },
      { type: "assertModels", empty: true, waitSeconds: 4, label: "wildcard key surfaces nothing without discovery" },
      { type: "addKey", key: key({ id: "k2", models: [PROVIDERS[0].modelB] }) },
      { type: "assertModels", subset: [PROVIDERS[0].modelB], waitSeconds: 2, label: "explicit allow-list still surfaces" },
      { type: "cleanup" },
    ],
  },
  // GET /api/models?decisions=true lists a custom Gemini provider's model by its saved datasheet
  // supports_decisions in either direction (the rule its Decision call gates on), not by the
  // gemini-decision- name alone.
  {
    id: "dec-gemini-sheet",
    title: "decisions=true follows a saved supports_decisions on a custom Gemini provider",
    description:
      "A custom Gemini provider whose key allows gemini-2.5-flash does not list it with decisions=true. " +
      "A saved datasheet entry for the provider's own name with supports_decisions=true lists it; " +
      "updated to supports_decisions=false it is gone again, while the unfiltered read keeps it.",
    provider: PROVIDERS.find((p) => p.type === "gemini"),
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["gemini-2.5-flash"] })] },
      { type: "assertModels", subset: ["gemini-2.5-flash"], waitSeconds: 2, label: "model listed without the decisions filter" },
      { type: "assertModels", query: [{ key: "decisions", value: "true" }], absent: ["gemini-2.5-flash"], waitSeconds: 1, label: "decisions=true leaves out a model with no supports_decisions" },
      { type: "saveDatasheetOverride", model: "gemini-2.5-flash", paramsPatch: { supports_decisions: true }, label: "save supports_decisions=true for the provider's model" },
      { type: "assertModels", query: [{ key: "decisions", value: "true" }], subset: ["gemini-2.5-flash"], waitSeconds: 2, label: "decisions=true lists the model once supports_decisions=true" },
      { type: "saveDatasheetOverride", model: "gemini-2.5-flash", paramsPatch: { supports_decisions: false }, label: "update to supports_decisions=false" },
      { type: "assertModels", query: [{ key: "decisions", value: "true" }], absent: ["gemini-2.5-flash"], waitSeconds: 2, label: "decisions=true leaves the model out once supports_decisions=false" },
      { type: "assertModels", subset: ["gemini-2.5-flash"], waitSeconds: 1, label: "the unfiltered read still lists it" },
      { type: "cleanup" },
    ],
  },
  // GET /v1/models marks a key alias with the decisions output modality only when every enabled key
  // that may serve it points it at a decision-only model. The catalog's alias index keeps one owner
  // per alias (the last enabled key, here the decision key), so a marker read from it alone would
  // mark judge although a request for it can go through the chat key.
  {
    id: "dec-alias-keys",
    title: "Decision marker on a key alias follows every serving key",
    description:
      "A custom Gemini provider allowing decisions has a chat key mapping judge to gemini-3-flash and, added " +
      "last, a decision key mapping judge and sole-judge to gemini-decision-1. GET /v1/models lists judge " +
      "without the decisions output modality and sole-judge with it.",
    provider: PROVIDERS.find((p) => p.type === "gemini"),
    steps: [
      {
        type: "addProvider",
        allowedRequests: { list_models: true, decisions: true },
        keys: [
          key({ id: "chat", models: ["judge"], aliases: { judge: "gemini-3-flash" } }),
          key({ id: "decision", models: ["*"], aliases: { judge: "gemini-decision-1", "sole-judge": "gemini-decision-1" } }),
        ],
      },
      {
        type: "assertDecisionModalities",
        marked: ["sole-judge"],
        unmarked: ["judge"],
        waitSeconds: 2,
        label: "an alias one serving key maps to a chat model stays unmarked; one every key maps to a decision model is marked",
      },
      { type: "cleanup" },
    ],
  },
];

const SCENARIOS = [...PROVIDERS.flatMap(scenariosFor), ...GLOBAL_SCENARIOS];

function vllmKeyFilterScenario() {
  const sid = "vllm-management-key-filter";
  const title = "vLLM management model listing by key (#11129)";
  const cleanupName = `cleanup: delete provider [${sid}]`;
  const providerPath = ["api", "providers", "vllm"];
  const items = [];
  const add = (tag, method, path, body, script, query = []) => {
    const name = `${tag} [${sid}]`;
    items.push(item(`catwiring-${sid}-${tag}`, name, request(method, url(path, query), body),
      events(null, script(name))));
  };

  add("create-provider", "POST", ["api", "providers"], {
    provider: "vllm", network_config: { allow_private_network: true },
  }, (name) => mutationTest(name, [200, 201], null));
  for (const side of ["a", "b"]) {
    const kid = `key-${side}`;
    const servedName = `alias-${side}`;
    add(`create-${kid}`, "POST", [...providerPath, "keys"], {
      id: keyId(sid, kid), name: keyName(sid, kid), models: ["*"], weight: 1,
      aliases: { [`only-${side}`]: servedName, "shared-vllm": servedName },
      vllm_key_config: { url: "{{vllm_fixture_url}}", model_name: servedName },
    }, (name) => mutationTest(name, [200, 201], cleanupName));
  }

  // First observe both keys in the provider-wide catalog so a missing sibling
  // model cannot make the later key-specific assertions pass by accident.
  add("provider-catalog", "GET", ["api", "models"], null, (name) => pollTest(name, [
    "if (pm.response.code !== 200) { throw new Error(pm.response.text()); }",
    "var names = pm.response.json().models.map(function (row) { return row.name; });",
    "if (!['only-a', 'only-b', 'shared-vllm'].every(function (alias) { return names.indexOf(alias) >= 0; })) { throw new Error('waiting for all aliases, got ' + JSON.stringify(names)); }",
  ], cleanupName), [{ key: "provider", value: "vllm" }, { key: "limit", value: "1000" }]);

  for (const [tag, path] of [["catalog", ["api", "models"]], ["details", ["api", "models", "details"]]]) {
    for (const sides of [["a"], ["b"], ["a", "b"]]) {
      const keys = sides.map((side) => keyId(sid, "key-" + side)).join(",");
      add(tag + "-filtered-to-key-" + sides.join("-"), "GET", path, null, (name) => [
        `pm.test(${JSON.stringify(name)}, function () {`,
        "if (pm.response.code !== 200) { throw new Error(pm.response.text()); }",
        "var rows = pm.response.json().models;",
        `var selected = pm.variables.replaceIn(${JSON.stringify(keys)}).split(",");`,
        "function checkAlias(alias, expected) {",
        "  var matches = rows.filter(function (row) { return row.name === alias; });",
        "  pm.expect(matches.length, alias).to.equal(expected.length ? 1 : 0);",
        "  if (expected.length) { pm.expect(matches[0].accessible_by_keys, alias).to.have.members(expected); }",
        "}",
        "checkAlias('shared-vllm', selected);",
        ...["a", "b"].map((side) => {
          const index = sides.indexOf(side);
          return `checkAlias('only-${side}', ${index < 0 ? "[]" : `[selected[${index}]]`});`;
        }),
        "rows.forEach(function (row) {",
        "  pm.expect(row.accessible_by_keys, row.name).to.be.an('array').that.is.not.empty;",
        "  pm.expect(selected, row.name).to.include.members(row.accessible_by_keys);",
        "});",
        "});",
      ], [{ key: "provider", value: "vllm" }, { key: "keys", value: keys }, { key: "limit", value: "1000" }]);
    }
  }

  return {
    name: title,
    description: "Two wildcard vLLM keys serve different names. Both management endpoints must scope a key-filtered listing to the selected key.",
    event: events(folderPrerequest(["vllm_fixture_url"]), null),
    item: [...items, { name: "Cleanup", item: [item(`catwiring-${sid}-cleanup`, cleanupName,
      request("DELETE", url(providerPath)), events(null, cleanupTest(cleanupName)))] }],
  };
}

// The runner supplies a credential-free vLLM fixture that advertises two names for the same model.
function vllmServedNamesScenario() {
  const sid = "vllm-served-names";
  const cleanupName = `cleanup: delete provider [${sid}]`;
  const key = (modelName, { keySlot = "k1", ...options } = {}) => ({
    id: keyId(sid, keySlot),
    name: keyName(sid, keySlot),
    models: ["*"],
    weight: 1,
    vllm_key_config: { url: "{{vllm_fixture_url}}", model_name: modelName },
    ...options,
  });
  const items = [];
  const add = (tag, method, path, body, script, query = [], headers = []) => {
    const name = `${tag} [${sid}]`;
    items.push(item(`catwiring-${sid}-${tag}`, name, request(method, url(path, query), body, headers),
      events(null, script(name))));
  };
  const assertNames = (tag, path, field, expected, unfiltered = false) => {
    const inventory = field === "data";
    const values = inventory ? expected.map((name) => `vllm/${name}`) : [...expected];
    const query = [{ key: "provider", value: "vllm" }, { key: "limit", value: "1000" }];
    if (unfiltered) query.push({ key: "unfiltered", value: "true" });
    add(tag, "GET", path, null, (name) => [
      "if (pm.response.code !== 200) {",
      ...mutationTest(name, [200], cleanupName),
      "} else {",
      ...pollTest(name, [
        `var rows = pm.response.json().${field};`,
        "if (!Array.isArray(rows)) { throw new Error('missing model list: ' + pm.response.text()); }",
        `var names = rows.map(function (m) { return m.${inventory ? "id" : "name"}; }).sort();`,
        `var expected = ${JSON.stringify(values.sort())};`,
        "if (JSON.stringify(names) !== JSON.stringify(expected)) { throw new Error('model names ' + JSON.stringify(names) + ', expected ' + JSON.stringify(expected)); }",
      ], cleanupName),
      "}",
    ], query);
  };
  const route = (tag, model, assertions, keySlot) => {
    const headers = keySlot ? [{ key: "x-bf-api-key-id", value: keyId(sid, keySlot) }] : [];
    add(tag, "POST", ["v1", "chat", "completions"], {
      model,
      messages: [{ role: "user", content: "hello" }],
      max_tokens: 5,
    }, (name) => singleTest(name, assertions, cleanupName), [], headers);
  };
  const servedBy = (keySlot, servedName) => [
    ...inferenceSuccessLines(),
    `var expectedModel = ${JSON.stringify(servedName)};`,
    "if (body.model !== expectedModel) { throw new Error('expected response.model ' + expectedModel + ', got ' + body.model); }",
    "var routing = (body.extra_fields || {}).routing_info || {};",
    `var expectedKey = pm.variables.replaceIn(${JSON.stringify(keyName(sid, keySlot))});`,
    "if (routing.provider !== 'vllm' || routing.key !== expectedKey) { throw new Error('expected vllm key ' + expectedKey + ', got ' + JSON.stringify(routing)); }",
  ];
  const resolvedKey = (keySlot, servedName) => [
    ...servedBy(keySlot, servedName),
    "if ((routing.resolved_key_alias || {}).model_id !== expectedModel) { throw new Error('expected resolved model ' + expectedModel + ', got ' + JSON.stringify(routing)); }",
  ];
  const resolved = resolvedKey("k1", "alias-b");
  const unresolved = [
    "if (pm.response.code !== 400) { throw new Error('expected HTTP 400, got ' + pm.response.code + ': ' + pm.response.text()); }",
    "var error = pm.response.json().error || {};",
    "if ('type' in error) { throw new Error('unexpected error.type: ' + pm.response.text()); }",
    "if (error.message !== 'could not auto resolve a provider for the request, please specify a provider explicitly') { throw new Error('unexpected refusal: ' + pm.response.text()); }",
  ];
  add("create-provider", "POST", ["api", "providers"], {
    provider: "vllm", network_config: { allow_private_network: true },
  }, (name) => mutationTest(name, [200, 201], null));
  add("create-key", "POST", ["api", "providers", "vllm", "keys"], key("alias-a"),
    (name) => mutationTest(name, [200, 201], cleanupName));
  assertNames("configured-name-in-catalog", ["api", "models"], "models", ["alias-a"]);
  assertNames("configured-name-in-details", ["api", "models", "details"], "models", ["alias-a"]);
  assertNames("configured-name-in-inventory", ["v1", "models"], "data", ["alias-a"]);
  assertNames("unfiltered-names", ["api", "models"], "models", ["alias-a", "alias-b"], true);
  assertNames("unfiltered-names-in-details", ["api", "models", "details"], "models", ["alias-a", "alias-b"], true);
  const keyPath = ["api", "providers", "vllm", "keys", keyId(sid, "k1")];
  add("change-served-name", "PUT", keyPath, key("alias-b", { models: ["alias-a", "alias-b"] }),
    (name) => mutationTest(name, [200], cleanupName));
  // Exercise routing immediately, before any polling can mask stale key state.
  route("route-updated-served-name", "alias-b", servedBy("k1", "alias-b"));
  route("reject-previous-served-name", "alias-a", unresolved);
  assertNames("updated-name-in-inventory", ["v1", "models"], "data", ["alias-b"]);
  assertNames("updated-name-in-catalog", ["api", "models"], "models", ["alias-b"]);
  assertNames("updated-name-in-details", ["api", "models", "details"], "models", ["alias-b"]);
  const aliasKey = key("alias-b", {
    models: ["exact-b", "case-b", "regex-b", "regex:^unlisted-b$", "blocked-b", "wrong-target"],
    blacklisted_models: ["blocked-b"],
    aliases: {
      "exact-b": "alias-b",
      "Case-B": "alias-b",
      "regex:^(?:regex|unlisted)-(b)$": "alias-$1",
      "blocked-b": "alias-b",
      "wrong-target": "alias-a",
    },
  });
  add("allow-only-key-aliases", "PUT", keyPath, aliasKey,
    (name) => mutationTest(name, [200], cleanupName));
  route("route-exact-alias", "exact-b", resolved);
  route("route-case-insensitive-alias", "case-b", resolved);
  // The catalog preserves both the alias spelling and the explicit allowlist spelling.
  const allowedAliases = ["exact-b", "Case-B", "case-b", "regex-b"];
  assertNames("key-aliases-in-catalog", ["api", "models"], "models", allowedAliases);
  assertNames("key-aliases-in-details", ["api", "models", "details"], "models", allowedAliases);
  // The exact catalog assertions above exclude unlisted-b. Only the regex
  // allowlist and regex alias can admit this concrete name during routing.
  route("route-unlisted-regex-alias", "unlisted-b", resolved);
  route("reject-bare-served-name-while-enabled", "alias-b", unresolved);
  route("reject-blacklisted-name-while-enabled", "blocked-b", unresolved);
  add("disable-key", "PUT", keyPath, { ...aliasKey, enabled: false },
    (name) => mutationTest(name, [200], cleanupName));
  route("reject-bare-alias-while-disabled", "regex-b", unresolved);
  assertNames("disabled-key-in-catalog", ["api", "models"], "models", []);
  assertNames("disabled-key-in-details", ["api", "models", "details"], "models", []);
  add("reenable-key", "PUT", keyPath, { ...aliasKey, enabled: true },
    (name) => mutationTest(name, [200], cleanupName));
  route("route-bare-alias", "regex-b", resolved);
  assertNames("reenabled-key-in-catalog", ["api", "models"], "models", allowedAliases);
  assertNames("reenabled-key-in-details", ["api", "models", "details"], "models", allowedAliases);
  add("delete-key", "DELETE", keyPath, null,
    (name) => mutationTest(name, [200, 204], cleanupName));
  route("reject-bare-alias-after-delete", "regex-b", unresolved);
  assertNames("deleted-key-in-catalog", ["api", "models"], "models", []);
  assertNames("deleted-key-in-details", ["api", "models", "details"], "models", []);

  const sharedAlias = "shared-vllm";
  // Each key permits its own served name. A sibling's served name appearing
  // in discovery must not make an alias to that name valid on this key.
  for (const [keySlot, suffix, servedName, otherServedName] of [
    ["k1", "a", "alias-a", "alias-b"],
    ["k2", "b", "alias-b", "alias-a"],
  ]) {
    const ownAlias = `only-${suffix}`;
    const wrongAlias = `wrong-key-${suffix}`;
    add(`create-sibling-key-${suffix}`, "POST", ["api", "providers", "vllm", "keys"], key(servedName, {
      keySlot,
      models: [sharedAlias, ownAlias, wrongAlias],
      aliases: { [sharedAlias]: servedName, [ownAlias]: servedName, [wrongAlias]: otherServedName },
    }), (name) => mutationTest(name, [200, 201], cleanupName));
  }
  const siblingAliases = ["only-a", "only-b", sharedAlias];
  assertNames("sibling-keys-in-catalog", ["api", "models"], "models", siblingAliases);
  assertNames("sibling-keys-in-details", ["api", "models", "details"], "models", siblingAliases);
  assertNames("sibling-keys-in-inventory", ["v1", "models"], "data", siblingAliases);
  route("route-shared-alias-on-key-a", sharedAlias, resolvedKey("k1", "alias-a"), "k1");
  route("route-shared-alias-on-key-b", sharedAlias, resolvedKey("k2", "alias-b"), "k2");
  route("reject-sibling-served-name-from-key-a", "wrong-key-a", unresolved);
  route("reject-sibling-served-name-from-key-b", "wrong-key-b", unresolved);

  // Establish that both keys contribute before simulating an empty inventory for key A.
  const keyBPath = ["api", "providers", "vllm", "keys", keyId(sid, "k2")];
  add("discover-key-b", "PUT", keyBPath, key("alias-b", { keySlot: "k2", aliases: {} }),
    (name) => mutationTest(name, [200], cleanupName));
  add("discover-key-a", "PUT", keyPath, key("alias-a", { aliases: {} }),
    (name) => mutationTest(name, [200], cleanupName));
  assertNames("both-keys-discovered-in-catalog", ["api", "models"], "models", ["alias-a", "alias-b"]);
  assertNames("both-keys-discovered-in-details", ["api", "models", "details"], "models", ["alias-a", "alias-b"]);
  const warmingKey = key("alias-a", { aliases: {} });
  warmingKey.vllm_key_config.url += "/warming";
  add("warm-key-a", "PUT", keyPath, warmingKey, (name) => mutationTest(name, [200], cleanupName));
  assertNames("partial-discovery-in-catalog", ["api", "models"], "models", ["alias-b"]);
  assertNames("partial-discovery-in-details", ["api", "models", "details"], "models", ["alias-b"]);
  route("route-configured-name-during-discovery", "alias-a", servedBy("k1", "alias-a"));
  route("reject-unknown-name-during-discovery", "alias-c", unresolved);
  return {
    name: "vLLM configured served model names (#10831)",
    description: "The local upstream lists alias-a and alias-b. Filtered discovery follows the configured model_name and alias allow/block lists after key updates. Unfiltered discovery exposes both upstream names. Two sibling keys each resolve the shared alias to their own served name.",
    // vLLM is a standard provider only. The runner supplies this URL when it boots a clean gateway.
    event: events(folderPrerequest(["vllm_fixture_url"]), null),
    item: [...items, { name: "Cleanup", item: [item(`catwiring-${sid}-cleanup`, cleanupName,
      request("DELETE", url(["api", "providers", "vllm"]), null), events(null, cleanupTest(cleanupName)))] }],
  };
}

const collection = buildCollection({
  id: "bifrost-model-catalog-wiring",
  name: "Bifrost Model Catalog Wiring",
  description:
    "End-to-end wiring tests between the management API and the model catalog. Live-upstream scenarios use " +
    "isolated, run-namespaced custom providers backed by a real upstream (OpenAI, Anthropic, or Gemini). The vLLM " +
    "scenarios use the standard vLLM provider on a dedicated gateway with a local fixture, both started by the runner. " +
    "Scenarios mutate their providers and keys and assert the catalog read endpoints reflect each mutation. Reads that " +
    "depend on the asynchronously populated live-model cache poll with exponential backoff. " +
    "Machine-generated by runners/build-model-catalog-wiring.mjs — do not hand-edit.",
  expandedScenarios: [...SCENARIOS.map(expandScenario), vllmKeyFilterScenario(), vllmServedNamesScenario()],
  extraVariables: [{ key: "vllm_fixture_url", value: "", type: "string" }],
  clearProviders: false,
  // OSS locks /api behind the setup token until an admin exists; the e2e profile sets one.
  setupToken: true,
});

writeCollection(resolveOutPath(DEFAULT_OUT), collection, [...SCENARIOS.map((s) => s.id), "vllm-management-key-filter", "vllm-served-names"]);
