#!/usr/bin/env node
// Generate the governance × model-catalog routing Postman collection.
//
// Each scenario stands up an isolated custom provider (backed by real OpenAI),
// adds gated keys, optionally creates a virtual key (VK) with provider/model/key
// restrictions, then drives inference and asserts the route taken. Two gates
// compose, evaluated in order:
//   1. governance  — VK provider allowlist, allowed/blacklisted models, key
//                    restriction. Rejects early (403/402/429).
//   2. catalog/key — per-key models/blacklist/aliases. Rejects at key selection
//                    with 400 "no keys found for provider: <p> and model: <m>".
//
// Verification:
//   * sync — on success assert extra_fields.routing_info {provider, model, key,
//     resolved_key_alias}; on rejection assert the error message (routing_info is
//     empty on errors raised before a route is chosen, and names the route on
//     errors after one is). Each routing request is sent once and judged once: before a
//     scenario's first inference request, a polling step waits for the model
//     catalog to list every provider's models (live discovery), and asserts nothing
//     about routing, so a route that only shows up on a retry fails.
//   * async — the stored log (polled), correlated by virtual_key_ids/providers:
//     status, selected_key_name, virtual_key presence. routing_engine_logs is
//     null for plain governance allow/deny, so it is NOT asserted here.
//
// VK key restriction is set via key_ids (["*"] = all keys); allow_all_keys/keys
// are ignored on input. Output is machine-generated — edit this script and re-run.
//
//   node build-routing-wiring.mjs [--out path.json]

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
  catalogReadyAssertLines,
  mutationTest,
  cleanupTest,
  allowDirectKeysItems,
  restoreClientConfigItem,
  buildCollection,
  writeCollection,
  resolveOutPath,
} from "./lib/collection-builder.mjs";

const HERE = dirname(fileURLToPath(import.meta.url));
const DEFAULT_OUT = join(HERE, "..", "collections", "bifrost-routing-wiring.postman_collection.json");

const NAME_PREFIX = "catwiring-rt-";

// Provider catalog. Key values use Bifrost's `env.<NAME>` resolution (credential
// read from the Bifrost process env at request time — no secret in the collection,
// nothing injected by the runner). base_url is omitted; the base type's default
// applies. Models are current, cheap, and asserted only as substrings/membership.
// A Bedrock model whose Converse backend reads s3:// media, and a chat content naming one image.
const BEDROCK_S3_MEDIA_MODEL = "us.amazon.nova-lite-v1:0";
// The bucket the listing key allows under jobs/. The served chat reads jobs/img.png from it, so a
// live run sets bedrock_s3_media_bucket to a bucket the Bedrock credentials can read holding that
// PNG. The refused chat names private/img.png in the same bucket, outside every key's list
// whatever bucket the run sets.
const BEDROCK_S3_MEDIA_BUCKET = "{{bedrock_s3_media_bucket}}";
// A bucket no key lists: derived from the listed one, so it never equals it whatever the run sets
// (bucket names compare exactly).
const BEDROCK_S3_UNLISTED_BUCKET = `${BEDROCK_S3_MEDIA_BUCKET}-unlisted`;
const s3Image = (url) => [{ type: "text", text: "describe" }, { type: "image_url", image_url: { url } }];

const PROVIDERS = {
  openai: { base: "openai", env: "OPENAI_API_KEY", model: "gpt-4o-mini", altModel: "gpt-4o" },
  anthropic: { base: "anthropic", env: "ANTHROPIC_API_KEY", model: "claude-haiku-4-5", altModel: "claude-sonnet-4-5" },
  gemini: { base: "gemini", env: "GEMINI_API_KEY", model: "gemini-2.5-flash", altModel: "gemini-2.5-flash-lite" },
  // Vertex is config-heavy and standard-only (no custom_provider_config). Its key
  // carries a vertex_key_config (project/region/credentials via env.) instead of a
  // value. region "global" serves the cross-region Claude models.
  vertex: {
    base: "vertex",
    standardOnly: true,
    model: "claude-sonnet-4-5",
    keyConfig: {
      vertex_key_config: {
        project_id: "env.VERTEX_PROJECT_ID",
        project_number: "env.VERTEX_PROJECT_NUMBER",
        region: "global",
        auth_credentials: "env.VERTEX_CREDENTIALS",
      },
    },
  },
  // Azure: standard-only; key carries the api key (value) plus azure_key_config.
  // Deployments are named after the model, so gpt-4o-mini routes directly.
  azure: {
    base: "azure",
    standardOnly: true,
    model: "gpt-4o-mini",
    keyConfig: { value: "env.AZURE_API_KEY", azure_key_config: { endpoint: "env.AZURE_ENDPOINT" } },
  },
  // Bedrock: standard-only; bedrock_key_config (IAM creds + region). Claude needs
  // the cross-region inference-profile id ("us.anthropic.…").
  bedrock: {
    base: "bedrock",
    standardOnly: true,
    // Routed via a key alias so Bedrock exposes the common Claude name; the alias
    // resolves to the cross-region inference-profile id Bedrock requires.
    model: "claude-sonnet-4-5",
    aliasFor: { "claude-sonnet-4-5": "us.anthropic.claude-sonnet-4-5-20250929-v1:0" },
    keyConfig: {
      bedrock_key_config: { access_key: "env.AWS_ACCESS_KEY_ID", secret_key: "env.AWS_SECRET_ACCESS_KEY", region: "env.AWS_REGION" },
    },
  },
  // Typesafe: its native /typesafe/v1/systemone route is the one whose own provider can be a
  // bare decision model's candidate.
  typesafe: { base: "typesafe", env: "TYPESAFE_API_KEY", model: "jev-1.13.0" },
  // Hugging Face is only ever a candidate, never called: its scenario gives it placeholder keys
  // (badKey) and forbids list_models, so it needs no credential and has no env entry.
  huggingface: { base: "huggingface", model: "meta-llama/Llama-3.1-8B-Instruct" },
};
const DEFAULT_PROVIDER = "openai";

// Credentials a caller brings, made up so the provider refuses them.
const DIRECT_KEY = { "x-bf-direct-key": "true", Authorization: "Bearer not-a-key" };
const CLAUDE_CODE_OAUTH = { Authorization: "Bearer sk-ant-oat01-not-a-token", "User-Agent": "claude-cli/2.0.0 (external, cli)" };

// Back-compat aliases for the openai-based scenarios.
const MODEL_A = PROVIDERS.openai.altModel; // gpt-4o
const MODEL_B = PROVIDERS.openai.model; // gpt-4o-mini

// Models of the caller-credential scenario.
const CLAUDE_A = "claude-sonnet-5-5";
const CLAUDE_B = "claude-haiku-5-5";

// --------------------------------------------------------------------------- //
// Spec helpers
// --------------------------------------------------------------------------- //

// batchS3Config is a Bedrock key's batch_s3_config (bucket list, allow_any_bucket), merged into the
// provider's bedrock_key_config. blankValue stores a whitespace-only credential.
function key({ id, models = [], blacklisted = [], enabled = true, aliases = {}, weight, badKey = false, blankValue = false, serviceTier, batchS3Config } = {}) {
  return { id, models, blacklisted, enabled, aliases, weight, badKey, blankValue, serviceTier, batchS3Config };
}

// Key names must be unique across all providers, so namespace by scenario + key
// id + run id. Assertions reference a key by its id and recompute this name.
// prov is the PROVIDERS entry: a value=env.<NAME> key for simple providers, or a
// provider-specific key config (e.g. vertex_key_config) when prov.keyConfig is set.
function keyBody(k, name, prov) {
  const out = { id: keyId(k.id), name, models: [...k.models], enabled: k.enabled };
  if (k.badKey) {
    // A deliberately invalid credential so the provider attempt fails upstream
    // (e.g. a 401), exercising the fallback path. The provider itself is real
    // and capable of the model — only the credential is broken.
    out.value = "sk-deadbeef-invalid-000";
  } else if (k.blankValue) {
    // The key API refuses an empty value but stores whitespace, which key selection treats as no credential.
    out.value = "   ";
  } else if (prov.keyConfig) Object.assign(out, prov.keyConfig);
  else out.value = `env.${prov.env}`;
  if (k.batchS3Config) {
    if (!out.bedrock_key_config) throw new Error(`key ${k.id}: batchS3Config needs a bedrock provider`);
    // A copy, so the shared PROVIDERS entry never carries one key's bucket config into another.
    out.bedrock_key_config = { ...out.bedrock_key_config, batch_s3_config: k.batchS3Config };
  }
  if (k.blacklisted.length) out.blacklisted_models = [...k.blacklisted];
  // prov.aliasFor lets a provider expose a common model name (e.g. Bedrock maps
  // claude-sonnet-4-5 → its inference-profile id). Scenario aliases win on conflict.
  const aliases = { ...(prov.aliasFor || {}), ...k.aliases };
  if (Object.keys(aliases).length) out.aliases = aliases;
  if (k.weight != null) out.weight = k.weight;
  if (k.serviceTier != null) out.service_tier = k.serviceTier;
  return out;
}

const keyNameSeg = (sid, kid) => `catwiring-rt-${sid}-${kid}-{{run_id}}`;
const jsKeyName = (sid, kid) => `'catwiring-rt-${sid}-${kid}-' + pm.variables.get('run_id')`;
// JS expression for a provider's run-scoped name (ref "self" = primary provider).
const jsSegFor = (sid, ref) =>
  !ref || ref === "self"
    ? `'${NAME_PREFIX}${sid}-' + pm.variables.get('run_id')`
    : `'${NAME_PREFIX}${sid}-${ref}-' + pm.variables.get('run_id')`;

// A VK provider config. provider_ref 'self' targets this scenario's provider.
function vkProvider({ providerRef = "self", keyIds = ["*"], allowedModels = ["*"], blacklistedModels = [], weight = 1 } = {}) {
  return { providerRef, keyIds, allowedModels, blacklistedModels, weight };
}

const keyId = (kid) => `${kid}-{{run_id}}`;
const providerSeg = (sid) => NAME_PREFIX + sid + "-{{run_id}}";
const jsProviderName = (sid) => `'${NAME_PREFIX}${sid}-' + pm.variables.get('run_id')`;

// --------------------------------------------------------------------------- //
// Assertion line builders
// --------------------------------------------------------------------------- //

// Header checks shared by success and rejection: the routing-info provider header names a provider,
// and no response header carries a given prefix (a fallback's provider headers leaking through).
function routeHeaderLines(step, jsNameOf) {
  const lines = [];
  if (step.expectHeaderProviderRef != null) {
    lines.push(`var headerProvider = ${jsNameOf(step.expectHeaderProviderRef)};`);
    lines.push("if (pm.response.headers.get('x-bifrost-routing-info-provider') !== headerProvider) { throw new Error('x-bifrost-routing-info-provider=' + pm.response.headers.get('x-bifrost-routing-info-provider') + ' expected ' + headerProvider); }");
  }
  if (step.expectNoHeaderPrefix) {
    lines.push(`var bannedPrefix = ${JSON.stringify(step.expectNoHeaderPrefix.toLowerCase())};`);
    lines.push("pm.response.headers.each(function (h) { if (String(h.key).toLowerCase().indexOf(bannedPrefix) === 0) { throw new Error('response carries header ' + h.key + ': ' + h.value); } });");
  }
  return lines;
}

// The decision routes take one predicate question and answer with one typed answer. Besides the
// three canonical routes, every SDK mount that reuses the OpenAI routes serves OpenAI's Decisions
// API at /v1/decisions and /decisions (transports/bifrost-http/integrations/openai.go), with the
// OpenAI integration's provider preference.
const DECISION_ROUTE_PATHS = {
  decisions: "/v1/decisions",
  "openai-decisions": "/openai/v1/decisions",
  "typesafe-systemone": "/typesafe/v1/systemone",
  "openai-decisions-unversioned": "/openai/decisions",
  "langchain-decisions": "/langchain/v1/decisions",
  "langchain-decisions-unversioned": "/langchain/decisions",
  "litellm-decisions": "/litellm/v1/decisions",
  "litellm-decisions-unversioned": "/litellm/decisions",
  "pydanticai-decisions": "/pydanticai/v1/decisions",
  "pydanticai-decisions-unversioned": "/pydanticai/decisions",
};
const DECISION_ENDPOINTS = new Set(Object.keys(DECISION_ROUTE_PATHS));
// The OpenAI-format Decisions paths other than /openai/v1/decisions: the same route factory, so the
// same bare-model resolution as /openai/v1/decisions.
const OPENAI_DECISION_ALIAS_ENDPOINTS = Object.keys(DECISION_ROUTE_PATHS).filter((e) => e.endsWith("-unversioned") || /^(langchain|litellm|pydanticai)-/.test(e));
// Every path that prefers openai for a bare model while openai is a candidate.
const OPENAI_DECISION_ENDPOINTS = ["openai-decisions", ...OPENAI_DECISION_ALIAS_ENDPOINTS];
const DECISION_BODY = {
  input: "Customer message: I was double charged last month and want a refund.",
  questions: [{ type: "predicate", name: "is_frustrated", instructions: "Is the customer frustrated?" }],
};
// Typesafe's native systemone body asks the same question: a map of questions and a state.
const SYSTEMONE_BODY = {
  state: DECISION_BODY.input,
  questions: { is_frustrated: { type: "noul", instructions: DECISION_BODY.questions[0].instructions } },
};

function routeAssertLines(sid, step, jsNameOf) {
  if (step.expectServedBy != null) {
    // The request succeeded on this key. Error answers carry routing headers too, so the status
    // is checked first: any other status (a storage refusal, auth, a missing object, 5xx) fails.
    return [
      "if (pm.response.code !== 200) { throw new Error('route status ' + pm.response.code + ' body ' + pm.response.text()); }",
      `var expectedKey = ${jsKeyName(sid, step.expectServedBy)};`,
      "var servedKey = pm.response.headers.get('x-bifrost-routing-info-key');",
      "if (servedKey !== expectedKey) { throw new Error('x-bifrost-routing-info-key=' + servedKey + ' expected ' + expectedKey); }",
    ];
  }
  if (step.expectStatus === 200 && DECISION_ENDPOINTS.has(step.endpoint)) {
    // A decision answers with typed answers, not choices; the route that served it rides on the headers.
    const lines = [
      "if (pm.response.code !== 200) { throw new Error('route status ' + pm.response.code + ' body ' + pm.response.text()); }",
      "var body = pm.response.json();",
      step.endpoint === "typesafe-systemone"
        ? "if (!body.answers || Object.keys(body.answers).length !== 1 || !body.answers.is_frustrated || body.answers.is_frustrated.type !== 'noul' || typeof body.answers.is_frustrated.noul !== 'number' || body.answers.is_frustrated.noul < 0 || body.answers.is_frustrated.noul > 1) { throw new Error('not one noul answer with a noul in [0, 1]: ' + pm.response.text()); }"
        : "if (!Array.isArray(body.answers) || body.answers.length !== 1 || body.answers[0].type !== 'predicate' || body.answers[0].name !== 'is_frustrated' || typeof body.answers[0].probability !== 'number' || body.answers[0].probability < 0 || body.answers[0].probability > 1) { throw new Error('not one predicate answer named is_frustrated with a probability in [0, 1]: ' + pm.response.text()); }",
      "var served = pm.response.headers.get('x-bifrost-routing-info-provider');",
    ];
    const refs = step.expectProviderOneOf || [step.routeRef];
    lines.push(`var allowedProviders = [${refs.map((r) => jsNameOf(r)).join(", ")}];`);
    lines.push("if (allowedProviders.indexOf(served) < 0) { throw new Error('x-bifrost-routing-info-provider=' + served + ' not in ' + JSON.stringify(allowedProviders)); }");
    if (step.expectKeyId != null) {
      lines.push(`var expectedKey = ${jsKeyName(sid, step.expectKeyId)};`);
      lines.push("var servedKey = pm.response.headers.get('x-bifrost-routing-info-key');");
      lines.push("if (servedKey !== expectedKey) { throw new Error('x-bifrost-routing-info-key=' + servedKey + ' expected ' + expectedKey); }");
    }
    if (step.expectIsFallback != null) {
      // The header is set only on a fallback answer (absent = false).
      lines.push("var isFallback = pm.response.headers.get('x-bifrost-routing-info-is-fallback') === 'true';");
      lines.push(`if (isFallback !== ${JSON.stringify(step.expectIsFallback)}) { throw new Error('x-bifrost-routing-info-is-fallback=' + pm.response.headers.get('x-bifrost-routing-info-is-fallback')); }`);
    }
    return [...lines, ...routeHeaderLines(step, jsNameOf)];
  }
  if (step.expectStatus === 200 && step.endpoint === "anthropic") {
    // The /anthropic route answers in the Messages shape; routing info rides on the headers.
    const lines = [
      "if (pm.response.code !== 200) { throw new Error('route status ' + pm.response.code + ' body ' + pm.response.text()); }",
      "var body = pm.response.json();",
      "if (body.type !== 'message' || !Array.isArray(body.content) || body.content.length === 0) { throw new Error('not a Messages-shaped answer: ' + pm.response.text()); }",
    ];
    if (step.expectProviderOneOf) {
      lines.push(`var allowedProviders = [${step.expectProviderOneOf.map((r) => jsNameOf(r)).join(", ")}];`);
      lines.push("var served = pm.response.headers.get('x-bifrost-routing-info-provider');");
      lines.push("if (allowedProviders.indexOf(served) < 0) { throw new Error('x-bifrost-routing-info-provider=' + served + ' not in ' + JSON.stringify(allowedProviders)); }");
    }
    return [...lines, ...routeHeaderLines(step, jsNameOf)];
  }
  if (step.expectStatus === 200) {
    const lines = [
      "if (pm.response.code !== 200) { throw new Error('route status ' + pm.response.code + ' body ' + pm.response.text()); }",
      "var body = pm.response.json();",
      "if (!body.choices || body.choices.length === 0) { throw new Error('no choices'); }",
      "var ri = (body.extra_fields || {}).routing_info || {};",
      ...routeHeaderLines(step, jsNameOf),
    ];
    if (step.expectProviderOneOf) {
      lines.push(`var allowedProviders = [${step.expectProviderOneOf.map((r) => jsNameOf(r)).join(", ")}];`);
      lines.push("if (allowedProviders.indexOf(ri.provider) < 0) { throw new Error('routing_info.provider=' + ri.provider + ' not in ' + JSON.stringify(allowedProviders)); }");
    } else {
      lines.push(`var providerName = ${jsNameOf(step.routeRef)};`);
      lines.push("if (ri.provider !== providerName) { throw new Error('routing_info.provider=' + ri.provider + ' expected ' + providerName); }");
    }
    if (step.expectKeyId != null) {
      lines.push(`var expectedKey = ${jsKeyName(sid, step.expectKeyId)};`);
      lines.push("if (ri.key !== expectedKey) { throw new Error('routing_info.key=' + ri.key + ' expected ' + expectedKey); }");
    }
    if (step.expectResolvedModelId != null) {
      lines.push(
        `if (!ri.resolved_key_alias || ri.resolved_key_alias.model_id !== ${JSON.stringify(step.expectResolvedModelId)}) { throw new Error('resolved_key_alias=' + JSON.stringify(ri.resolved_key_alias)); }`
      );
    }
    if (step.expectIsFallback != null) {
      lines.push(`if (Boolean(ri.is_fallback) !== ${JSON.stringify(step.expectIsFallback)}) { throw new Error('is_fallback=' + ri.is_fallback); }`);
    }
    if (step.expectPrimaryProviderRef != null) {
      lines.push(`var expectedPrimary = ${jsNameOf(step.expectPrimaryProviderRef)};`);
      lines.push("if (ri.primary_provider !== expectedPrimary) { throw new Error('primary_provider=' + ri.primary_provider + ' expected ' + expectedPrimary); }");
    }
    if (step.expectPrimaryModel != null) {
      lines.push(`if (ri.primary_model !== ${JSON.stringify(step.expectPrimaryModel)}) { throw new Error('primary_model=' + ri.primary_model); }`);
    }
    return lines;
  }
  const lines = [
    `if (pm.response.code !== ${step.expectStatus}) { throw new Error('expected status ${step.expectStatus} got ' + pm.response.code + ' body ' + pm.response.text()); }`,
    "var body = pm.response.json();",
    // /typesafe answers errors in Typesafe's native {"detail": {"message"}} shape; every other route in Bifrost's.
    step.endpoint === "typesafe-systemone"
      ? "var msg = (body.detail && body.detail.message) || '';"
      : "var msg = (body.error && (body.error.message || body.error)) || body.message || '';",
  ];
  if (step.expectErrorSubstr) {
    // Run variables such as {{run_id}} are not substituted inside script source, so resolve them here.
    if (Array.isArray(step.expectErrorSubstr)) {
      // An array checks that the message contains each of its parts.
      lines.push(`${JSON.stringify(step.expectErrorSubstr)}.forEach(function (part) {`);
      lines.push("  var expectedSubstr = pm.variables.replaceIn(part);");
      lines.push("  if (String(msg).indexOf(expectedSubstr) < 0) { throw new Error('error message=' + msg + ' expected to contain ' + expectedSubstr); }");
      lines.push("});");
    } else {
      lines.push(`var expectedSubstr = pm.variables.replaceIn(${JSON.stringify(step.expectErrorSubstr)});`);
      lines.push("if (String(msg).indexOf(expectedSubstr) < 0) { throw new Error('error message=' + msg + ' expected to contain ' + expectedSubstr); }");
    }
  }
  if (step.expectCandidateRefs) {
    // The resolver names the candidates sorted, comma-separated, in parentheses: match the whole list
    // through its closing parenthesis, so a message that leaves one out (or adds another) fails. The
    // ambiguity refusal follows the list with ';' and the all-ineligible one with ':'.
    lines.push(`var candidates = [${step.expectCandidateRefs.map((r) => jsNameOf(r)).join(", ")}].sort();`);
    lines.push("var expectedList = '(' + candidates.join(', ') + ')';");
    lines.push("if (String(msg).indexOf(expectedList) < 0) { throw new Error('error message=' + msg + ' expected candidate list ' + expectedList); }");
  }
  if (step.endpoint === "typesafe-systemone") {
    // Typesafe's native error body carries its error_type next to the message; a resolver refusal,
    // which sets no error type, is reported as api_error (core/providers/typesafe/errors.go).
    const want = step.expectErrorType || "api_error";
    lines.push(`var errorType = body.detail && body.detail.error_type;`);
    lines.push(`if (errorType !== ${JSON.stringify(want)}) { throw new Error('detail.error_type=' + errorType + ' expected ${want}'); }`);
  } else if (step.expectErrorType) {
    lines.push(`if (body.type !== ${JSON.stringify(step.expectErrorType)}) { throw new Error('error type=' + body.type + ' expected ${step.expectErrorType}'); }`);
  }
  return [...lines, ...routeHeaderLines(step, jsNameOf)];
}

function logAssertLines(sid, step, jsNameOf) {
  const lines = [
    `var providerName = ${jsNameOf(step.providerRef)};`,
    "if (pm.response.code !== 200) { throw new Error('logs status ' + pm.response.code); }",
    "var logs = (pm.response.json() || {}).logs || [];",
    `var model = ${JSON.stringify(step.model)};`,
    "var row = null;",
    "for (var i = 0; i < logs.length; i++) {",
    "  if (logs[i].provider === providerName && logs[i].model === model) { row = logs[i]; break; }",
    "}",
    "if (!row) { throw new Error('no log row for ' + providerName + '/' + model + ' in ' + logs.length + ' rows'); }",
    `if (row.status !== ${JSON.stringify(step.expectStatus)}) { throw new Error('log status=' + row.status); }`,
  ];
  if (step.expectSelectedKeyId != null) {
    lines.push(`var expectedKey = ${jsKeyName(sid, step.expectSelectedKeyId)};`);
    lines.push("if (row.selected_key_name !== expectedKey) { throw new Error('selected_key_name=' + row.selected_key_name + ' expected ' + expectedKey); }");
  }
  if (step.expectVkPresent) {
    lines.push("if (!row.virtual_key_id) { throw new Error('log row missing virtual_key_id'); }");
  }
  if (step.expectFallbackIndex != null) {
    lines.push(`if (row.fallback_index !== ${JSON.stringify(step.expectFallbackIndex)}) { throw new Error('fallback_index=' + row.fallback_index + ' expected ${step.expectFallbackIndex}'); }`);
  }
  return lines;
}

// One sample of a distribution probe: assert 200 and record which key served into
// a scenario-scoped set. `reset` clears the set on the first sample.
function distSampleTest(testname, sid, cleanupName, reset) {
  return [
    `var cleanupReq = ${JSON.stringify(cleanupName)};`,
    ...(reset ? [`pm.collectionVariables.set('dist_${sid}', '');`] : []),
    "if (pm.response.code === 200) {",
    "  var k = ((pm.response.json().extra_fields || {}).routing_info || {}).key || '';",
    `  var cur = pm.collectionVariables.get('dist_${sid}') || '';`,
    "  var set = cur ? cur.split(',') : [];",
    `  if (k && set.indexOf(k) < 0) { set.push(k); pm.collectionVariables.set('dist_${sid}', set.join(',')); }`,
    "}",
    `pm.test(${JSON.stringify(testname)}, function () {`,
    "  pm.expect(pm.response.code, 'status ' + pm.response.code + ' body ' + pm.response.text()).to.equal(200);",
    "});",
    "if (pm.response.code !== 200) { pm.execution.setNextRequest(cleanupReq); }",
  ];
}

// One sample of a provider-distribution probe: assert 200 and record which
// provider served into a scenario-scoped set.
function distSampleProviderTest(testname, sid, cleanupName, reset) {
  return [
    `var cleanupReq = ${JSON.stringify(cleanupName)};`,
    ...(reset ? [`pm.collectionVariables.set('pdist_${sid}', '');`] : []),
    "if (pm.response.code === 200) {",
    "  var p = ((pm.response.json().extra_fields || {}).routing_info || {}).provider || '';",
    `  var cur = pm.collectionVariables.get('pdist_${sid}') || '';`,
    "  var set = cur ? cur.split(',') : [];",
    `  if (p && set.indexOf(p) < 0) { set.push(p); pm.collectionVariables.set('pdist_${sid}', set.join(',')); }`,
    "}",
    `pm.test(${JSON.stringify(testname)}, function () {`,
    "  pm.expect(pm.response.code, 'status ' + pm.response.code + ' body ' + pm.response.text()).to.equal(200);",
    "});",
    "if (pm.response.code !== 200) { pm.execution.setNextRequest(cleanupReq); }",
  ];
}

// Assert every expected key was observed across the distribution samples.
// Assert the observed key set against the step's expectations:
//   expectKeyIds  — each of these keys must have served at least once
//   expectOnly    — every observed key must be one of these
//   expectNever   — none of these keys may have served
function distAssertLines(sid, step) {
  const arr = (ids) => "[" + (ids || []).map((kid) => jsKeyName(sid, kid)).join(", ") + "]";
  const lines = [`var seen = (pm.collectionVariables.get('dist_${sid}') || '').split(',').filter(Boolean);`];
  if (step.expectKeyIds) {
    lines.push(`${"var"} mustServe = ${arr(step.expectKeyIds)};`);
    lines.push("mustServe.forEach(function (e) { if (seen.indexOf(e) < 0) throw new Error('key ' + e + ' never served; observed ' + JSON.stringify(seen)); });");
  }
  if (step.expectOnly) {
    lines.push(`var only = ${arr(step.expectOnly)};`);
    lines.push("if (seen.length === 0) throw new Error('no key observed across samples');");
    lines.push("seen.forEach(function (e) { if (only.indexOf(e) < 0) throw new Error('key ' + e + ' served but not in expectOnly ' + JSON.stringify(only)); });");
  }
  if (step.expectNever) {
    lines.push(`var never = ${arr(step.expectNever)};`);
    lines.push("seen.forEach(function (e) { if (never.indexOf(e) >= 0) throw new Error('key ' + e + ' served but was expectNever; observed ' + JSON.stringify(seen)); });");
  }
  return lines;
}

// Capture the created VK's value+id into scenario-scoped collection vars.
function captureVkTest(testname, sid, cleanupName) {
  return [
    `var cleanupReq = ${JSON.stringify(cleanupName)};`,
    "var ok = pm.response.code === 200 || pm.response.code === 201;",
    `pm.test(${JSON.stringify(testname)}, function () {`,
    "  pm.expect([200, 201], 'status ' + pm.response.code + ' body ' + pm.response.text()).to.include(pm.response.code);",
    "});",
    "if (ok) {",
    "  var vk = (pm.response.json() || {}).virtual_key || {};",
    `  pm.collectionVariables.set('vkval_${sid}', vk.value || '');`,
    `  pm.collectionVariables.set('vkid_${sid}', vk.id || '');`,
    // Each provider config's id by provider name, so an update can edit a config in place.
    "  var pcIds = {};",
    "  (vk.provider_configs || []).forEach(function (pc) { pcIds[pc.provider] = pc.id; });",
    `  pm.collectionVariables.set('vkpc_${sid}', JSON.stringify(pcIds));`,
    "} else { pm.execution.setNextRequest(cleanupReq); }",
  ];
}

// The body of a PUT /api/config: the saved client_config the read right before it stored, with
// compat's fields from compat (snake_case, e.g. { convert_decision_to_responses: true }) set over
// it; compat null (the cleanup) sets convert_decision_to_responses back to the value the
// scenario's first read saw. Only that flag changes, so a setting saved meanwhile is sent back as
// saved. The stored config is used once: without it (its read failed or never ran), or for the
// cleanup without the original flag, the request is skipped, so the config is never replaced
// with a guess or a stale copy. A saved log_retention_days below 1, which PUT refuses, goes out as
// 30, as the runner's own restore does.
function compatConfigPrerequest(sid, compat) {
  return [
    `var stored = pm.collectionVariables.get('cccur_${sid}');`,
    `var flag = ${compat ? "'unused'" : `pm.collectionVariables.get('ccflag_${sid}')`};`,
    `pm.collectionVariables.unset('cccur_${sid}');`,
    "if (!stored || !flag) {",
    "  pm.execution.skipRequest();",
    "} else {",
    "  var cc = JSON.parse(stored);",
    `  cc.compat = Object.assign({}, cc.compat || {}, ${compat ? JSON.stringify(compat) : "{ convert_decision_to_responses: JSON.parse(flag) }"});`,
    "  if (!(cc.log_retention_days >= 1)) { cc.log_retention_days = 30; }",
    "  pm.request.body.update(JSON.stringify({ client_config: cc }));",
    "}",
  ];
}

// A GET /api/config?from_db=true that stores the saved client_config for the PUT right after it
// (cccur_<sid>); the scenario's first one also keeps the original convert_decision_to_responses
// (ccflag_<sid>) for the cleanup. A failed read, or a 200 without a client_config object (no saved
// row), fails the step and leaves no stored config, so the PUT after it is skipped; outside the
// cleanup it also jumps to the cleanup.
function readSavedConfigItem(id, name, sid, { first, cleanupName }) {
  return item(id, name,
    request("GET", url(["api", "config"], [{ key: "from_db", value: "true" }]), null),
    events(null, [
      `pm.test(${JSON.stringify(name)}, function () { pm.expect(pm.response.code, 'status ' + pm.response.code + ' body ' + pm.response.text()).to.equal(200); pm.expect((pm.response.json() || {}).client_config, 'client_config in the saved config').to.be.an('object'); });`,
      "var cc = pm.response.code === 200 ? (pm.response.json() || {}).client_config : null;",
      "if (cc) {",
      `  pm.collectionVariables.set('cccur_${sid}', JSON.stringify(cc));`,
      ...(first ? [`  pm.collectionVariables.set('ccflag_${sid}', JSON.stringify(!!(cc.compat && cc.compat.convert_decision_to_responses)));`] : []),
      "} else {",
      `  pm.collectionVariables.unset('cccur_${sid}');`,
      ...(cleanupName ? [`  pm.execution.setNextRequest(${JSON.stringify(cleanupName)});`] : []),
      "}",
    ]));
}

// The provider configs of a VK update, built at request time so each carries the id of the config it
// edits (captured at create; an undefined id is left out). Each config is an object literal inside
// the one JSON.stringify that builds the body, so its field order is fixed. weight undefined omits the
// field; weight null sends JSON null.
function vkUpdatePrerequest(sid, configs, jsNameOf) {
  const literals = configs.map((pc) => {
    const name = jsNameOf(pc.providerRef);
    const weight = pc.weight === undefined ? "" : `, weight: ${JSON.stringify(pc.weight)}`;
    // As in createVK: "*" stays literal, a logical key id becomes the run-scoped id.
    const keyIds = (pc.keyIds || ["*"]).map((kid) => (kid === "*" ? '"*"' : `pm.variables.replaceIn(${JSON.stringify(keyId(kid))})`));
    return `{ provider: ${name}, allowed_models: ${JSON.stringify(pc.allowedModels || ["*"])}, key_ids: [${keyIds.join(", ")}], id: pcIds[${name}] != null ? pcIds[${name}] : undefined${weight} }`;
  });
  return [
    `var pcIds = JSON.parse(pm.collectionVariables.get('vkpc_${sid}') || '{}');`,
    `pm.request.body.update(JSON.stringify({ provider_configs: [${literals.join(", ")}] }));`,
  ];
}

// Assert a VK read back from GET /api/governance/virtual-keys/{id} stores weight on provider's
// config (null: no weight stored).
function vkWeightAssertLines(step, jsNameOf) {
  return [
    "if (pm.response.code !== 200) { throw new Error('get vk status ' + pm.response.code + ' body ' + pm.response.text()); }",
    "var vk = (pm.response.json() || {}).virtual_key || {};",
    `var name = ${jsNameOf(step.providerRef)};`,
    "var pc = (vk.provider_configs || []).filter(function (c) { return c.provider === name; })[0];",
    "if (!pc) { throw new Error('no provider config for ' + name + ' in ' + JSON.stringify(vk.provider_configs)); }",
    `var want = ${JSON.stringify(step.expectWeight)};`,
    "var got = pc.weight === undefined ? null : pc.weight;",
    "if (got !== want) { throw new Error('stored weight=' + JSON.stringify(pc.weight) + ' expected ' + JSON.stringify(want)); }",
  ];
}

// --------------------------------------------------------------------------- //
// Step expansion
// --------------------------------------------------------------------------- //

function expandScenario(sc) {
  const sid = sc.id;
  const seg = providerSeg(sid);
  const cleanupProvider = `cleanup: delete provider [${sid}]`;
  const cleanupVk = `cleanup: delete vk [${sid}]`;
  // A failing step jumps to the FIRST cleanup item so the whole teardown runs in
  // order. When the scenario has a VK, that first item is the VK delete (the
  // provider delete follows it); jumping straight to the provider delete would
  // skip the VK and leak it.
  const hasVkScenario = sc.steps.some((s) => s.type === "createVK");
  const hasCompatScenario = sc.steps.some((s) => s.type === "setCompat");
  const routerRefs = sc.steps.filter((s) => s.type === "createRouter").map((s) => s.ref);
  const cleanupConfigRead = `cleanup: read the saved client config [${sid}]`;
  const cleanupConfig = `cleanup: restore client config [${sid}]`;
  const cleanupRouter = (ref) => `cleanup: delete router ${ref} [${sid}]`;
  // The config restore (its read, then the PUT) comes first in the cleanup when present, so a
  // failing step never leaves a global compat setting changed for the scenarios after it; then the
  // routers, which are global and would take the next scenarios' requests.
  const cleanupTarget = hasCompatScenario ? cleanupConfigRead : routerRefs.length ? cleanupRouter(routerRefs[0]) : hasVkScenario ? cleanupVk : cleanupProvider;
  // A scenario may stand up more than one provider (e.g. governance LB across
  // providers). ref "self" is the scenario's primary provider; any other ref
  // gets its own run-scoped name. All created providers are torn down.
  const segFor = (ref) => (!ref || ref === "self" ? seg : `${NAME_PREFIX}${sid}-${ref}-{{run_id}}`);
  // A model router's run-scoped id and name.
  const routerSeg = (ref) => `${NAME_PREFIX}${sid}-router-${ref}-{{run_id}}`;
  // Resolve each provider ref (kind-aware). A "custom" provider is run-namespaced
  // (parallel-safe); a "standard" provider uses the fixed base-type name (e.g.
  // "openai") — a GLOBAL singleton, so standard-provider scenarios are NOT
  // run-id-isolated: they assume a clean instance and must not run in parallel
  // shards touching the same standard provider.
  const providerByRef = {};
  for (const s of sc.steps) {
    if (s.type !== "addProvider") continue;
    const ref = s.ref || "self";
    const pt = s.providerType || DEFAULT_PROVIDER;
    const std = s.providerKind === "standard" || !!PROVIDERS[pt].standardOnly;
    providerByRef[ref] = {
      pt,
      std,
      env: PROVIDERS[pt].env,
      base: PROVIDERS[pt].base,
      name: std ? PROVIDERS[pt].base : segFor(ref),
      jsName: std ? JSON.stringify(PROVIDERS[pt].base) : jsSegFor(sid, ref),
    };
  }
  const providerRefs = Object.keys(providerByRef).length ? Object.keys(providerByRef) : ["self"];
  const nameOf = (ref) => (providerByRef[ref || "self"] || {}).name || segFor(ref);
  const jsNameOf = (ref) => (providerByRef[ref || "self"] || {}).jsName || jsSegFor(sid, ref);
  const items = [];
  let counter = 0;
  let ordinal = 0;
  let hasVk = false;
  let directKeys = false;
  let compatRead = false;
  const nextId = (tag) => `rt-${sid}-${String(++counter).padStart(2, "0")}-${tag}`;
  const uniq = (label) => `${String(++ordinal).padStart(2, "0")}. ${label} [${sid}]`;

  // Providers added since the last catalog wait. Before the next inference request, one polling
  // step per provider waits for the catalog to list its models: the list is non-empty (live
  // discovery landed) and holds every model its enabled keys name explicitly. Only that wait
  // polls; the routing requests after it are sent once.
  let catalogPending = [];
  const awaitCatalog = () => {
    for (const { ref, keys } of catalogPending) {
      const enabled = keys.filter((k) => k.enabled);
      if (enabled.length === 0) continue; // nothing to discover: no key can serve
      const models = [];
      for (const k of enabled) {
        for (const m of k.models) {
          if (m !== "*" && !k.blacklisted.includes(m) && !models.includes(m)) models.push(m);
        }
      }
      const name = uniq(`wait for the catalog to list ${ref === "self" ? "the provider" : ref}'s models`);
      // The endpoint hides deprecated models by default; a key can still name and serve one.
      const query = [{ key: "provider", value: nameOf(ref) }, { key: "limit", value: "1000" }, { key: "include_deprecated", value: "true" }];
      items.push(item(nextId("await-catalog"), name, request("GET", url(["api", "models"], query), null),
        events(pollPrerequest(0), pollTest(name, catalogReadyAssertLines(jsNameOf(ref), models), cleanupTarget))));
    }
    catalogPending = [];
  };
  const inferenceSteps = new Set(["route", "storageRoute", "keyDistribution", "providerDistribution"]);

  for (const step of sc.steps) {
    if (inferenceSteps.has(step.type) && catalogPending.length) awaitCatalog();
    switch (step.type) {
      case "addProvider": {
        const pseg = nameOf(step.ref);
        const prov = PROVIDERS[step.providerType || DEFAULT_PROVIDER];
        const plabel = step.ref && step.ref !== "self" ? ` (${step.ref})` : "";
        // Standard providers (fixed base-type name) carry no custom_provider_config —
        // the handler rejects a custom config on a standard provider name.
        const isStandard = step.providerKind === "standard" || !!prov.standardOnly;
        const body = { provider: pseg };
        if (!isStandard) {
          body.custom_provider_config = { base_provider_type: prov.base, is_key_less: false };
          // allowedRequests gates the custom provider's request types (allowed_requests); left out, it serves every type.
          if (step.allowedRequests) body.custom_provider_config.allowed_requests = step.allowedRequests;
        }
        const name = uniq("add provider" + plabel);
        items.push(item(nextId("add-provider"), name, request("POST", url(["api", "providers"]), body),
          events(null, mutationTest(name, [200, 201], cleanupTarget))));
        for (const k of step.keys || []) {
          const kname = uniq("add key " + k.id + plabel);
          items.push(item(nextId("add-key"), kname,
            request("POST", url(["api", "providers", pseg, "keys"]), keyBody(k, keyNameSeg(sid, k.id), prov)),
            events(null, mutationTest(kname, [200, 201], cleanupTarget))));
        }
        catalogPending.push({ ref: step.ref || "self", keys: step.keys || [] });
        break;
      }
      case "createVK": {
        hasVk = true;
        const pcs = (step.providerConfigs || []).map((pc) => {
          const cfg = {
            provider: nameOf(pc.providerRef),
            // "*" stays literal; a logical key id (e.g. "k1") is namespaced to the
            // run-scoped id the key was created with.
            key_ids: pc.keyIds.map((kid) => (kid === "*" ? "*" : keyId(kid))),
            allowed_models: [...pc.allowedModels],
            blacklisted_models: [...pc.blacklistedModels],
          };
          // weight:null → omit the field entirely (a VK with no weighted configs
          // is allow-list-only: governance gates providers but skips load balancing).
          if (pc.weight !== null) cfg.weight = pc.weight ?? 1;
          return cfg;
        });
        const body = { name: `catwiring-rtvk-${sid}-{{run_id}}`, is_active: true, provider_configs: pcs };
        const name = uniq("create vk");
        items.push(item(nextId("create-vk"), name, request("POST", url(["api", "governance", "virtual-keys"]), body),
          events(null, captureVkTest(name, sid, cleanupTarget))));
        break;
      }
      case "directKeys": {
        // Allows direct keys for the scenario; the generated teardown restores the client config.
        directKeys = true;
        items.push(...allowDirectKeysItems({ sid, prefix: "rtdk", nextId, readName: uniq("read the client config"), writeName: uniq("allow direct keys"), cleanupTarget }));
        break;
      }
      case "route": {
        const name = uniq(step.label);
        const headers = step.useVk === false ? [] : [{ key: "x-bf-vk", value: `{{vkval_${sid}}}` }];
        // pinKey pins the request to one of the scenario's keys (x-bf-api-key-id), for a check that
        // needs a particular key rather than whichever the weighted pick lands on.
        if (step.pinKey) {
          headers.push({ key: "x-bf-api-key-id", value: keyId(step.pinKey) });
        }
        // headers adds the request's own, such as a credential the caller brings.
        for (const [key, value] of Object.entries(step.headers || {})) headers.push({ key, value });
        // bareModel routes without a provider prefix so an upstream routing
        // layer (governance LB) resolves the provider. routeRef targets a
        // specific provider in a multi-provider scenario (default: self).
        const model = step.bareModel ? step.model : `${nameOf(step.routeRef)}/${step.model}`;
        const body = step.endpoint === "typesafe-systemone"
          ? { model, ...SYSTEMONE_BODY }
          : DECISION_ENDPOINTS.has(step.endpoint)
            ? { model, ...DECISION_BODY }
            // content replaces the prompt with content parts, for a step whose request names media.
            : { model, messages: [{ role: "user", content: step.content || "Reply with the single word: ok." }], max_tokens: 5 };
        // Request-level fallbacks. The /v1 OpenAI-compatible endpoint takes the
        // string "provider/model" form (not the {provider,model} object form).
        if (step.fallbacks) {
          body.fallbacks = step.fallbacks.map((f) => `${nameOf(f.providerRef)}/${f.model}`);
        }
        // endpoint: "v1" (default) is /v1/chat/completions, "openai" the OpenAI drop-in route and
        // "anthropic" the Anthropic Messages route (same body: model, messages, max_tokens); a
        // decision endpoint answers on its DECISION_ROUTE_PATHS path.
        const path = DECISION_ENDPOINTS.has(step.endpoint) ? DECISION_ROUTE_PATHS[step.endpoint].slice(1).split("/") : {
          v1: ["v1", "chat", "completions"],
          openai: ["openai", "v1", "chat", "completions"],
          anthropic: ["anthropic", "v1", "messages"],
        }[step.endpoint || "v1"];
        // requestId sends a known x-request-id, kept as reqid_<sid>, so later steps can read this
        // request's own log row (its id) and its fallback attempts' rows (their parent_request_id).
        const pre = step.requestId ? [
          `var rid = 'rw-${sid}-${String(ordinal).padStart(2, "0")}-' + pm.variables.get('run_id');`,
          `pm.collectionVariables.set('reqid_${sid}', rid);`,
          "pm.request.headers.upsert({ key: 'x-request-id', value: rid });",
        ] : null;
        items.push(item(nextId("route"), name, request("POST", url(path), body, headers),
          events(pre, singleTest(name, routeAssertLines(sid, step, jsNameOf), cleanupTarget))));
        break;
      }
      case "storageRoute": {
        // A file content read naming a caller-chosen storage location (fileId, an s3:// or gs:// URI)
        // on this scenario's provider: which keys may sign it is the key eligibility under test.
        const name = uniq(step.label);
        const headers = step.useVk === false ? [] : [{ key: "x-bf-vk", value: `{{vkval_${sid}}}` }];
        if (step.pinKey) {
          headers.push({ key: "x-bf-api-key-id", value: keyId(step.pinKey) });
        }
        const query = [{ key: "provider", value: nameOf(step.routeRef) }];
        // Run variables ({{name}}) stay unencoded so newman substitutes them; bucket names are URL-safe.
        const fileId = encodeURIComponent(step.fileId).replace(/%7B%7B(\w+)%7D%7D/g, "{{$1}}");
        items.push(item(nextId("storage-route"), name,
          request("GET", url(["v1", "files", fileId, "content"], query), null, headers),
          events(null, singleTest(name, routeAssertLines(sid, step, jsNameOf), cleanupTarget))));
        break;
      }
      case "updateKey": {
        // A key PUT is a full-field replace, so the whole intended key is sent.
        const ref = step.ref || "self";
        const name = uniq(step.label);
        const prov = PROVIDERS[providerByRef[ref].pt];
        items.push(item(nextId("update-key"), name,
          request("PUT", url(["api", "providers", nameOf(ref), "keys", keyId(step.key.id)]), keyBody(step.key, keyNameSeg(sid, step.key.id), prov)),
          events(null, mutationTest(name, [200], cleanupTarget))));
        break;
      }
      case "aliasPricing": {
        // The catalog's listing of an alias: /api/models/details prices the alias row from one key's
        // target. The price is kept as aliasprice_<sid>_<as>; with higherThan it must also be above a
        // price kept earlier.
        const name = uniq(step.label);
        const query = [{ key: "provider", value: nameOf(step.ref) }, { key: "limit", value: "1000" }];
        const lines = [
          "if (pm.response.code !== 200) { throw new Error('model details status ' + pm.response.code); }",
          `var alias = pm.variables.replaceIn(${JSON.stringify(step.alias)});`,
          `var providerName = ${jsNameOf(step.ref)};`,
          "var row = ((pm.response.json() || {}).models || []).filter(function (m) { return m.provider === providerName && m.name === alias; })[0];",
          "if (!row) { throw new Error('no details row for ' + alias); }",
          "if (typeof row.input_cost_per_token !== 'number') { throw new Error('the alias row carries no price: ' + JSON.stringify(row)); }",
          `pm.collectionVariables.set('aliasprice_${sid}_${step.as}', String(row.input_cost_per_token));`,
          ...(step.higherThan ? [
            `var earlier = parseFloat(pm.collectionVariables.get('aliasprice_${sid}_${step.higherThan}'));`,
            `if (!(row.input_cost_per_token > earlier)) { throw new Error('alias priced ' + row.input_cost_per_token + ', expected above the ${step.higherThan} price ' + earlier); }`,
          ] : []),
        ];
        items.push(item(nextId("alias-pricing"), name, request("GET", url(["api", "models", "details"], query), null),
          events(pollPrerequest(0), pollTest(name, lines, cleanupTarget))));
        break;
      }
      case "assertFallbackRow": {
        // The log row of one fallback attempt of the last requestId route: attempts after the
        // primary are logged under it as their parent_request_id.
        const name = uniq(step.label);
        const query = [{ key: "parent_request_id", value: `{{reqid_${sid}}}` }, { key: "limit", value: "10" }];
        const lines = [
          "if (pm.response.code !== 200) { throw new Error('logs status ' + pm.response.code); }",
          "var logs = (pm.response.json() || {}).logs || [];",
          `var providerName = ${jsNameOf(step.providerRef)};`,
          `var row = logs.filter(function (l) { return l.provider === providerName && l.fallback_index === ${step.fallbackIndex}; })[0];`,
          `if (!row) { throw new Error('no fallback attempt on ' + providerName + ' at index ${step.fallbackIndex} among ' + JSON.stringify(logs.map(function (l) { return [l.provider, l.fallback_index, l.status]; }))); }`,
          `if (row.status !== ${JSON.stringify(step.expectStatus)}) { throw new Error('fallback attempt status=' + row.status); }`,
          ...(step.model ? [`if (row.model !== ${JSON.stringify(step.model)}) { throw new Error('fallback attempt model=' + row.model); }`] : []),
        ];
        items.push(item(nextId("assert-fallback-row"), name, request("GET", url(["api", "logs"], query), null),
          events(pollPrerequest(step.waitSeconds), pollTest(name, lines, cleanupTarget))));
        break;
      }
      case "deleteProvider": {
        const name = uniq(step.label);
        items.push(item(nextId("delete-provider"), name, request("DELETE", url(["api", "providers", nameOf(step.ref)]), null),
          events(null, mutationTest(name, [200, 204], cleanupTarget))));
        // A deleted provider has no models left to wait for.
        catalogPending = catalogPending.filter((p) => p.ref !== step.ref);
        break;
      }
      case "updateVK": {
        const name = uniq(step.label);
        const req = request("PUT", url(["api", "governance", "virtual-keys", `{{vkid_${sid}}}`]), {});
        const status = step.expectStatus;
        const exec = [
          `var cleanupReq = ${JSON.stringify(cleanupTarget)};`,
          `pm.test(${JSON.stringify(name)}, function () {`,
          `  pm.expect(pm.response.code, 'status ' + pm.response.code + ' body ' + pm.response.text()).to.equal(${status});`,
          ...(step.expectErrorSubstr ? [`  pm.expect(pm.response.text()).to.include(${JSON.stringify(step.expectErrorSubstr)});`] : []),
          "});",
          `if (pm.response.code !== ${status}) { pm.execution.setNextRequest(cleanupReq); }`,
        ];
        items.push(item(nextId("update-vk"), name, req, events(vkUpdatePrerequest(sid, step.providerConfigs, jsNameOf), exec)));
        break;
      }
      case "assertVKWeight": {
        const name = uniq(step.label);
        items.push(item(nextId("get-vk"), name, request("GET", url(["api", "governance", "virtual-keys", `{{vkid_${sid}}}`]), null),
          events(null, singleTest(name, vkWeightAssertLines(step, jsNameOf), cleanupTarget))));
        break;
      }
      case "assertLog": {
        const name = uniq(step.label);
        // byVk:false reads the rows of providerRef (default: the scenario's own provider).
        const query = step.byVk === false
          ? [{ key: "providers", value: nameOf(step.providerRef) }, { key: "limit", value: "10" }]
          : [{ key: "virtual_key_ids", value: `{{vkid_${sid}}}` }, { key: "limit", value: "10" }];
        items.push(item(nextId("assert-log"), name, request("GET", url(["api", "logs"], query), null),
          events(pollPrerequest(step.waitSeconds), pollTest(name, logAssertLines(sid, step, jsNameOf), cleanupTarget))));
        break;
      }
      case "keyDistribution": {
        const n = step.n || 8;
        for (let i = 0; i < n; i++) {
          const sname = uniq(`sample ${i + 1}/${n} (${step.model})`);
          const body = {
            model: `${nameOf(step.routeRef)}/${step.model}`,
            messages: [{ role: "user", content: "Reply with the single word: ok." }],
            max_tokens: 5,
          };
          items.push(item(nextId("dist-sample"), sname, request("POST", url(["v1", "chat", "completions"]), body),
            events(null, distSampleTest(sname, sid, cleanupTarget, i === 0))));
        }
        const aname = uniq(step.label);
        const assertExec = [
          `var cleanupReq = ${JSON.stringify(cleanupTarget)};`,
          "var ok = true, errMsg = '';",
          "try {",
          ...distAssertLines(sid, step).map((l) => "  " + l),
          "} catch (e) { ok = false; errMsg = e.message; }",
          `pm.test(${JSON.stringify(aname)}, function () { if (!ok) throw new Error(errMsg); });`,
          "if (!ok) { pm.execution.setNextRequest(cleanupReq); }",
        ];
        items.push(item(nextId("dist-assert"), aname, request("GET", url(["health"]), null),
          events(null, assertExec)));
        break;
      }
      case "providerDistribution": {
        const n = step.n || 8;
        for (let i = 0; i < n; i++) {
          const sname = uniq(`sample ${i + 1}/${n} (${step.model})`);
          const headers = step.useVk === false ? [] : [{ key: "x-bf-vk", value: `{{vkval_${sid}}}` }];
          const body = {
            model: step.bareModel ? step.model : `${nameOf(step.routeRef)}/${step.model}`,
            messages: [{ role: "user", content: "Reply with the single word: ok." }],
            max_tokens: 5,
          };
          items.push(item(nextId("pdist-sample"), sname, request("POST", url(["v1", "chat", "completions"]), body, headers),
            events(null, distSampleProviderTest(sname, sid, cleanupTarget, i === 0))));
        }
        const aname = uniq(step.label);
        const only = (step.expectOnly || []).map((r) => jsNameOf(r));
        const never = (step.expectNever || []).map((r) => jsNameOf(r));
        const all = (step.expectAll || []).map((r) => jsNameOf(r));
        const exec = [
          `var cleanupReq = ${JSON.stringify(cleanupTarget)};`,
          "var ok = true, errMsg = '';",
          "try {",
          `  var seen = (pm.collectionVariables.get('pdist_${sid}') || '').split(',').filter(Boolean);`,
          `  var only = [${only.join(", ")}];`,
          `  var never = [${never.join(", ")}];`,
          `  var all = [${all.join(", ")}];`,
          "  if (seen.length === 0) throw new Error('no provider observed across samples');",
          "  seen.forEach(function (p) {",
          "    if (only.length && only.indexOf(p) < 0) throw new Error('provider ' + p + ' served but not in expectOnly ' + JSON.stringify(only));",
          "    if (never.indexOf(p) >= 0) throw new Error('provider ' + p + ' served but was expectNever; observed ' + JSON.stringify(seen));",
          "  });",
          "  all.forEach(function (p) { if (seen.indexOf(p) < 0) throw new Error('provider ' + p + ' expected to serve but did not; observed ' + JSON.stringify(seen)); });",
          "} catch (e) { ok = false; errMsg = e.message; }",
          `pm.test(${JSON.stringify(aname)}, function () { if (!ok) throw new Error(errMsg); });`,
          "if (!ok) { pm.execution.setNextRequest(cleanupReq); }",
        ];
        items.push(item(nextId("pdist-assert"), aname, request("GET", url(["health"]), null), events(null, exec)));
        break;
      }
      case "assertRoutingTrail": {
        // Step 1: poll the log list for the VK's most recent row and capture its id. With
        // fromRequest the row is the last requestId route's own, read by its id below.
        if (!step.fromRequest) {
          const capName = uniq("capture routing log id");
          const capQuery = [{ key: "virtual_key_ids", value: `{{vkid_${sid}}}` }, { key: "limit", value: "1" }];
          const capAssert = [
            "if (pm.response.code !== 200) { throw new Error('logs status ' + pm.response.code); }",
            "var logs = (pm.response.json() || {}).logs || [];",
            "if (!logs.length || !logs[0].id) { throw new Error('no log row yet'); }",
            `pm.collectionVariables.set('logid_${sid}', logs[0].id);`,
          ];
          items.push(item(nextId("capture-log"), capName, request("GET", url(["api", "logs"], capQuery), null),
            events(pollPrerequest(step.waitSeconds), pollTest(capName, capAssert, cleanupTarget))));
        }
        const logIdVar = step.fromRequest ? `reqid_${sid}` : `logid_${sid}`;
        // Step 2: fetch the log detail and assert the routing-engine decision trail.
        const trailName = uniq(step.label);
        const trailAssert = [
          "if (pm.response.code !== 200) { throw new Error('log detail status ' + pm.response.code); }",
          "var row = pm.response.json() || {};",
          "var trail = row.routing_engine_logs || '';",
          `var expected = ${JSON.stringify(step.expectSubstrings || [])}.map(function (s) { return pm.variables.replaceIn(s); });`,
          "expected.forEach(function (s) {",
          "  if (String(trail).indexOf(s) < 0) { throw new Error('routing_engine_logs missing ' + JSON.stringify(s) + '; got ' + JSON.stringify(trail)); }",
          "});",
          `var absent = ${JSON.stringify(step.expectAbsent || [])}.map(function (s) { return pm.variables.replaceIn(s); });`,
          "absent.forEach(function (s) {",
          "  if (String(trail).indexOf(s) >= 0) { throw new Error('routing_engine_logs should not contain ' + JSON.stringify(s) + '; got ' + JSON.stringify(trail)); }",
          "});",
        ];
        items.push(item(nextId("assert-trail"), trailName,
          request("GET", url(["api", "logs", `{{${logIdVar}}}`]), null),
          events(step.fromRequest ? pollPrerequest(step.waitSeconds) : null, pollTest(trailName, trailAssert, cleanupTarget))));
        break;
      }
      case "setCompat": {
        // A global compat plugin setting, changed through PUT /api/config (a full client_config
        // replace) so it takes effect without a header. Each setCompat first reads the saved
        // client_config and sends it back with only its own compat change; the first read also
        // keeps the original flag, which the cleanup puts back the same way.
        const rname = uniq(compatRead ? "read the saved client config" : "read the saved client config and its original compat flag");
        items.push(readSavedConfigItem(nextId("read-config"), rname, sid, { first: !compatRead, cleanupName: cleanupTarget }));
        compatRead = true;
        const name = uniq(step.label);
        items.push(item(nextId("set-compat"), name,
          request("PUT", url(["api", "config"]), {}),
          events(compatConfigPrerequest(sid, step.compat), mutationTest(name, [200], cleanupTarget))));
        break;
      }
      case "createRouter": {
        // A global conditional model router (POST /api/routing/model-routers) that takes the
        // requests whose model is step.model and sends them to one target: a provider of this
        // scenario, the request's model, and the key step.targetKey pins. Its priority is left to
        // the gateway, so it never collides with another global router.
        const name = uniq(step.label || `create router ${step.ref}`);
        const body = {
          id: routerSeg(step.ref),
          name: routerSeg(step.ref),
          mode: "conditional",
          targets: [{ provider: nameOf(step.targetRef), model: step.model, key_id: keyId(step.targetKey), weight: 1 }],
          routing: { enabled: true, scope: "global", cel_expression: `model == "${step.model}"` },
        };
        items.push(item(nextId("create-router"), name, request("POST", url(["api", "routing", "model-routers"]), body),
          events(null, mutationTest(name, [200, 201], cleanupTarget))));
        break;
      }
      case "setRouterEnabled": {
        const name = uniq(step.label || `turn router ${step.ref} ${step.enabled ? "on" : "off"}`);
        items.push(item(nextId("router-enabled"), name,
          request("PUT", url(["api", "routing", "model-routers", routerSeg(step.ref), "routing"]), { enabled: step.enabled }),
          events(null, mutationTest(name, [200], cleanupTarget))));
        break;
      }
      case "cleanup":
        break;
      default:
        throw new Error("unknown step type: " + step.type);
    }
  }

  const cleanupItems = [];
  if (hasCompatScenario) {
    // The restore must apply the saved config: unlike a resource delete, a 204 or 404 here would
    // leave the scenario's compat change in place for the scenarios after it.
    cleanupItems.push(readSavedConfigItem(`rt-${sid}-cleanup-read-config`, cleanupConfigRead, sid, { first: false, cleanupName: null }));
    cleanupItems.push(item(`rt-${sid}-cleanup-config`, cleanupConfig,
      request("PUT", url(["api", "config"]), {}),
      events(compatConfigPrerequest(sid, null), [
        `pm.test(${JSON.stringify(cleanupConfig)}, function () { pm.expect(pm.response.code, 'status ' + pm.response.code + ' body ' + pm.response.text()).to.equal(200); });`,
      ])));
  }
  for (const ref of routerRefs) {
    cleanupItems.push(item(`rt-${sid}-cleanup-router-${ref}`, cleanupRouter(ref),
      request("DELETE", url(["api", "routing", "model-routers", routerSeg(ref)]), null),
      events(null, cleanupTest(cleanupRouter(ref)))));
  }
  if (hasVk) {
    cleanupItems.push(item(`rt-${sid}-cleanup-vk`, cleanupVk,
      request("DELETE", url(["api", "governance", "virtual-keys", `{{vkid_${sid}}}`]), null),
      events(null, cleanupTest(cleanupVk))));
  }
  if (directKeys) {
    const name = `cleanup: restore the client config [${sid}]`;
    cleanupItems.push(restoreClientConfigItem({ sid, prefix: "rtdk", id: `rt-${sid}-cleanup-client-config`, name }));
  }
  // Delete every provider the scenario created (the primary plus any extra refs).
  // The primary keeps the canonical cleanup name so failing-step jumps still hit it.
  const refsToClean = providerRefs.length ? providerRefs : ["self"];
  for (const ref of refsToClean) {
    const cname = ref === "self" ? cleanupProvider : `cleanup: delete provider ${ref} [${sid}]`;
    cleanupItems.push(item(`rt-${sid}-cleanup-provider-${ref}`, cname,
      request("DELETE", url(["api", "providers", nameOf(ref)]), null),
      events(null, cleanupTest(cname))));
  }

  return {
    name: sc.title,
    description: sc.description,
    item: [...items, { name: "Cleanup", item: cleanupItems }],
    event: events(folderPrerequest([]), null),
  };
}

// One bare request of the decisions-openai-key-candidates scenario on every decision route. onOpenAI is
// the outcome on the OpenAI-format routes, elsewhere the one on the others: the key that serves it,
// "ambiguous" (400, several candidates) or "none" (400, no candidate can serve it).
function decisionKeyRoutes(request, elsewhere, onOpenAI, what) {
  const model = "catwiring-dok-{{run_id}}";
  const refused = { expectStatus: 400, expectCandidateRefs: ["self", "b"] };
  const outcomes = {
    ambiguous: { ...refused, expectErrorSubstr: `decision model ${model} is served by more than one provider (`, says: "refused with 400 naming both" },
    none: { ...refused, expectErrorSubstr: [`decision model ${model} is served only by providers that cannot serve this decision (`, "or their keys or allowed_requests block it"], says: "refused with 400, no candidate can serve it" },
    kd: { expectStatus: 200, expectProviderOneOf: ["self"], expectKeyId: "kd", expectIsFallback: false, says: "openai serves with kd" },
    kb: { expectStatus: 200, expectProviderOneOf: ["b"], expectKeyId: "kb", expectIsFallback: false, says: "B serves with kb" },
  };
  return Object.keys(DECISION_ROUTE_PATHS).map((endpoint) => {
    const { says, ...expected } = outcomes[OPENAI_DECISION_ENDPOINTS.includes(endpoint) ? onOpenAI : elsewhere];
    return { type: "route", endpoint, model, bareModel: true, ...request, ...expected, label: `${DECISION_ROUTE_PATHS[endpoint]}, ${what}: ${says}` };
  });
}

// --------------------------------------------------------------------------- //
// Scenarios — governance × model-catalog routing
// --------------------------------------------------------------------------- //

const SCENARIOS = [
  {
    id: "vk-allows-model",
    title: "VK allows model, key allows — request routes",
    description: "A VK whose allowed_models includes the request, over a key that allows it, routes successfully and records the key.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["*"] })] },
      { type: "createVK", providerConfigs: [vkProvider({ allowedModels: [MODEL_B] })] },
      { type: "route", model: MODEL_B, expectStatus: 200, expectKeyId: "k1", label: "allowed model routes (routing_info.key)" },
      { type: "assertLog", model: MODEL_B, expectStatus: "success", expectSelectedKeyId: "k1", expectVkPresent: true, waitSeconds: 2, label: "log records VK + selected key" },
      { type: "cleanup" },
    ],
  },
  {
    id: "vk-key-restriction",
    title: "VK key restriction pins routing to the allowed key",
    description: "A VK whose key_ids names only k1 routes through k1 even though k2 also serves the model; routing_info.key and the log's selected_key_name are k1.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["*"] }), key({ id: "k2", models: ["*"] })] },
      { type: "createVK", providerConfigs: [vkProvider({ keyIds: ["k1"], allowedModels: ["*"] })] },
      { type: "route", model: MODEL_B, expectStatus: 200, expectKeyId: "k1", label: "routes via the VK-permitted key (routing_info.key=k1)" },
      { type: "assertLog", model: MODEL_B, expectStatus: "success", expectSelectedKeyId: "k1", expectVkPresent: true, waitSeconds: 2, label: "log selected_key_name is k1" },
      { type: "cleanup" },
    ],
  },
  {
    id: "vk-disabled-key",
    title: "VK pinned to a disabled key is unroutable even with an enabled sibling",
    description: "The VK restricts to k1, which is disabled; k2 is enabled but VK-excluded, so key selection finds no usable key and rejects with 400.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["*"], enabled: false }), key({ id: "k2", models: ["*"] })] },
      { type: "createVK", providerConfigs: [vkProvider({ keyIds: ["k1"], allowedModels: ["*"] })] },
      { type: "route", model: MODEL_B, expectStatus: 400, expectErrorSubstr: "no keys found", label: "disabled+VK-restricted key yields no usable key (400)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "multi-key-distribution",
    title: "Both keys serve under weighted key selection",
    description: "Two enabled, equal-weight keys on one provider (no VK). Over a batch of requests, core's weighted key selection routes through both keys.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["*"], weight: 1 }), key({ id: "k2", models: ["*"], weight: 1 })] },
      { type: "keyDistribution", model: MODEL_B, n: 24, expectKeyIds: ["k1", "k2"], label: "both keys served across 24 samples" },
      { type: "cleanup" },
    ],
  },
  {
    id: "weightless-vk-allowlist-via-logs",
    title: "A weightless VK is an allow-list (no LB), confirmed by the routing log trail",
    description: "Two providers on a VK with NO weights: A's key serves gpt-4o-mini, B's serves only gpt-4o. Routing the bare gpt-4o-mini, governance filters by capability (excludes B) and — having no weighted configs — skips load balancing, routing to A. The routing_engine_logs record the allow-list decisions.",
    steps: [
      { type: "addProvider", ref: "self", providerType: "openai", keys: [key({ id: "ka", models: [MODEL_B] })] },
      { type: "addProvider", ref: "b", providerType: "openai", keys: [key({ id: "kb", models: [MODEL_A] })] },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "self", weight: null, allowedModels: ["*"] }), vkProvider({ providerRef: "b", weight: null, allowedModels: ["*"] })] },
      { type: "route", model: MODEL_B, bareModel: true, expectStatus: 200, expectProviderOneOf: ["self"], label: "bare model routes to the only capable provider (allow-list, no LB)" },
      { type: "assertRoutingTrail", expectSubstrings: ["excluded: model gpt-4o-mini is not permitted", "No weighted providers", "skipping load balancing"], waitSeconds: 2, label: "log trail shows allow-list filtering and LB skipped" },
      { type: "cleanup" },
    ],
  },
  {
    id: "governance-lb-distributes",
    title: "Governance load-balances a bare model across VK providers",
    description: "A VK with two weighted providers, routing a bare (un-prefixed) model, has governance pick one of them; the log detail's routing_engine_logs records the load-balancing decision.",
    steps: [
      { type: "addProvider", ref: "self", keys: [key({ id: "ka", models: ["*"], weight: 1 })] },
      { type: "addProvider", ref: "b", keys: [key({ id: "kb", models: ["*"], weight: 1 })] },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "self", allowedModels: ["*"] }), vkProvider({ providerRef: "b", allowedModels: ["*"] })] },
      { type: "route", model: MODEL_B, bareModel: true, expectStatus: 200, expectProviderOneOf: ["self", "b"], label: "bare model routes via a governance-selected provider" },
      { type: "assertRoutingTrail", expectSubstrings: ["Load balancing model", "Selected provider"], waitSeconds: 2, label: "log detail records the LB decision trail" },
      { type: "cleanup" },
    ],
  },
  {
    id: "reverse-alias-gate",
    title: "Routing the resolved model directly (not the alias) is rejected",
    description: "A key gates the alias name, not the resolved id. Routing the alias resolves and succeeds; routing the resolved model id directly fails the gate — alias targets are not auto-added to the key's Models.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["catwiring-alias-{{run_id}}"], aliases: { "catwiring-alias-{{run_id}}": MODEL_B } })] },
      { type: "route", model: "catwiring-alias-{{run_id}}", useVk: false, expectStatus: 200, expectResolvedModelId: MODEL_B, label: "alias routes (resolves to the model id)" },
      { type: "route", model: MODEL_B, useVk: false, expectStatus: 400, expectErrorSubstr: "no keys found that support model", label: "resolved id routed directly → 400 (not in Models)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "alias-collision-both-keys-serve",
    title: "An alias defined on two keys is served by both, each resolving its own target",
    description: "Two keys of a standard openai provider define the same alias, k1 to gpt-4o and k2 to gpt-4o-mini. Both keys pass the key gate for the alias, so a request pinned to either one is served by it, and each resolves the alias to its own target. The catalog's alias index, used for listing and pricing, takes the last enabled key instead: /api/models/details prices the alias at k2's gpt-4o-mini, and at k1's dearer gpt-4o once k2 is disabled. A standard provider is used because only datasheet providers carry prices. Serial-only (global standard provider).",
    steps: [
      { type: "addProvider", providerKind: "standard", providerType: "openai", keys: [
        key({ id: "k1", models: ["catwiring-dup-{{run_id}}"], aliases: { "catwiring-dup-{{run_id}}": MODEL_A } }),
        key({ id: "k2", models: ["catwiring-dup-{{run_id}}"], aliases: { "catwiring-dup-{{run_id}}": MODEL_B } }),
      ] },
      { type: "route", model: "catwiring-dup-{{run_id}}", useVk: false, pinKey: "k1", expectStatus: 200, expectKeyId: "k1", expectResolvedModelId: MODEL_A, label: "k1 serves the alias, resolving it to its own target (gpt-4o)" },
      { type: "route", model: "catwiring-dup-{{run_id}}", useVk: false, pinKey: "k2", expectStatus: 200, expectKeyId: "k2", expectResolvedModelId: MODEL_B, label: "k2 serves the alias, resolving it to its own target (gpt-4o-mini)" },
      { type: "aliasPricing", alias: "catwiring-dup-{{run_id}}", as: "both", label: "the catalog prices the alias from the last enabled key (k2)" },
      { type: "updateKey", key: key({ id: "k2", models: ["catwiring-dup-{{run_id}}"], aliases: { "catwiring-dup-{{run_id}}": MODEL_B }, enabled: false }), label: "disable k2" },
      { type: "aliasPricing", alias: "catwiring-dup-{{run_id}}", as: "k1only", higherThan: "both", label: "with k2 disabled the alias is priced from k1's dearer gpt-4o, so the price with both keys was k2's gpt-4o-mini" },
      { type: "cleanup" },
    ],
  },
  {
    id: "alias-case-insensitive-fallback",
    title: "A request resolves to an alias whose name differs only in case",
    description: "A key defines a mixed-case alias and gates the mixed-case name. Routing the lowercased form finds no exact-case alias but resolves through a case-insensitive fallback to the same target.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["CatWiring-CI-{{run_id}}"], aliases: { "CatWiring-CI-{{run_id}}": MODEL_B } })] },
      { type: "route", model: "catwiring-ci-{{run_id}}", useVk: false, expectStatus: 200, expectKeyId: "k1", expectResolvedModelId: MODEL_B, label: "lowercased request resolves via case-insensitive fallback" },
      { type: "cleanup" },
    ],
  },
  {
    id: "alias-routing-no-vk",
    title: "Alias resolves at routing with no governance",
    description: "Pure model-catalog case (no VK): a key alias routes an inference request to the underlying model; routing_info.resolved_key_alias records the resolution.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["catwiring-alias-{{run_id}}"], aliases: { "catwiring-alias-{{run_id}}": MODEL_B } })] },
      { type: "route", model: "catwiring-alias-{{run_id}}", useVk: false, expectStatus: 200, expectResolvedModelId: MODEL_B, label: "alias routes to underlying model (no VK)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "blacklist-gate-no-vk",
    title: "Key blacklist gates routing with no governance",
    description: "Pure model-catalog case (no VK): a key that allows all models but blacklists one rejects that model at key selection.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["*"], blacklisted: [MODEL_A] })] },
      { type: "route", model: MODEL_A, useVk: false, expectStatus: 400, expectErrorSubstr: "no keys found that support model", label: "blacklisted model rejected by key gate (400)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "disabled-key-gate-no-vk",
    title: "Disabled key makes a model unroutable with no governance",
    description: "Pure model-catalog case (no VK): the only key for a model is disabled, so key selection finds nothing.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["*"], enabled: false })] },
      { type: "route", model: MODEL_B, useVk: false, expectStatus: 400, expectErrorSubstr: "no keys found", label: "disabled key yields no route (400)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "route-azure",
    title: "Azure provider routes a deployment",
    description: "A standard azure provider (value + azure_key_config via env.) routes a model whose deployment matches the name. Serial-only (global standard provider).",
    steps: [
      { type: "addProvider", providerType: "azure", keys: [key({ id: "kaz", models: ["*"] })] },
      { type: "route", model: PROVIDERS.azure.model, useVk: false, expectStatus: 200, expectKeyId: "kaz", label: "azure routes its deployment (200)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "route-bedrock",
    title: "Bedrock routes Claude via a key alias to its inference profile",
    description: "A standard bedrock provider whose key aliases the common name claude-sonnet-4-5 to the cross-region inference-profile id. Routing the friendly name resolves to the wire id. Serial-only (global standard provider).",
    steps: [
      { type: "addProvider", providerType: "bedrock", keys: [key({ id: "kbr", models: ["*"] })] },
      { type: "route", model: PROVIDERS.bedrock.model, useVk: false, expectStatus: 200, expectKeyId: "kbr", expectResolvedModelId: "us.anthropic.claude-sonnet-4-5-20250929-v1:0", label: "bedrock alias resolves to inference profile (200)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "bedrock-storage-key-eligibility",
    title: "Bedrock storage locations: a virtual key may name only a bucket a key allows",
    description: "A virtual-key caller naming an s3:// location is served only by a key that allows it: a key whose batch_s3_config lists the bucket (and prefix), or one that sets allow_any_bucket. A key that lists no buckets and does not opt out is not eligible, so the caller gets 403 naming the bucket, batch_s3_config.buckets and allow_any_bucket before any AWS call. Pinned and unpinned reads both apply the rule; a key that lists other buckets refuses as before. A chat naming an s3:// image is narrowed to the eligible keys before the pick: with none it is refused before AWS, and with one, the unpinned request is served by that key. The key with no bucket list carries all the weight (1 against 0), so without narrowing the pick always draws it and signing refuses the listed bucket with 403; only narrowing leaves the listing key to serve it. Serial-only (global standard provider).",
    steps: [
      { type: "addProvider", providerType: "bedrock", keys: [
        // Weighted so the pick is fixed: without narrowing it always draws kopen; narrowed to klisted
        // alone, the zero-weight pool falls back to that one key.
        key({ id: "kopen", models: ["*"], weight: 1 }),
        key({ id: "klisted", models: ["*"], weight: 0, batchS3Config: { buckets: [{ bucket_name: BEDROCK_S3_MEDIA_BUCKET, prefix: "jobs/" }] } }),
      ] },
      { type: "createVK", providerConfigs: [vkProvider()] },
      { type: "storageRoute", fileId: `s3://${BEDROCK_S3_UNLISTED_BUCKET}/jobs/a.jsonl`, pinKey: "kopen", expectStatus: 403, expectErrorSubstr: "allow_any_bucket", label: "virtual key pinned to the key with no bucket list: unlisted bucket refused (403)" },
      { type: "storageRoute", fileId: `s3://${BEDROCK_S3_UNLISTED_BUCKET}/jobs/a.jsonl`, expectStatus: 403, expectErrorSubstr: "allow_any_bucket", label: "virtual key, no pin: no key allows the unlisted bucket (403)" },
      { type: "storageRoute", fileId: `s3://${BEDROCK_S3_UNLISTED_BUCKET}/jobs/a.jsonl`, pinKey: "klisted", expectStatus: 403, expectErrorSubstr: "batch_s3_config", label: "virtual key pinned to the listing key: unlisted bucket refused as before (403)" },
      { type: "storageRoute", fileId: `s3://${BEDROCK_S3_MEDIA_BUCKET}/private/a.jsonl`, pinKey: "klisted", expectStatus: 403, expectErrorSubstr: "batch_s3_config", label: "virtual key pinned to the listing key: listed bucket outside its prefix refused (403)" },
      // Nova reads s3:// media (schemas.BedrockModelSupportsS3Location), so these chats reach key selection.
      { type: "route", model: BEDROCK_S3_MEDIA_MODEL, content: s3Image(`s3://${BEDROCK_S3_MEDIA_BUCKET}/private/img.png`), expectStatus: 403, expectErrorSubstr: "allow_any_bucket", label: "virtual key, no pin: chat naming the listed bucket outside its prefix, no key allows it (403 before AWS)" },
      { type: "route", model: BEDROCK_S3_MEDIA_MODEL, content: s3Image(`s3://${BEDROCK_S3_MEDIA_BUCKET}/jobs/img.png`), expectServedBy: "klisted", label: "virtual key, no pin: chat naming the listed bucket is served by the listing key, never the heavier key with no bucket list (200)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "cross-provider-same-model-openai-azure",
    title: "Governance LBs one openai model across OpenAI and Azure",
    description: "OpenAI (custom) and Azure (standard) both serve gpt-4o-mini. A VK over both, routing the bare model, has governance distribute across them. Serial-only (Azure is a global standard provider).",
    steps: [
      { type: "addProvider", ref: "self", providerType: "openai", keys: [key({ id: "ko", models: ["*"], weight: 1 })] },
      { type: "addProvider", ref: "az", providerType: "azure", keys: [key({ id: "kaz", models: ["*"], weight: 1 })] },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "self", allowedModels: ["*"] }), vkProvider({ providerRef: "az", allowedModels: ["*"] })] },
      { type: "route", model: "gpt-4o-mini", bareModel: true, expectStatus: 200, expectProviderOneOf: ["self", "az"], label: "bare model routes via openai or azure (200)" },
      { type: "assertRoutingTrail", expectSubstrings: ["Load balancing model gpt-4o-mini", "Selected provider"], waitSeconds: 2, label: "log detail records openai/azure LB trail" },
      { type: "cleanup" },
    ],
  },
  {
    id: "route-anthropic",
    title: "Standard anthropic provider routes its model",
    description: "A standard anthropic provider (key via env.) routes a claude model. Serial-only (global standard provider).",
    steps: [
      { type: "addProvider", providerKind: "standard", providerType: "anthropic", keys: [key({ id: "ka", models: ["*"] })] },
      { type: "route", model: PROVIDERS.anthropic.model, useVk: false, expectStatus: 200, expectKeyId: "ka", label: "anthropic provider routes claude model (200)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "route-gemini",
    title: "Standard gemini provider routes its model",
    description: "A standard gemini provider (key via env.) routes a gemini model. Serial-only (global standard provider).",
    steps: [
      { type: "addProvider", providerKind: "standard", providerType: "gemini", keys: [key({ id: "kg", models: ["*"] })] },
      { type: "route", model: PROVIDERS.gemini.model, useVk: false, expectStatus: 200, expectKeyId: "kg", label: "gemini provider routes gemini model (200)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "vk-explicit-allowed-key-cant-serve",
    title: "VK explicit allowed-model the key can't serve → 400 (not 403)",
    description: "Unlike the wildcard case (which 403s via the catalog-aware check), an EXPLICIT allowed_models entry is string-matched by governance and passes; key selection then fails → 400 no keys. Pins the explicit-vs-wildcard split: explicit lists are string-matched by governance, wildcards go through the catalog-aware check.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: [MODEL_B] })] },
      { type: "createVK", providerConfigs: [vkProvider({ allowedModels: [MODEL_A] })] },
      { type: "route", model: MODEL_A, expectStatus: 400, expectErrorSubstr: "no keys found that support model", label: "explicit allowed model the key can't serve → 400" },
      { type: "cleanup" },
    ],
  },
  {
    id: "key-gate-beats-key-weight",
    title: "Within a provider, the capable key wins over a higher-weight incapable key",
    description: "Pure model-catalog/core (no VK): k1 weight 99 allows only gpt-4o; k2 weight 1 allows gpt-4o-mini. Routing gpt-4o-mini always uses k2 — key capability filters before weighting.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: [MODEL_A], weight: 99 }), key({ id: "k2", models: [MODEL_B], weight: 1 })] },
      { type: "keyDistribution", model: MODEL_B, n: 10, expectOnly: ["k2"], expectNever: ["k1"], label: "all requests use the capable 1%-weight key (k2)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "key-blacklist-intersection",
    title: "A model blacklisted on one key still routes via a sibling key",
    description: "Pure model-catalog/core (no VK): k1 allows all but blacklists gpt-4o-mini; k2 allows all. The model is blocked only on k1, so the provider still serves it via k2 (blacklist is per-key, not provider-wide unless all keys block).",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["*"], blacklisted: [MODEL_B] }), key({ id: "k2", models: ["*"] })] },
      { type: "keyDistribution", model: MODEL_B, n: 10, expectOnly: ["k2"], expectNever: ["k1"], label: "model routes via the non-blacklisting sibling (k2)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "lb-partial-exclusion-3-providers",
    title: "LB excludes only the incapable provider; the rest still split",
    description: "Three providers on a VK: A can't serve the model (key gate), B and C can. Routing the bare model, A is excluded and B/C both still serve over the batch.",
    steps: [
      { type: "addProvider", ref: "self", providerType: "openai", keys: [key({ id: "ka", models: [MODEL_A], weight: 1 })] },
      { type: "addProvider", ref: "b", providerType: "openai", keys: [key({ id: "kb", models: ["*"], weight: 1 })] },
      { type: "addProvider", ref: "c", providerType: "openai", keys: [key({ id: "kc", models: ["*"], weight: 1 })] },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "self", weight: 1, allowedModels: ["*"] }), vkProvider({ providerRef: "b", weight: 1, allowedModels: ["*"] }), vkProvider({ providerRef: "c", weight: 1, allowedModels: ["*"] })] },
      { type: "providerDistribution", model: MODEL_B, bareModel: true, n: 12, expectOnly: ["b", "c"], expectAll: ["b", "c"], expectNever: ["self"], label: "incapable provider excluded; B and C both serve" },
      { type: "cleanup" },
    ],
  },
  {
    id: "lb-skips-model-gated-provider",
    title: "LB skips a 99%-weight provider that can't serve the model (key gate)",
    description: "A is weighted 99% but its key only allows gpt-4o; B is weighted 1% and allows all. Routing the bare gpt-4o-mini, capability filtering excludes A entirely, so every request lands on B regardless of weight.",
    steps: [
      { type: "addProvider", ref: "self", providerType: "openai", keys: [key({ id: "ka", models: ["gpt-4o"], weight: 1 })] },
      { type: "addProvider", ref: "b", providerType: "openai", keys: [key({ id: "kb", models: ["*"], weight: 1 })] },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "self", weight: 99, allowedModels: ["*"] }), vkProvider({ providerRef: "b", weight: 1, allowedModels: ["*"] })] },
      { type: "providerDistribution", model: "gpt-4o-mini", bareModel: true, n: 10, expectOnly: ["b"], expectNever: ["self"], label: "all requests go to the 1% provider (99% provider can't serve the model)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "lb-skips-blacklisted-provider",
    title: "LB skips a 99%-weight provider that blacklists the model",
    description: "A (99%) allows all models but blacklists gpt-4o-mini on its key; B (1%) allows all. The blacklist removes A from the candidates, so every request lands on B.",
    steps: [
      { type: "addProvider", ref: "self", providerType: "openai", keys: [key({ id: "ka", models: ["*"], blacklisted: ["gpt-4o-mini"], weight: 1 })] },
      { type: "addProvider", ref: "b", providerType: "openai", keys: [key({ id: "kb", models: ["*"], weight: 1 })] },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "self", weight: 99, allowedModels: ["*"] }), vkProvider({ providerRef: "b", weight: 1, allowedModels: ["*"] })] },
      { type: "providerDistribution", model: "gpt-4o-mini", bareModel: true, n: 10, expectOnly: ["b"], expectNever: ["self"], label: "all requests go to the 1% provider (99% provider blacklists the model)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "lb-skips-disabled-key-provider",
    title: "LB skips a 99%-weight provider whose only key is disabled",
    description: "A (99%) has its only key disabled; B (1%) is enabled. With no usable key, A is excluded, so every request lands on B.",
    steps: [
      { type: "addProvider", ref: "self", providerType: "openai", keys: [key({ id: "ka", models: ["*"], enabled: false, weight: 1 })] },
      { type: "addProvider", ref: "b", providerType: "openai", keys: [key({ id: "kb", models: ["*"], weight: 1 })] },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "self", weight: 99, allowedModels: ["*"] }), vkProvider({ providerRef: "b", weight: 1, allowedModels: ["*"] })] },
      { type: "providerDistribution", model: "gpt-4o-mini", bareModel: true, n: 10, expectOnly: ["b"], expectNever: ["self"], label: "all requests go to the 1% provider (99% provider key disabled)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "cross-provider-allowlist",
    title: "VK provider allowlist blocks a different real provider",
    description: "A VK that lists only the openai provider routes openai, and governance refuses an explicit request to the anthropic provider with 403 provider_blocked.",
    steps: [
      { type: "addProvider", ref: "self", providerType: "openai", keys: [key({ id: "ko", models: ["*"] })] },
      { type: "addProvider", ref: "b", providerType: "anthropic", keys: [key({ id: "ka", models: ["*"] })] },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "self", allowedModels: ["*"] })] },
      { type: "route", routeRef: "self", model: PROVIDERS.openai.model, expectStatus: 200, expectKeyId: "ko", label: "VK-allowed provider routes (200)" },
      { type: "route", routeRef: "b", model: PROVIDERS.anthropic.model, expectStatus: 403, expectErrorType: "provider_blocked", expectErrorSubstr: "is not allowed", label: "VK-disallowed provider blocked (403 provider_blocked)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "cross-provider-same-model-lb",
    title: "Governance LBs one Claude model across Anthropic, Vertex, and Bedrock",
    description: "Anthropic (custom, native), Vertex (standard, native) and Bedrock (standard, via a key alias to its inference-profile id) all serve claude-sonnet-4-5. A VK over all three, routing the bare model, has governance distribute across the heterogeneous providers; the log detail records the LB trail. Serial-only (Vertex/Bedrock are global standard providers).",
    steps: [
      { type: "addProvider", ref: "self", providerType: "anthropic", keys: [key({ id: "kan", models: ["*"], weight: 1 })] },
      { type: "addProvider", ref: "vtx", providerType: "vertex", keys: [key({ id: "kvx", models: ["*"], weight: 1 })] },
      { type: "addProvider", ref: "bdr", providerType: "bedrock", keys: [key({ id: "kbd", models: ["*"], weight: 1 })] },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "self", allowedModels: ["*"] }), vkProvider({ providerRef: "vtx", allowedModels: ["*"] }), vkProvider({ providerRef: "bdr", allowedModels: ["*"] })] },
      { type: "route", model: "claude-sonnet-4-5", bareModel: true, expectStatus: 200, expectProviderOneOf: ["self", "vtx", "bdr"], label: "bare claude model routes via anthropic, vertex, or bedrock (200)" },
      { type: "assertRoutingTrail", expectSubstrings: ["Load balancing model claude-sonnet-4-5", "Selected provider"], waitSeconds: 2, label: "log detail records cross-provider LB trail" },
      { type: "cleanup" },
    ],
  },
  {
    id: "fallback-cross-provider",
    title: "A request fails over to a healthy provider via a request-level fallback",
    description: "The primary provider's key is invalid, so its attempt fails upstream; a request-level fallback to a second provider serving the same model succeeds. routing_info marks the fallback and records the original primary provider/model. The /v1 endpoint takes fallbacks in the string \"provider/model\" form.",
    steps: [
      { type: "addProvider", ref: "self", keys: [key({ id: "kbad", models: [MODEL_B], badKey: true })] },
      { type: "addProvider", ref: "b", keys: [key({ id: "kgood", models: [MODEL_B] })] },
      { type: "route", model: MODEL_B, routeRef: "self", useVk: false, fallbacks: [{ providerRef: "b", model: MODEL_B }], expectStatus: 200, expectProviderOneOf: ["b"], expectIsFallback: true, expectPrimaryProviderRef: "self", expectPrimaryModel: MODEL_B, label: "primary fails; request fallback serves (200, is_fallback)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "fallback-chain-first-healthy-wins",
    title: "Fallbacks are tried in order until one succeeds",
    description: "The primary and the first fallback both have invalid keys; the second fallback succeeds. routing_info reports the surviving provider and still names the original primary.",
    steps: [
      { type: "addProvider", ref: "self", keys: [key({ id: "kbad1", models: [MODEL_B], badKey: true })] },
      { type: "addProvider", ref: "b", keys: [key({ id: "kbad2", models: [MODEL_B], badKey: true })] },
      { type: "addProvider", ref: "c", keys: [key({ id: "kgood", models: [MODEL_B] })] },
      { type: "route", model: MODEL_B, routeRef: "self", useVk: false, fallbacks: [{ providerRef: "b", model: MODEL_B }, { providerRef: "c", model: MODEL_B }], expectStatus: 200, expectProviderOneOf: ["c"], expectIsFallback: true, expectPrimaryProviderRef: "self", expectPrimaryModel: MODEL_B, label: "chain falls through to the only healthy provider (200)" },
      // Every attempt of the chain is its own log row: the primary failed at fallback_index 0, B was
      // tried and failed at index 1, and C served at index 2.
      { type: "assertLog", byVk: false, providerRef: "self", model: MODEL_B, expectStatus: "error", expectFallbackIndex: 0, waitSeconds: 2, label: "log: the primary failed (fallback_index 0)" },
      { type: "assertLog", byVk: false, providerRef: "b", model: MODEL_B, expectStatus: "error", expectFallbackIndex: 1, waitSeconds: 0, label: "log: B was tried and failed (fallback_index 1)" },
      { type: "assertLog", byVk: false, providerRef: "c", model: MODEL_B, expectStatus: "success", expectFallbackIndex: 2, waitSeconds: 0, label: "log: C served (fallback_index 2)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "fallback-pruned-by-vk-allowlist",
    title: "A fallback to a provider off the VK allowlist is pruned, not tried",
    description: "Under a VK that permits only the primary provider, a request-level fallback to a healthy off-allowlist provider is pruned before the attempt loop. The primary's invalid key fails with a 401 and the pruned provider — which has a valid key and would otherwise return 200 — never rescues it, proving it was dropped.",
    steps: [
      { type: "addProvider", ref: "self", keys: [key({ id: "kbad", models: [MODEL_B], badKey: true })] },
      { type: "addProvider", ref: "b", keys: [key({ id: "kgood", models: [MODEL_B] })] },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "self", allowedModels: ["*"] })] },
      { type: "route", model: MODEL_B, routeRef: "self", fallbacks: [{ providerRef: "b", model: MODEL_B }], expectStatus: 401, expectErrorSubstr: "Incorrect API key", label: "off-allowlist fallback pruned; request fails on the primary (401)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "exhausted-fallback-headers",
    title: "An exhausted chain returns the primary's error and headers, on /v1 and /openai",
    description: "The primary is an OpenAI-backed provider asked for a model that does not exist; its fallback is an Anthropic-backed provider asked for another missing model. Both fail, so the caller gets OpenAI's 404, the routing-info provider header names the primary, and no anthropic-* header from the fallback leaks into the response. The fallback's own log row, under the request as its parent, shows it was tried. Run on /v1/chat/completions and on the /openai drop-in route.",
    steps: [
      { type: "addProvider", ref: "self", providerType: "openai", keys: [key({ id: "ko", models: ["*"] })] },
      { type: "addProvider", ref: "b", providerType: "anthropic", keys: [key({ id: "ka", models: ["*"] })] },
      { type: "route", model: "gpt-harness-missing-model", routeRef: "self", useVk: false, requestId: true, fallbacks: [{ providerRef: "b", model: "claude-harness-missing-model" }], expectStatus: 404, expectErrorSubstr: "gpt-harness-missing-model", expectHeaderProviderRef: "self", expectNoHeaderPrefix: "anthropic-", label: "/v1: both fail; OpenAI's 404 with the primary's headers and no anthropic-* header" },
      { type: "assertFallbackRow", providerRef: "b", fallbackIndex: 1, expectStatus: "error", model: "claude-harness-missing-model", waitSeconds: 2, label: "/v1: the Anthropic fallback was tried and failed (fallback_index 1)" },
      { type: "route", endpoint: "openai", model: "gpt-harness-missing-model", routeRef: "self", useVk: false, requestId: true, fallbacks: [{ providerRef: "b", model: "claude-harness-missing-model" }], expectStatus: 404, expectErrorSubstr: "gpt-harness-missing-model", expectHeaderProviderRef: "self", expectNoHeaderPrefix: "anthropic-", label: "/openai: both fail; OpenAI's 404 with the primary's headers and no anthropic-* header" },
      { type: "assertFallbackRow", providerRef: "b", fallbackIndex: 1, expectStatus: "error", model: "claude-harness-missing-model", waitSeconds: 2, label: "/openai: the Anthropic fallback was tried and failed (fallback_index 1)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "anthropic-route-catalog-candidates",
    title: "The /anthropic route resolves a model Anthropic does not serve through the catalog",
    description: "Two run-scoped OpenAI-backed providers serve a run-scoped alias of gpt-4o-mini; Anthropic does not. A bare request for the alias on /anthropic/v1/messages is resolved by the model catalog to one of the two, the trail lists exactly those two as the candidates (so Anthropic is not one), and the answer is Messages-shaped.",
    steps: [
      { type: "addProvider", ref: "self", providerType: "openai", keys: [key({ id: "ka", models: ["catwiring-mce04-{{run_id}}"], aliases: { "catwiring-mce04-{{run_id}}": MODEL_B } })] },
      { type: "addProvider", ref: "b", providerType: "openai", keys: [key({ id: "kb", models: ["catwiring-mce04-{{run_id}}"], aliases: { "catwiring-mce04-{{run_id}}": MODEL_B } })] },
      { type: "route", endpoint: "anthropic", model: "catwiring-mce04-{{run_id}}", bareModel: true, useVk: false, requestId: true, expectStatus: 200, expectProviderOneOf: ["self", "b"], label: "/anthropic resolves the alias to one of the two providers (Messages-shaped 200)" },
      { type: "assertRoutingTrail", fromRequest: true, expectSubstrings: ["[model-catalog]", "No provider specified for model catwiring-mce04-{{run_id}}, found 2 options in model catalog: [", "catwiring-rt-anthropic-route-catalog-candidates-{{run_id}}", "catwiring-rt-anthropic-route-catalog-candidates-b-{{run_id}}"], waitSeconds: 2, label: "trail: the catalog's candidates are exactly the two providers, not Anthropic" },
      { type: "cleanup" },
    ],
  },
  {
    id: "vk-auto-attached-fallback",
    title: "A VK with weighted providers auto-attaches the others as fallbacks",
    description: "A VK weights two providers that both serve the model; the dominant-weight provider's key is invalid. With no request-level fallbacks, governance auto-attaches the remaining weighted config as a fallback, so every request still lands on the healthy low-weight provider — whether it was the load-balanced primary or the fallback.",
    steps: [
      { type: "addProvider", ref: "self", keys: [key({ id: "kbad", models: [MODEL_B], badKey: true })] },
      { type: "addProvider", ref: "b", keys: [key({ id: "kgood", models: [MODEL_B] })] },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "self", weight: 100, allowedModels: ["*"] }), vkProvider({ providerRef: "b", weight: 1, allowedModels: ["*"] })] },
      { type: "providerDistribution", model: MODEL_B, bareModel: true, n: 6, expectOnly: ["b"], label: "every request lands on the healthy provider via the auto-attached fallback" },
      { type: "cleanup" },
    ],
  },
  {
    id: "standard-openai-route",
    title: "Standard (non-custom) openai provider routes",
    description: "A standard openai provider created via the API routes its model. The catalog is datasheet-backed (no live-cache wait). NOTE: standard providers are global singletons — this scenario is NOT run-id-isolated; run serially against a clean instance, not in parallel shards.",
    steps: [
      { type: "addProvider", providerKind: "standard", providerType: "openai", keys: [key({ id: "ko", models: ["gpt-4o-mini"] })] },
      { type: "route", model: "gpt-4o-mini", useVk: false, expectStatus: 200, expectKeyId: "ko", label: "standard openai routes its model (200)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "standard-openai-vk-gate",
    title: "Governance gates a standard provider",
    description: "A VK over a standard openai provider routes an allowed model, and governance refuses a disallowed one with 403 model_blocked. Serial-only (global provider).",
    steps: [
      { type: "addProvider", providerKind: "standard", providerType: "openai", keys: [key({ id: "ko", models: ["*"] })] },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "self", allowedModels: ["gpt-4o-mini"] })] },
      { type: "route", model: "gpt-4o-mini", expectStatus: 200, expectKeyId: "ko", label: "VK-allowed model routes on standard provider (200)" },
      { type: "assertLog", model: "gpt-4o-mini", expectStatus: "success", expectSelectedKeyId: "ko", expectVkPresent: true, waitSeconds: 2, label: "log records standard-provider route" },
      { type: "route", model: "gpt-4o", expectStatus: 403, expectErrorType: "model_blocked", expectErrorSubstr: "is not allowed", label: "VK-disallowed model refused (403 model_blocked)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "vk-allowed-models-exclude-provider",
    title: "A VK's allowed_models exclude a provider from the weighted pick",
    description: "Two equally weighted providers whose keys serve every model; the VK lets A serve only gpt-4o-mini and B only gpt-4o. A bare gpt-4o-mini goes to A every time, the trail names B as excluded because the model is not permitted, the pick runs over A alone, and no fallback is attached.",
    steps: [
      { type: "addProvider", ref: "self", providerType: "openai", keys: [key({ id: "ka", models: ["*"] })] },
      { type: "addProvider", ref: "b", providerType: "openai", keys: [key({ id: "kb", models: ["*"] })] },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "self", weight: 1, allowedModels: [MODEL_B] }), vkProvider({ providerRef: "b", weight: 1, allowedModels: [MODEL_A] })] },
      { type: "providerDistribution", model: MODEL_B, bareModel: true, n: 10, expectOnly: ["self"], expectNever: ["b"], label: "every request goes to A, the only provider the VK permits the model on" },
      { type: "assertRoutingTrail", expectSubstrings: ["Provider catwiring-rt-vk-allowed-models-exclude-provider-b-{{run_id}} excluded: model gpt-4o-mini is not permitted", "(from 1 weighted:"], expectAbsent: ["fallback providers"], waitSeconds: 2, label: "trail: B excluded by allowed_models, the pick over A alone, no fallbacks attached" },
      { type: "cleanup" },
    ],
  },
  {
    id: "named-provider-skips-load-balancing",
    title: "A provider-prefixed request skips the VK's load balancing, with or without the VK",
    description: "A VK weights A and B equally. A request naming B is served by B as the primary both with the VK and without it; governance logs that it skips load balancing because the provider is already set and attaches no fallbacks, and the model catalog writes nothing to the trail (stored entries read \"[<ts>] [<engine>] [<level>] - <message>\").",
    steps: [
      { type: "addProvider", ref: "self", providerType: "openai", keys: [key({ id: "ka", models: ["*"] })] },
      { type: "addProvider", ref: "b", providerType: "openai", keys: [key({ id: "kb", models: ["*"] })] },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "self", weight: 1 }), vkProvider({ providerRef: "b", weight: 1 })] },
      { type: "route", routeRef: "b", model: MODEL_B, requestId: true, expectStatus: 200, expectProviderOneOf: ["b"], expectIsFallback: false, label: "B/m with the VK is served by B" },
      { type: "assertRoutingTrail", fromRequest: true, expectSubstrings: ["Skipping load balancing for model gpt-4o-mini: provider catwiring-rt-named-provider-skips-load-balancing-b-{{run_id}} already set"], expectAbsent: ["fallback providers", "Selected provider", "[model-catalog]"], waitSeconds: 2, label: "trail (with the VK): governance skips load balancing, attaches nothing, and the catalog writes nothing" },
      { type: "route", routeRef: "b", model: MODEL_B, useVk: false, requestId: true, expectStatus: 200, expectProviderOneOf: ["b"], expectIsFallback: false, label: "B/m without a VK is served by B" },
      { type: "assertRoutingTrail", fromRequest: true, expectSubstrings: ["Skipping load balancing for model gpt-4o-mini: provider catwiring-rt-named-provider-skips-load-balancing-b-{{run_id}} already set"], expectAbsent: ["fallback providers", "Selected provider", "[model-catalog]"], waitSeconds: 2, label: "trail (without a VK): governance skips load balancing, attaches nothing, and the catalog writes nothing" },
      { type: "cleanup" },
    ],
  },
  {
    id: "vk-weight-update-validation",
    title: "Updating a VK provider weight: -1 is refused, 0, 0.5 and null are stored",
    description: "A VK created with weight 1 on its provider is updated through PUT /api/governance/virtual-keys/{id}: weight -1 is refused with 400 and leaves the stored weight at 1; weights 0, 0.5 and null are each accepted with 200 and read back as stored.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["*"] })] },
      { type: "createVK", providerConfigs: [vkProvider({ weight: 1 })] },
      { type: "updateVK", providerConfigs: [{ providerRef: "self", weight: -1 }], expectStatus: 400, expectErrorSubstr: "weight", label: "PUT weight -1 is refused (400)" },
      { type: "assertVKWeight", providerRef: "self", expectWeight: 1, label: "the refused update left the weight at 1" },
      { type: "updateVK", providerConfigs: [{ providerRef: "self", weight: 0 }], expectStatus: 200, label: "PUT weight 0 is accepted (200)" },
      { type: "assertVKWeight", providerRef: "self", expectWeight: 0, label: "weight 0 is stored" },
      { type: "updateVK", providerConfigs: [{ providerRef: "self", weight: 0.5 }], expectStatus: 200, label: "PUT weight 0.5 is accepted (200)" },
      { type: "assertVKWeight", providerRef: "self", expectWeight: 0.5, label: "weight 0.5 is stored" },
      { type: "updateVK", providerConfigs: [{ providerRef: "self", weight: null }], expectStatus: 200, label: "PUT weight null is accepted (200)" },
      { type: "assertVKWeight", providerRef: "self", expectWeight: null, label: "weight null is stored (no weight)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "vk-model-whitelist",
    title: "VK model whitelist blocks an unlisted model",
    description: "A model outside the VK's allowed_models is refused by governance with 403 model_blocked.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["*"] })] },
      { type: "createVK", providerConfigs: [vkProvider({ allowedModels: [MODEL_B] })] },
      { type: "route", model: MODEL_A, expectStatus: 403, expectErrorType: "model_blocked", expectErrorSubstr: "is not allowed", label: "unlisted model refused (403 model_blocked)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "vk-blacklist",
    title: "VK blacklist blocks a model",
    description: "A model in the VK's blacklisted_models is refused by governance with 403 model_blocked.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["*"] })] },
      { type: "createVK", providerConfigs: [vkProvider({ allowedModels: ["*"], blacklistedModels: [MODEL_A] })] },
      { type: "route", model: MODEL_A, expectStatus: 403, expectErrorType: "model_blocked", expectErrorSubstr: "is not allowed", label: "blacklisted model refused (403 model_blocked)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "vk-wildcard-caller-credential",
    title: "VK wildcard is not bounded by the key gate for a caller's own credential",
    description: "A VK allowed_models=[\"*\"] is matched against what the configured keys serve only when one of them serves the request. The provider's one key gates a single model; a request for another model is refused by governance on that key, and reaches the provider with a direct key or a Claude Code OAuth token. Both credentials are made up, so the provider's own 401 is the proof that the request reached it and nothing is billed. A model the VK blacklists stays refused whatever the credential.",
    steps: [
      { type: "addProvider", providerType: "anthropic", providerKind: "standard", keys: [key({ id: "k1", models: [CLAUDE_A] })] },
      { type: "createVK", providerConfigs: [vkProvider({ allowedModels: ["*"], blacklistedModels: ["claude-opus-5-5"] })] },
      { type: "directKeys" },
      { type: "route", model: CLAUDE_B, expectStatus: 403, expectErrorType: "model_blocked", expectErrorSubstr: `Model '${CLAUDE_B}' is not allowed for virtual key`, label: "/v1: on the configured key a model it does not gate is blocked (403)" },
      { type: "route", model: CLAUDE_B, headers: DIRECT_KEY, expectStatus: 401, expectErrorSubstr: "x-api-key", label: "/v1: with a direct key the same model reaches Anthropic (its 401)" },
      { type: "route", endpoint: "anthropic", model: CLAUDE_B, headers: DIRECT_KEY, expectStatus: 401, expectErrorSubstr: "x-api-key", label: "/anthropic: with a direct key the same model reaches Anthropic (its 401)" },
      { type: "route", endpoint: "anthropic", model: CLAUDE_B, bareModel: true, headers: DIRECT_KEY, expectStatus: 401, expectErrorSubstr: "x-api-key", label: "/anthropic: a direct key with a bare model the catalog cannot resolve goes to Anthropic (its 401)" },
      { type: "route", endpoint: "anthropic", model: CLAUDE_B, bareModel: true, headers: CLAUDE_CODE_OAUTH, expectStatus: 401, expectErrorSubstr: "OAuth access token is invalid", label: "/anthropic: a Claude Code OAuth token reaches Anthropic with a bare model (its 401)" },
      { type: "route", model: "claude-opus-5-5", headers: DIRECT_KEY, expectStatus: 403, expectErrorType: "model_blocked", expectErrorSubstr: "is not allowed", label: "/v1: a blacklisted model stays blocked with a direct key (403)" },
      { type: "route", endpoint: "anthropic", model: "claude-opus-5-5", headers: CLAUDE_CODE_OAUTH, expectStatus: 403, expectErrorSubstr: "Model 'claude-opus-5-5' is not allowed for virtual key", label: "/anthropic: a blacklisted model stays blocked with an OAuth token (403)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "vk-wildcard-bounded-by-key-gate",
    title: "VK wildcard is still bounded by the key gate",
    description: "Governance's model check is catalog-aware, so a VK allowed_models=[\"*\"] does not widen past what the key actually gates; a model outside the key's allow-list is blocked by governance.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: [MODEL_B] })] },
      { type: "createVK", providerConfigs: [vkProvider({ allowedModels: ["*"] })] },
      { type: "route", model: MODEL_A, expectStatus: 403, expectErrorType: "model_blocked", expectErrorSubstr: "Model 'gpt-4o' is not allowed for virtual key 'catwiring-rtvk-vk-wildcard-bounded-by-key-gate-{{run_id}}'", label: "wildcard VK still blocks a model the key does not gate (403, names the VK)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "catalog-gate-blocks-no-vk",
    title: "Catalog/key gate blocks a model with no VK (400)",
    description: "Without a virtual key, governance does not run; a model the key does not allow is rejected by core key selection.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: [MODEL_B] })] },
      { type: "route", model: MODEL_A, useVk: false, expectStatus: 400, expectErrorSubstr: "no keys found that support model", label: "key gate rejects unlisted model (400)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "alias-whitelisted-by-name",
    title: "Alias whitelisted by name resolves",
    description: "When the VK whitelists the alias name, the request routes and resolves to the underlying model id.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["catwiring-alias-{{run_id}}"], aliases: { "catwiring-alias-{{run_id}}": MODEL_B } })] },
      { type: "createVK", providerConfigs: [vkProvider({ allowedModels: ["catwiring-alias-{{run_id}}"] })] },
      { type: "route", model: "catwiring-alias-{{run_id}}", expectStatus: 200, expectResolvedModelId: MODEL_B, label: "alias routes, resolves to model id" },
      { type: "cleanup" },
    ],
  },
  {
    id: "alias-of-allowed-model",
    title: "Alias of an allowed model resolves",
    description: "The VK whitelists only the resolved model id and the request uses the alias name; every enabled key maps the alias to that allowed model, so governance accepts it (#8528).",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["catwiring-alias-{{run_id}}"], aliases: { "catwiring-alias-{{run_id}}": MODEL_B } })] },
      { type: "createVK", providerConfigs: [vkProvider({ allowedModels: [MODEL_B] })] },
      { type: "route", model: "catwiring-alias-{{run_id}}", expectStatus: 200, expectResolvedModelId: MODEL_B, label: "alias of allowed model routes, resolves to model id" },
      { type: "cleanup" },
    ],
  },
  {
    id: "alias-vs-whitelist",
    title: "Alias of an unlisted model is blocked",
    description: "The VK whitelists a different model than the alias resolves to; neither the alias name nor its target is in allowed_models, so governance refuses it with 403 model_blocked.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["catwiring-alias-{{run_id}}"], aliases: { "catwiring-alias-{{run_id}}": MODEL_B } })] },
      { type: "createVK", providerConfigs: [vkProvider({ allowedModels: [MODEL_A] })] },
      { type: "route", model: "catwiring-alias-{{run_id}}", expectStatus: 403, expectErrorType: "model_blocked", expectErrorSubstr: "is not allowed", label: "alias of unlisted model refused (403 model_blocked)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "vk-empty-configs",
    title: "VK with no provider configs blocks everything",
    description: "An empty provider_configs is deny-by-default: governance refuses the provider with 403 provider_blocked.",
    steps: [
      { type: "addProvider", keys: [key({ id: "k1", models: ["*"] })] },
      { type: "createVK", providerConfigs: [] },
      { type: "route", model: MODEL_B, expectStatus: 403, expectErrorType: "provider_blocked", expectErrorSubstr: "is not allowed", label: "deny-by-default refuses the request (403 provider_blocked)" },
      { type: "cleanup" },
    ],
  },
  {
    id: "decisions-ambiguous-bare-model",
    title: "A bare decision model that several providers serve is refused on /v1/decisions",
    description: "Two run-scoped OpenAI-backed providers map a run-scoped alias to gpt-6-luna. A bare /v1/decisions request for the alias is not sent to the alphabetically first one: it gets a 400 naming both candidates. /openai/v1/decisions and /typesafe/v1/systemone refuse it too, since neither candidate is the route's own provider. Named as provider/model, or allowed by a weightless virtual key to B only, the same model is served by B's key as the primary attempt. A global conditional router whose condition takes the bare model and whose target is B's key kb settles it on every decision route; turned off, the bare model is refused again (#10009).",
    steps: [
      { type: "addProvider", ref: "self", keys: [key({ id: "ka", models: ["catwiring-dam-{{run_id}}"], aliases: { "catwiring-dam-{{run_id}}": "gpt-6-luna" } })] },
      { type: "addProvider", ref: "b", keys: [key({ id: "kb", models: ["catwiring-dam-{{run_id}}"], aliases: { "catwiring-dam-{{run_id}}": "gpt-6-luna" } })] },
      { type: "route", endpoint: "decisions", model: "catwiring-dam-{{run_id}}", bareModel: true, useVk: false, expectStatus: 400, expectErrorSubstr: ["decision model catwiring-dam-{{run_id}} is served by more than one provider (", "send it as provider/model"], expectCandidateRefs: ["self", "b"], label: "/v1/decisions: the bare model is refused with 400 naming both candidates" },
      { type: "route", endpoint: "openai-decisions", model: "catwiring-dam-{{run_id}}", bareModel: true, useVk: false, expectStatus: 400, expectErrorSubstr: "decision model catwiring-dam-{{run_id}} is served by more than one provider (", expectCandidateRefs: ["self", "b"], label: "/openai/v1/decisions: refused too, openai is not a candidate" },
      { type: "route", endpoint: "typesafe-systemone", model: "catwiring-dam-{{run_id}}", bareModel: true, useVk: false, expectStatus: 400, expectErrorSubstr: "decision model catwiring-dam-{{run_id}} is served by more than one provider (", expectCandidateRefs: ["self", "b"], label: "/typesafe/v1/systemone: refused too in Typesafe's error shape, typesafe is not a candidate" },
      ...OPENAI_DECISION_ALIAS_ENDPOINTS.map((endpoint) => (
        { type: "route", endpoint, model: "catwiring-dam-{{run_id}}", bareModel: true, useVk: false, expectStatus: 400, expectErrorSubstr: "decision model catwiring-dam-{{run_id}} is served by more than one provider (", expectCandidateRefs: ["self", "b"], label: `${DECISION_ROUTE_PATHS[endpoint]}: refused too, the same OpenAI route` })),
      { type: "route", endpoint: "decisions", model: "catwiring-dam-{{run_id}}", routeRef: "b", useVk: false, expectStatus: 200, expectKeyId: "kb", expectIsFallback: false, label: "/v1/decisions: provider/model for B is served by B's key" },
      { type: "createVK", providerConfigs: [vkProvider({ providerRef: "b", weight: null })] },
      { type: "route", endpoint: "decisions", model: "catwiring-dam-{{run_id}}", bareModel: true, expectStatus: 200, expectProviderOneOf: ["b"], expectKeyId: "kb", expectIsFallback: false, label: "/v1/decisions: a weightless virtual key allowing only B leaves one candidate; B serves" },
      { type: "createRouter", ref: "r", model: "catwiring-dam-{{run_id}}", targetRef: "b", targetKey: "kb", label: "create a global conditional router that sends the bare model to B's key kb" },
      ...Object.keys(DECISION_ROUTE_PATHS).map((endpoint) => (
        { type: "route", endpoint, model: "catwiring-dam-{{run_id}}", bareModel: true, useVk: false, expectStatus: 200, expectProviderOneOf: ["b"], expectKeyId: "kb", expectIsFallback: false, label: `${DECISION_ROUTE_PATHS[endpoint]}: the router sets B, so the bare model is served by B's key kb` })),
      { type: "setRouterEnabled", ref: "r", enabled: false, label: "turn the router off" },
      ...Object.keys(DECISION_ROUTE_PATHS).map((endpoint) => (
        { type: "route", endpoint, model: "catwiring-dam-{{run_id}}", bareModel: true, useVk: false, expectStatus: 400, expectErrorSubstr: "decision model catwiring-dam-{{run_id}} is served by more than one provider (", expectCandidateRefs: ["self", "b"], label: `${DECISION_ROUTE_PATHS[endpoint]} with the router off: the bare model is refused with 400 naming both again` })),
      { type: "cleanup" },
    ],
  },
  {
    id: "decisions-gated-candidates",
    title: "A provider whose allowed_requests forbid decisions is not a bare decision model's candidate",
    description: "A and B serve a run-scoped alias of gpt-6-luna, and B's allowed_requests leave decisions out. The bare /v1/decisions request is not ambiguous: A, the one candidate that may serve decisions, answers. With A gated off decisions as well, the request is refused with a 400 that says every candidate forbids decisions (#10009).",
    steps: [
      { type: "addProvider", ref: "self", keys: [key({ id: "ka", models: ["catwiring-dgc-{{run_id}}"], aliases: { "catwiring-dgc-{{run_id}}": "gpt-6-luna" } })] },
      { type: "addProvider", ref: "b", allowedRequests: { list_models: true, decisions: false }, keys: [key({ id: "kb", models: ["catwiring-dgc-{{run_id}}"], aliases: { "catwiring-dgc-{{run_id}}": "gpt-6-luna" } })] },
      { type: "route", endpoint: "decisions", model: "catwiring-dgc-{{run_id}}", bareModel: true, useVk: false, expectStatus: 200, expectProviderOneOf: ["self"], expectKeyId: "ka", expectIsFallback: false, label: "/v1/decisions: the gated provider does not make the model ambiguous; A serves" },
      { type: "addProvider", ref: "c", allowedRequests: { list_models: true, decisions: false }, keys: [key({ id: "kc", models: ["catwiring-dgc2-{{run_id}}"], aliases: { "catwiring-dgc2-{{run_id}}": "gpt-6-luna" } })] },
      { type: "addProvider", ref: "d", allowedRequests: { list_models: true, decisions: false }, keys: [key({ id: "kd", models: ["catwiring-dgc2-{{run_id}}"], aliases: { "catwiring-dgc2-{{run_id}}": "gpt-6-luna" } })] },
      { type: "route", endpoint: "decisions", model: "catwiring-dgc2-{{run_id}}", bareModel: true, useVk: false, expectStatus: 400, expectErrorSubstr: ["decision model catwiring-dgc2-{{run_id}} is served only by providers that cannot serve this decision (", "): they do not support this model for decisions, or their keys or allowed_requests block it"], expectCandidateRefs: ["c", "d"], label: "/v1/decisions: every candidate gated off decisions is refused with 400" },
      { type: "cleanup" },
    ],
  },
  {
    id: "decisions-emulation-responses-only-candidate",
    title: "Under decision emulation a responses-only provider counts as a bare decision model's candidate",
    description: "A serves a run-scoped alias as gpt-6-luna and may serve decisions; B maps it to gpt-4o-mini and its allowed_requests allow responses but not decisions. Without decision emulation B cannot answer, so A serves the bare alias. With the x-bf-compat convert_decision_to_responses override core could answer it through B's Responses API, so B is a candidate too and the bare alias is refused with a 400 naming both (#10009).",
    steps: [
      { type: "addProvider", ref: "self", keys: [key({ id: "ka", models: ["catwiring-dem-{{run_id}}"], aliases: { "catwiring-dem-{{run_id}}": "gpt-6-luna" } })] },
      { type: "addProvider", ref: "b", allowedRequests: { list_models: true, decisions: false, responses: true }, keys: [key({ id: "kb", models: ["catwiring-dem-{{run_id}}"], aliases: { "catwiring-dem-{{run_id}}": "gpt-4o-mini" } })] },
      { type: "route", endpoint: "decisions", model: "catwiring-dem-{{run_id}}", bareModel: true, useVk: false, expectStatus: 200, expectProviderOneOf: ["self"], expectKeyId: "ka", expectIsFallback: false, label: "/v1/decisions without emulation: B cannot answer, A serves" },
      { type: "route", endpoint: "decisions", model: "catwiring-dem-{{run_id}}", bareModel: true, useVk: false, headers: { "x-bf-compat": '["convert_decision_to_responses"]' }, expectStatus: 400, expectErrorSubstr: "decision model catwiring-dem-{{run_id}} is served by more than one provider (", expectCandidateRefs: ["self", "b"], label: "/v1/decisions with the emulation override: B can answer through Responses, so the bare alias is ambiguous" },
      { type: "route", endpoint: "decisions", model: "catwiring-dem-{{run_id}}", bareModel: true, useVk: false, expectStatus: 200, expectProviderOneOf: ["self"], expectKeyId: "ka", expectIsFallback: false, label: "/v1/decisions without the override again: emulation is off for the next request, A serves" },
      { type: "cleanup" },
    ],
  },
  {
    id: "decisions-emulation-config-responses-only-candidate",
    title: "With decision emulation configured a responses-only provider counts as a bare decision model's candidate",
    description: "A serves a run-scoped alias as gpt-6-luna and may serve decisions; B maps it to gpt-4o-mini and its allowed_requests allow responses but not decisions; C maps it too but its allowed_requests allow neither decisions nor responses. With the compat setting convert_decision_to_responses off, A serves the bare alias on every decision route. Turned on through PUT /api/config, with no x-bf-compat header, B can answer through Responses, so the bare alias is refused with a 400 naming A and B, and not C, on every decision route. Turned off again, the next request leaves B out and A serves on each route. Each change sends the saved client config back with only that flag changed, and the cleanup puts the original flag back the same way (#10009).",
    steps: [
      { type: "addProvider", ref: "self", keys: [key({ id: "ka", models: ["catwiring-demc-{{run_id}}"], aliases: { "catwiring-demc-{{run_id}}": "gpt-6-luna" } })] },
      { type: "addProvider", ref: "b", allowedRequests: { list_models: true, decisions: false, responses: true }, keys: [key({ id: "kb", models: ["catwiring-demc-{{run_id}}"], aliases: { "catwiring-demc-{{run_id}}": "gpt-4o-mini" } })] },
      { type: "addProvider", ref: "c", allowedRequests: { list_models: true, decisions: false, responses: false }, keys: [key({ id: "kc", models: ["catwiring-demc-{{run_id}}"], aliases: { "catwiring-demc-{{run_id}}": "gpt-4o-mini" } })] },
      ...Object.keys(DECISION_ROUTE_PATHS).map((endpoint) => (
        { type: "route", endpoint, model: "catwiring-demc-{{run_id}}", bareModel: true, useVk: false, expectStatus: 200, expectProviderOneOf: ["self"], expectKeyId: "ka", expectIsFallback: false, label: `${DECISION_ROUTE_PATHS[endpoint]} with emulation off in config: B cannot answer, A serves` })),
      { type: "setCompat", compat: { convert_decision_to_responses: true }, label: "turn convert_decision_to_responses on through PUT /api/config" },
      ...Object.keys(DECISION_ROUTE_PATHS).map((endpoint) => (
        { type: "route", endpoint, model: "catwiring-demc-{{run_id}}", bareModel: true, useVk: false, expectStatus: 400, expectErrorSubstr: "decision model catwiring-demc-{{run_id}} is served by more than one provider (", expectCandidateRefs: ["self", "b"], label: `${DECISION_ROUTE_PATHS[endpoint]} with emulation on in config and no header: B can answer through Responses, so the bare alias is ambiguous; C, which forbids Responses, is not a candidate` })),
      { type: "setCompat", compat: { convert_decision_to_responses: false }, label: "turn convert_decision_to_responses off through PUT /api/config" },
      ...Object.keys(DECISION_ROUTE_PATHS).map((endpoint) => (
        { type: "route", endpoint, model: "catwiring-demc-{{run_id}}", bareModel: true, useVk: false, expectStatus: 200, expectProviderOneOf: ["self"], expectKeyId: "ka", expectIsFallback: false, label: `${DECISION_ROUTE_PATHS[endpoint]} with emulation off in config again: B is left out, A serves` })),
      { type: "cleanup" },
    ],
  },
  {
    id: "decisions-emulation-huggingface-operations",
    title: "Under decision emulation a Hugging Face provider needs both responses and chat_completion to be a candidate",
    description: "Hugging Face answers Responses by calling Chat Completions, so an emulated decision needs both operations there. A, an OpenAI-backed provider, serves two run-scoped aliases as gpt-4o-mini; every request turns emulation on with the x-bf-compat override. B, a Hugging Face-backed provider that allows responses but not chat_completion, lists the first alias: it cannot answer, so A serves the bare alias on every decision route. C, a Hugging Face-backed provider that allows both, lists the second: it can answer too, so the bare alias is refused with a 400 naming A and C on every route, since neither is a route's own provider. B and C name their model on a placeholder key and forbid list_models, so Hugging Face is never called.",
    steps: [
      { type: "addProvider", ref: "self", keys: [key({ id: "ka", models: ["catwiring-dhf-{{run_id}}", "catwiring-dhf2-{{run_id}}"], aliases: { "catwiring-dhf-{{run_id}}": MODEL_B, "catwiring-dhf2-{{run_id}}": MODEL_B } })] },
      { type: "addProvider", ref: "b", providerType: "huggingface", allowedRequests: { list_models: false, decisions: false, responses: true, chat_completion: false }, keys: [key({ id: "kb", badKey: true, models: ["catwiring-dhf-{{run_id}}"], aliases: { "catwiring-dhf-{{run_id}}": PROVIDERS.huggingface.model } })] },
      { type: "addProvider", ref: "c", providerType: "huggingface", allowedRequests: { list_models: false, decisions: false, responses: true, chat_completion: true }, keys: [key({ id: "kc", badKey: true, models: ["catwiring-dhf2-{{run_id}}"], aliases: { "catwiring-dhf2-{{run_id}}": PROVIDERS.huggingface.model } })] },
      ...Object.keys(DECISION_ROUTE_PATHS).map((endpoint) => (
        { type: "route", endpoint, model: "catwiring-dhf-{{run_id}}", bareModel: true, useVk: false, headers: { "x-bf-compat": '["convert_decision_to_responses"]' }, expectStatus: 200, expectProviderOneOf: ["self"], expectKeyId: "ka", expectIsFallback: false, label: `${DECISION_ROUTE_PATHS[endpoint]} with the emulation override: B forbids chat_completion, so it is not a candidate; A serves` })),
      ...Object.keys(DECISION_ROUTE_PATHS).map((endpoint) => (
        { type: "route", endpoint, model: "catwiring-dhf2-{{run_id}}", bareModel: true, useVk: false, headers: { "x-bf-compat": '["convert_decision_to_responses"]' }, expectStatus: 400, expectErrorSubstr: "decision model catwiring-dhf2-{{run_id}} is served by more than one provider (", expectCandidateRefs: ["self", "c"], label: `${DECISION_ROUTE_PATHS[endpoint]} with the emulation override: C allows both operations, so the bare alias is refused with 400 naming A and C` })),
      { type: "cleanup" },
    ],
  },
  {
    id: "decisions-no-endpoint-candidate",
    title: "A provider with no decisions endpoint is not a bare decision model's candidate",
    description: "A serves a run-scoped alias as gpt-6-luna; B, an Anthropic-backed provider that allows every request type, maps the same alias to a Claude model, and Anthropic has no decisions endpoint. Without decision emulation B cannot answer, so A serves the bare alias. With the x-bf-compat convert_decision_to_responses override core could answer it through B's Responses API, so B is a candidate too and the bare alias is refused with a 400 naming both (#10009).",
    steps: [
      { type: "addProvider", ref: "self", keys: [key({ id: "ka", models: ["catwiring-dne-{{run_id}}"], aliases: { "catwiring-dne-{{run_id}}": "gpt-6-luna" } })] },
      { type: "addProvider", ref: "b", providerType: "anthropic", keys: [key({ id: "kb", models: ["catwiring-dne-{{run_id}}"], aliases: { "catwiring-dne-{{run_id}}": PROVIDERS.anthropic.model } })] },
      { type: "route", endpoint: "decisions", model: "catwiring-dne-{{run_id}}", bareModel: true, useVk: false, expectStatus: 200, expectProviderOneOf: ["self"], expectKeyId: "ka", expectIsFallback: false, label: "/v1/decisions without emulation: B has no decisions endpoint, A serves" },
      { type: "route", endpoint: "decisions", model: "catwiring-dne-{{run_id}}", bareModel: true, useVk: false, headers: { "x-bf-compat": '["convert_decision_to_responses"]' }, expectStatus: 400, expectErrorSubstr: "decision model catwiring-dne-{{run_id}} is served by more than one provider (", expectCandidateRefs: ["self", "b"], label: "/v1/decisions with the emulation override: B can answer through Responses, so the bare alias is ambiguous" },
      { type: "cleanup" },
    ],
  },
  {
    id: "decisions-integration-route-provider",
    title: "/openai/v1/decisions serves a bare decision model by openai when openai is a candidate",
    description: "The standard openai provider and a run-scoped OpenAI-backed provider B both map a run-scoped alias to gpt-6-luna. On /openai/v1/decisions the route's own provider is a candidate, so openai serves the bare alias; on /v1/decisions, which names no provider, the same request is refused with a 400 naming both. Serial-only (global provider) (#10009).",
    steps: [
      { type: "addProvider", ref: "self", providerKind: "standard", providerType: "openai", keys: [key({ id: "ko", models: ["catwiring-dir-{{run_id}}"], aliases: { "catwiring-dir-{{run_id}}": "gpt-6-luna" } })] },
      { type: "addProvider", ref: "b", keys: [key({ id: "kb", models: ["catwiring-dir-{{run_id}}"], aliases: { "catwiring-dir-{{run_id}}": "gpt-6-luna" } })] },
      { type: "route", endpoint: "openai-decisions", model: "catwiring-dir-{{run_id}}", bareModel: true, useVk: false, expectStatus: 200, expectProviderOneOf: ["self"], expectKeyId: "ko", expectIsFallback: false, label: "/openai/v1/decisions: openai, the route's provider, serves the bare model as the primary attempt" },
      ...OPENAI_DECISION_ALIAS_ENDPOINTS.map((endpoint) => (
        { type: "route", endpoint, model: "catwiring-dir-{{run_id}}", bareModel: true, useVk: false, expectStatus: 200, expectProviderOneOf: ["self"], expectKeyId: "ko", expectIsFallback: false, label: `${DECISION_ROUTE_PATHS[endpoint]}: the same OpenAI route, so openai serves the bare model` })),
      { type: "route", endpoint: "decisions", model: "catwiring-dir-{{run_id}}", bareModel: true, useVk: false, expectStatus: 400, expectErrorSubstr: "decision model catwiring-dir-{{run_id}} is served by more than one provider (", expectCandidateRefs: ["self", "b"], label: "/v1/decisions: the same bare model is refused with 400 naming both" },
      { type: "cleanup" },
    ],
  },
  {
    id: "decisions-openai-key-candidates",
    title: "Only the keys a request may use decide whether openai is a bare decision model's candidate",
    description: "The standard openai provider maps a run-scoped alias to gpt-6-luna on key kd and to gpt-4o-mini, which openai does not serve on its decisions endpoint, on key kc; a run-scoped OpenAI-backed provider B maps it to gpt-6-luna on key kb and has a key kx for another model only. Every request runs on every decision route. While openai has a usable decision key and B is a candidate too, the OpenAI-format routes prefer openai and kd serves, while /v1/decisions and /typesafe/v1/systemone, whose own provider is not a candidate, refuse the bare alias with a 400 naming both: that is the case with no pin and with a weightless virtual key granting kd and kb. A pin or a virtual key that leaves one candidate decides it on every route, over the route's own provider: pinned to kd, openai serves; pinned to kb, or with a virtual key granting openai only kc, B does; with one granting openai only kd and B only kx, openai does. Pinned to kc, neither can and every route answers 400 saying so. kc has weight 0, so an unpinned request openai serves always uses kd. Serial-only (global provider).",
    steps: [
      { type: "addProvider", ref: "self", providerKind: "standard", providerType: "openai", keys: [
        // Weighted so an unpinned request openai serves always draws kd.
        key({ id: "kd", models: ["catwiring-dok-{{run_id}}"], aliases: { "catwiring-dok-{{run_id}}": "gpt-6-luna" }, weight: 1 }),
        key({ id: "kc", models: ["catwiring-dok-{{run_id}}"], aliases: { "catwiring-dok-{{run_id}}": MODEL_B }, weight: 0 }),
      ] },
      { type: "addProvider", ref: "b", keys: [
        key({ id: "kb", models: ["catwiring-dok-{{run_id}}"], aliases: { "catwiring-dok-{{run_id}}": "gpt-6-luna" } }),
        key({ id: "kx", models: [MODEL_B] }),
      ] },
      ...decisionKeyRoutes({ useVk: false }, "ambiguous", "kd", "no pin: openai's key kd can serve it"),
      ...decisionKeyRoutes({ useVk: false, pinKey: "kd" }, "kd", "kd", "pinned to openai's decision key"),
      ...decisionKeyRoutes({ useVk: false, pinKey: "kc" }, "none", "none", "pinned to openai's chat key"),
      ...decisionKeyRoutes({ useVk: false, pinKey: "kb" }, "kb", "kb", "pinned to B's key"),
      { type: "createVK", providerConfigs: [vkProvider({ keyIds: ["kc"], weight: null }), vkProvider({ providerRef: "b", weight: null })] },
      ...decisionKeyRoutes({}, "kb", "kb", "virtual key granting openai only its chat key"),
      { type: "updateVK", providerConfigs: [vkProvider({ keyIds: ["kd"], weight: null }), vkProvider({ providerRef: "b", keyIds: ["kx"], weight: null })], expectStatus: 200, label: "grant openai only its decision key and B only the key for another model" },
      ...decisionKeyRoutes({}, "kd", "kd", "virtual key ruling out B's key for the alias"),
      { type: "updateVK", providerConfigs: [vkProvider({ keyIds: ["kd"], weight: null }), vkProvider({ providerRef: "b", keyIds: ["kb"], weight: null })], expectStatus: 200, label: "grant each provider its decision key" },
      ...decisionKeyRoutes({}, "ambiguous", "kd", "virtual key granting both decision keys"),
      { type: "cleanup" },
    ],
  },
  {
    id: "decisions-blank-key-candidate",
    title: "A provider whose only key has a blank credential is not a bare decision model's candidate",
    description: "Two run-scoped OpenAI-backed providers map a run-scoped alias to gpt-6-luna, and B's only key has a whitespace-only value, which key selection skips. The bare alias is not ambiguous: A serves it on every decision route. Once B's key gets a usable value the same request is refused with a 400 naming both on every route, since neither is a route's own provider, and with the value blank again A serves (#10268).",
    steps: [
      { type: "addProvider", ref: "self", keys: [key({ id: "ka", models: ["catwiring-dbk-{{run_id}}"], aliases: { "catwiring-dbk-{{run_id}}": "gpt-6-luna" } })] },
      { type: "addProvider", ref: "b", keys: [key({ id: "kb", models: ["catwiring-dbk-{{run_id}}"], aliases: { "catwiring-dbk-{{run_id}}": "gpt-6-luna" }, blankValue: true })] },
      ...Object.keys(DECISION_ROUTE_PATHS).map((endpoint) => (
        { type: "route", endpoint, model: "catwiring-dbk-{{run_id}}", bareModel: true, useVk: false, expectStatus: 200, expectProviderOneOf: ["self"], expectKeyId: "ka", expectIsFallback: false, label: `${DECISION_ROUTE_PATHS[endpoint]} with B's key blank: B is not a candidate, A serves` })),
      { type: "updateKey", ref: "b", key: key({ id: "kb", models: ["catwiring-dbk-{{run_id}}"], aliases: { "catwiring-dbk-{{run_id}}": "gpt-6-luna" } }), label: "give B's key a usable value" },
      ...Object.keys(DECISION_ROUTE_PATHS).map((endpoint) => (
        { type: "route", endpoint, model: "catwiring-dbk-{{run_id}}", bareModel: true, useVk: false, expectStatus: 400, expectErrorSubstr: "decision model catwiring-dbk-{{run_id}} is served by more than one provider (", expectCandidateRefs: ["self", "b"], label: `${DECISION_ROUTE_PATHS[endpoint]} with B's key usable: refused with 400 naming both` })),
      { type: "updateKey", ref: "b", key: key({ id: "kb", models: ["catwiring-dbk-{{run_id}}"], aliases: { "catwiring-dbk-{{run_id}}": "gpt-6-luna" }, blankValue: true }), label: "blank B's key again" },
      ...Object.keys(DECISION_ROUTE_PATHS).map((endpoint) => (
        { type: "route", endpoint, model: "catwiring-dbk-{{run_id}}", bareModel: true, useVk: false, expectStatus: 200, expectProviderOneOf: ["self"], expectKeyId: "ka", expectIsFallback: false, label: `${DECISION_ROUTE_PATHS[endpoint]} with B's key blank again: A serves` })),
      { type: "cleanup" },
    ],
  },
  {
    id: "decisions-typesafe-route-provider",
    title: "/typesafe/v1/systemone serves a bare decision model by typesafe when typesafe is a candidate",
    description: "The standard typesafe provider maps a run-scoped alias to jev-1.13.0 and a run-scoped OpenAI-backed provider B maps it to gpt-6-luna. On /typesafe/v1/systemone the route's own provider is a candidate, so typesafe's key serves the bare alias as the primary attempt; on /v1/decisions, which names no provider, the same request is refused with a 400 naming both. Serial-only (global provider) (#10009).",
    steps: [
      { type: "addProvider", ref: "self", providerKind: "standard", providerType: "typesafe", keys: [key({ id: "kt", models: ["catwiring-dts-{{run_id}}"], aliases: { "catwiring-dts-{{run_id}}": "jev-1.13.0" } })] },
      { type: "addProvider", ref: "b", keys: [key({ id: "kb", models: ["catwiring-dts-{{run_id}}"], aliases: { "catwiring-dts-{{run_id}}": "gpt-6-luna" } })] },
      { type: "route", endpoint: "typesafe-systemone", model: "catwiring-dts-{{run_id}}", bareModel: true, useVk: false, expectStatus: 200, expectProviderOneOf: ["self"], expectKeyId: "kt", expectIsFallback: false, label: "/typesafe/v1/systemone: typesafe, the route's provider, serves the bare model" },
      { type: "route", endpoint: "decisions", model: "catwiring-dts-{{run_id}}", bareModel: true, useVk: false, expectStatus: 400, expectErrorSubstr: "decision model catwiring-dts-{{run_id}} is served by more than one provider (", expectCandidateRefs: ["self", "b"], label: "/v1/decisions: the same bare model is refused with 400 naming both" },
      { type: "cleanup" },
    ],
  },
  {
    id: "key-service-tier-auto",
    title: "Key service_tier enforced on request",
    description: "A key with service_tier 'auto' is accepted at creation and requests route through it successfully. The tier is enforced: even a caller that sends no tier gets auto applied. Red before fix: key creation accepts the field and routing returns 200; this case was untested.",
    steps: [
      { type: "addProvider", providerType: "openai", providerKind: "standard", keys: [key({ id: "k1", models: ["*"], serviceTier: "auto" })] },
      { type: "createVK", providerConfigs: [vkProvider()] },
      { type: "route", model: MODEL_B, expectStatus: 200, label: "request routes through key with service_tier=auto" },
      { type: "cleanup" },
    ],
  },
  {
    id: "alias-service-tier-override",
    title: "Alias service_tier overrides key tier",
    description: "A key carries service_tier 'auto'; one of its aliases sets service_tier 'default', which wins for requests using that alias. Both configurations are accepted at key creation and routes succeed. Red before fix: alias service_tier field was untested end-to-end.",
    steps: [
      {
        type: "addProvider",
        providerType: "openai",
        providerKind: "standard",
        keys: [key({
          id: "k1",
          models: ["catwiring-alias-{{run_id}}"],
          serviceTier: "auto",
          aliases: { "catwiring-alias-{{run_id}}": { model_id: MODEL_B, service_tier: "default" } },
        })],
      },
      { type: "createVK", providerConfigs: [vkProvider({ allowedModels: ["catwiring-alias-{{run_id}}"] })] },
      { type: "route", model: "catwiring-alias-{{run_id}}", expectStatus: 200, label: "alias service_tier=default overrides key service_tier=auto, request routes" },
      { type: "cleanup" },
    ],
  },
  {
    id: "key-service-tier-update-takes-effect",
    title: "Key service_tier update takes effect on next request",
    description: "A key created without a service_tier can be updated to add one; the update applies to the very next request with no restart. Red before fix: service_tier update on a live key was untested end-to-end.",
    steps: [
      { type: "addProvider", providerType: "openai", providerKind: "standard", keys: [key({ id: "k1", models: ["*"] })] },
      { type: "createVK", providerConfigs: [vkProvider()] },
      { type: "route", model: MODEL_B, expectStatus: 200, label: "initial request routes with no tier set" },
      { type: "updateKey", key: key({ id: "k1", models: ["*"], serviceTier: "auto" }), label: "update key to add service_tier=auto" },
      { type: "route", model: MODEL_B, expectStatus: 200, label: "next request routes after tier is set" },
      { type: "cleanup" },
    ],
  },
];

const collection = buildCollection({
  id: "bifrost-routing-wiring",
  name: "Bifrost Routing Wiring (Governance x Catalog)",
  description:
    "Governance × model-catalog routing wiring. Each scenario stands up an isolated, run-namespaced " +
    "custom provider backed by real OpenAI, gates it with keys and a virtual key, then drives inference " +
    "and asserts the route via extra_fields.routing_info (success), the error message (rejection), and " +
    "the stored log. Machine-generated by runners/build-routing-wiring.mjs — do not hand-edit.",
  expandedScenarios: SCENARIOS.map(expandScenario),
  extraVariables: [{ key: "bedrock_s3_media_bucket", value: "bifrost-routing-listed", type: "string" }],
  // OSS locks /api behind the setup token until an admin exists; the e2e profile sets one.
  setupToken: true,
});

writeCollection(resolveOutPath(DEFAULT_OUT), collection, SCENARIOS.map((s) => s.id));
