#!/usr/bin/env node
// Filters a Postman collection by provider, feature keyword(s), or "rerun failed"
// from a prior newman report. Writes the filtered collection to --out.
//
// Usage:
//   node filter-collection.mjs --source path.json --out /tmp/x.json --provider anthropic
//   node filter-collection.mjs --source path.json --out /tmp/x.json --feature "web search"
//   node filter-collection.mjs --source path.json --out /tmp/x.json --feature "cross-cut,structured output"   # multi-keyword AND
//
// Structural keyword: "cross-cut" matches by route shape (unified /v1/chat/completions
// with a provider/model body), not just by name substring. Lets the AND filter find
// every cross-cut row without renaming 100+ items to add a literal "Cross-cut:" prefix.
//   node filter-collection.mjs --source path.json --out /tmp/x.json --rerun-failed --report tmp/newman-report.json
//   node filter-collection.mjs --source path.json --out /tmp/x.json --provider openai --class reasoning --shard 2/4

import { readFileSync, writeFileSync, existsSync } from "node:fs";
import { readReport } from "./lib/read-report.mjs";
import { buildHaystack, declaredProviderOf, taggedProviderOf } from "./lib/haystack.mjs";
import { isExpectedStatus } from "./lib/expected-status.mjs";
import { walkRequests, buildProducerIndex, chainedDependencies, scriptDependencies } from "./lib/chained-vars.mjs";
import { retryableNames } from "./lib/rate-limit-retry.mjs";
import {
  DEFAULT_TARGET_SECONDS,
  MIN_COVERAGE,
  cellCost,
  coverage,
  loadTimings,
  sliceByCost,
  subshardCount,
} from "./lib/shard-cost.mjs";

const args = Object.fromEntries(
  process.argv.slice(2).reduce((acc, cur, i, arr) => {
    if (cur.startsWith("--")) {
      const key = cur.slice(2);
      const next = arr[i + 1];
      acc.push([key, next && !next.startsWith("--") ? next : "true"]);
    }
    return acc;
  }, [])
);

const SOURCE = args.source;
const OUT = args.out;
const PROVIDER = (args.provider || "").toLowerCase();
const FEATURE_PARTS = (args.feature || "").toLowerCase().split(",").map((s) => s.trim()).filter(Boolean);
// --feature-any is the OR-of-keywords counterpart of --feature (which ANDs). Item passes
// if it matches at least one keyword. Combines with --feature/--provider via AND.
const FEATURE_ANY_PARTS = (args["feature-any"] || "").toLowerCase().split(",").map((s) => s.trim()).filter(Boolean);
// --exclude-feature-any is the negation of --feature-any: an item matching ANY of these keywords
// is dropped. It exists because the harness defers some row groups (cache-parity) to a separate
// sequential pass, and the main pass needs to carve them out WITHOUT restating everything else as
// a positive keyword list - the collection holds plenty of rows (management APIs, auth matrix,
// ...) that match no modality keyword at all, so an "everything except X" expressed positively
// would silently drop them. Applied after the positive predicates, so it always wins.
const EXCLUDE_FEATURE_ANY_PARTS = (args["exclude-feature-any"] || "")
  .toLowerCase()
  .split(",")
  .map((s) => s.trim())
  .filter(Boolean);
// --folder is a pre-filter mirroring newman's own --folder flag, so a provider fork with zero
// items inside the target folder gets skipped cleanly (existing "no items - skipping" logic in
// the run-provider-harness-test Makefile target) instead of being forked and only then failing
// with newman's "Unable to find a folder or request" once it tries to apply --folder itself.
const FOLDER = (args.folder || "").toLowerCase();
// --only-serial / --exclude-serial split the run into the parallel sweep and a pass of its own for
// the [SERIAL] folders (see serialFolderKey). A [SERIAL] folder changes gateway-wide state, so the
// sweep excludes them and the harness runs them afterwards, alone against the gateway.
const ONLY_SERIAL = args["only-serial"] === "true";
const EXCLUDE_SERIAL = args["exclude-serial"] === "true";
// --class assigns every item to exactly ONE modality class (see CLASS_ORDER) and keeps only the
// requested one. It exists so a provider fork can be sharded further without any item running
// twice: --feature-any cannot do this job because the classes overlap heavily (a streaming vision
// tool call matches three of them), so an OR-based shard set would re-run that item once per shard
// while the rows matching no modality keyword at all would be dropped entirely. First-match-wins
// over a fixed priority order plus the "other" catch-all makes the shards a true partition, i.e.
// the union of every --class shard is exactly the unsharded set.
const CLASS = (args.class || "").toLowerCase();
// --shard <k>/<n> splits whatever the other predicates selected into n equal slices and keeps the
// k-th (1-based). It exists because --class alone cannot flatten the sweep's tail: the class
// partition is fixed at ten buckets, and the slow ones are slow per REQUEST (a reasoning row costs
// ~8s against a chat row's ~1s), so "reasoning" stays a ~20 minute serial run however many jobs are
// free beside it. Splitting is by position in the selected list rather than by name hash: position
// is stable for a given source collection and set of filters, which keeps the slices a partition,
// and the round-robin below spreads a contiguous block of expensive rows (the criss-cross grids are
// emitted in provider order) across every slice instead of dropping it whole into one.
//
// With --timings the split balances measured COST instead of row count (see lib/shard-cost.mjs).
// Position-based round-robin remains the fallback whenever no usable timing table is available, so
// the two paths differ in how good the balance is, never in which rows exist.
const SHARD = (args.shard || "").trim();
// --timings <path> supplies the measured per-request cost table that lib/shard-cost.mjs uses to
// size and fill shards. Deliberately explicit rather than defaulted to a well-known path: the
// slicing tests assert the exact round-robin output, and an implicit lookup would make them pass or
// fail on whether a previous sweep happened to leave a file in the working directory.
const TIMINGS = args.timings && args.timings !== "true" ? args.timings : "";
// --plan prints the sub-shard grid instead of writing a collection: one "<provider> <class> <n>"
// line per non-empty cell, which the Makefile's launch loop reads in place of the hand-written
// HARNESS_SUBSHARDS table. It lives here rather than in its own script because sizing a cell means
// selecting it first, and every predicate that does the selecting is already in this file.
const PLAN = args.plan === "true";
const PLAN_PROVIDERS = (args.providers || "").trim().split(/[\s,]+/).filter(Boolean);
const PLAN_CLASSES = (args.classes || "").trim().split(/[\s,]+/).filter(Boolean);
const PLAN_TARGET = Number(args.target) > 0 ? Number(args.target) : DEFAULT_TARGET_SECONDS;
let SHARD_INDEX = 0;
let SHARD_COUNT = 0;
if (SHARD && SHARD !== "true") {
  const m = SHARD.match(/^(\d+)\s*\/\s*(\d+)$/);
  if (!m) {
    console.error(`[filter-collection] --shard must look like "2/4", got "${SHARD}"`);
    process.exit(2);
  }
  SHARD_INDEX = Number(m[1]);
  SHARD_COUNT = Number(m[2]);
  if (SHARD_COUNT < 1 || SHARD_INDEX < 1 || SHARD_INDEX > SHARD_COUNT) {
    console.error(`[filter-collection] --shard "${SHARD}" is out of range: need 1 <= k <= n and n >= 1`);
    process.exit(2);
  }
}
const RERUN_FAILED = args["rerun-failed"] === "true";
const RERUN_RATE_LIMITED = args["rerun-rate-limited"] === "true";
const REPORT = args.report || "tmp/newman-report.json";
// --smoke is a curated selection: a manifest of request names that make up the
// smoke set. It exists because the rows a smoke run most needs - the generated
// cache-parity matrices - are emitted by augment-provider-harness.mjs and never
// appear in provider-harness.json, so they cannot be tagged in place the way
// [PREVIEW] / [SKIP] rows are. Matching by name against the augmented collection
// is the only mechanism that can reach them.
const SMOKE = args.smoke && args.smoke !== "true" ? args.smoke : "";

// --plan writes its grid to stdout, so it needs a source but no --out. Requiring one anyway would
// mean inventing a path for a file the planner never writes.
if (!SOURCE || (!OUT && !PLAN)) {
  console.error("[filter-collection] --source and --out are required");
  process.exit(2);
}
if (ONLY_SERIAL && EXCLUDE_SERIAL) {
  console.error("[filter-collection] --only-serial and --exclude-serial select nothing together");
  process.exit(2);
}
if (PLAN && (!PLAN_PROVIDERS.length || !PLAN_CLASSES.length)) {
  console.error("[filter-collection] --plan needs --providers and --classes");
  process.exit(2);
}
if (!PLAN && !PROVIDER && !FEATURE_PARTS.length && !FEATURE_ANY_PARTS.length && !EXCLUDE_FEATURE_ANY_PARTS.length && !FOLDER && !CLASS && !SHARD_COUNT && !RERUN_FAILED && !RERUN_RATE_LIMITED && !SMOKE && !ONLY_SERIAL && !EXCLUDE_SERIAL) {
  console.error(
    "[filter-collection] need at least one of: --provider, --feature, --feature-any, --exclude-feature-any, --folder, --class, --shard, --rerun-failed, --rerun-rate-limited, --smoke, --only-serial, --exclude-serial"
  );
  process.exit(2);
}

const PROVIDER_KEYWORDS = {
  openai: ["openai", "/openai", "gpt-", "o3", "o1"],
  anthropic: ["anthropic", "claude-"],
  bedrock: ["bedrock", "/bedrock"],
  bedrock_mantle: ["bedrock_mantle", "bedrock-mantle"],
  gemini: ["gemini", "/genai", "googlesearch"],
  vertex: ["vertex", "/genai/v1beta/models/{{vertexModel}}"],
  azure: ["azure", "deployments"],
  passthrough: ["_passthrough"],
  openrouter: ["openrouter"],
  xai: ["xai", "grok"],
  replicate: ["replicate", "/replicate", "flux", "black-forest-labs"],
  runware: ["runware", "runware/"],
  machgen: ["machgen", "machgen/"],
  alchemy: ["alchemy", "alchemy/"],
  typesafe: ["typesafe", "/typesafe", "jev-"],
  uncensoredlabs: ["uncensoredlabs", "uncensoredlabs/"],
  // Not a provider: MCP management rows (OAuth discovery, client registration) name no model, so no
  // provider fork selects them. PROVIDER=mcp runs them, together with FEATURE to narrow the set.
  mcp: ["mcp"],
};

// Haystack = item JSON + ancestor folder names. Folder names encode the harness
// taxonomy ("Structured Output cross-cut", "Vertex Features", ...) so PROVIDER and
// FEATURE filters need to see them, otherwise a row named "openai/gpt-4o-mini" inside
// folder "Structured Output cross-cut" is invisible to FEATURE="cross-cut".
// Strips long base64-alphabet runs (40+ chars) before matching - embedded media payloads
// (base64 images/PDFs/audio/video, e.g. in the Token Parity Matrix) are long enough that a
// short PROVIDER_KEYWORDS substring like "o1" or "gpt-" can appear in them by pure chance,
// causing an item to be spuriously claimed by the wrong provider partition. Real searchable
// text (model names, prompts, folder names) never runs 40+ contiguous base64-alphabet chars.
const stripBase64Blobs = (s) => s.replace(/[A-Za-z0-9+/]{40,}={0,2}/g, "");



// Structural keywords - matched against route shape, not name substring. Lets users
// say FEATURE="cross-cut,structured output" and have it work for every row routed via
// unified /v1/chat/completions with a provider/model prefix, regardless of how the
// row is named or which folder it lives in.
const STRUCTURAL_KEYWORDS = {
  "cross-cut": (item) => {
    const req = item.request || {};
    const url = (typeof req.url === "string" ? req.url : req.url?.raw) || "";
    const body = req.body?.raw || "";
    const isUnified = /\/v1\/chat\/completions(\?|$)/.test(url) &&
      !/\/(openai|anthropic|bedrock|genai|azure)\/v1/.test(url) &&
      !/_passthrough/.test(url);
    const hasProviderPrefix = /"model"\s*:\s*"(openai|anthropic|bedrock|gemini|vertex|azure)\//.test(body);
    return isUnified && hasProviderPrefix;
  },
  crosscut: (item) => STRUCTURAL_KEYWORDS["cross-cut"](item),
};

const FEATURE_ALIASES = {
  chat: ["chat", "messages", "responses"],
  streaming: ["streaming", "\"stream\": true", "streamgeneratecontent", "converse-stream", "alt=sse"],
  embeddings: ["embeddings", "embedding"],
  audio: ["audio", "speech", "transcription"],
  "image-gen": ["image-gen", "image generation", "image gen", "images/generations"],
  tools: ["tools", "\"tools\"", "tool use", "tool_choice", "function calling", "functiondeclarations", "function_calling"],
  vision: ["vision", "image_url", "\"type\":\"image\"", "\"type\": \"image\"", "inline_data", "filedata"],
  json: ["json_schema", "json object", "structured output", "responseschema", "response_schema", "responsemimetype", "response mime"],
  reasoning: ["reasoning", "thinking", "reasoning_effort", "budget_tokens", "thinkingbudget", "thinking_budget"],
  // Comparison matrices, not modalities. These match on generated folder names rather than body
  // fields because the rows are built programmatically and their request bodies look like any
  // other chat call - only the ancestor folder identifies them (buildHaystack folds ancestor
  // names in, which is what makes folder-name aliases work here).
  "token-parity": ["token parity"],
  "cache-parity": [
    "cache-anchor",
    "prompt-cache matrix",
    "prompt-cache parity",
    "prompt caching",
    "cache_control",
    "cachepoint",
    "cached_tokens",
  ],
};

// Priority order for --class. First match wins, so the order decides where an overlapping item
// lands: the narrow modalities come first (an audio or image-gen row is that row's whole point),
// then the content modalities, and the broad "chat" alias last because nearly every request in the
// collection contains "messages" or "responses" somewhere and would otherwise swallow the grid.
// Anything matching none of them falls to "other" - 108 rows today (management APIs, auth matrix,
// governance), which must still run somewhere or a sharded sweep would quietly test less than an
// unsharded one. Deliberately excludes the token-parity / cache-parity aliases: those are folder-
// name matchers for comparison matrices, not modalities, and cache-parity is already carved out
// into its own deferred sequential pass by --exclude-feature-any.
const CLASS_ORDER = [
  "audio",
  "image-gen",
  "embeddings",
  "vision",
  "reasoning",
  "json",
  "tools",
  "streaming",
  "chat",
];
const CLASS_OTHER = "other";
const ALL_CLASSES = [...CLASS_ORDER, CLASS_OTHER];

if (CLASS && !ALL_CLASSES.includes(CLASS)) {
  console.error(`[filter-collection] unknown --class "${CLASS}". Expected one of: ${ALL_CLASSES.join(", ")}`);
  process.exit(2);
}

// A folder whose name carries [SERIAL] runs whole, in collection order, inside ONE newman process.
// It is for cases that change gateway-wide state (a feature flag, a singleton config) around the
// request under test: setup, the request, cleanup. Nothing has to chain those steps through a
// variable, so producer expansion does not hold them together, and both sharding axes used to
// scatter them - the request ran in a fork that never did its setup while another fork's cleanup
// undid the setup under it. Two such folders in different forks do the same to each other, since
// the state they change is shared. So all of them go to one cell: class "other", slice 1, and a
// filter that selects any step selects the folder (see withWholeSerialFolders).
//
// This only orders the forks of one run. Two runs against the same gateway still overlap, which is
// why every run gets its own BASE_URL.
const SERIAL_TAG = "[serial]";
const serialFolderKey = (ancestorNames) => {
  const names = ancestorNames || [];
  const i = names.findIndex((name) => (name || "").toLowerCase().includes(SERIAL_TAG));
  return i === -1 ? "" : names.slice(0, i + 1).join(" > ");
};

// Resolved against the same haystack every other predicate uses, so folder names count. Returns
// exactly one class per item, which is what makes the shard set a partition rather than an overlap.
const classifyItem = (item, ancestorNames) => {
  if (serialFolderKey(ancestorNames)) return CLASS_OTHER;
  const haystack = buildHaystack(item, ancestorNames);
  for (const cls of CLASS_ORDER) {
    const aliases = FEATURE_ALIASES[cls] || [cls];
    if (aliases.some((alias) => haystack.includes(alias))) return cls;
  }
  return CLASS_OTHER;
};

// The `cls` override exists for --plan, which has to ask "which class would this row land in?" for
// every class in the roster rather than only for the one --class named. Defaulting to the global
// keeps every normal call site unchanged.
const itemMatchesClass = (item, ancestorNames, cls = CLASS) => {
  if (!cls) return true;
  return classifyItem(item, ancestorNames) === cls;
};

const matchesKeyword = (item, ancestorNames, haystack, keyword) => {
  const structural = STRUCTURAL_KEYWORDS[keyword];
  if (structural && (structural(item) || haystack.includes(keyword))) return true;
  const aliases = FEATURE_ALIASES[keyword] || [keyword];
  return aliases.some((alias) => haystack.includes(alias));
};

// sdkRouteProviderOf returns the provider a typed Interactions request on /genai, or a Responses
// request on the OpenAI SDK route, names through a "<provider>/" prefix on its body's model or
// agent, when the route's own family does not cover it. A typed Interactions request with no such
// prefix returns the route's family (an array), so the caller keeps it out of every other partition.
// Anything else returns undefined.
// Scoped to the rows this rule was written for: the typed Interactions route, and Interactions rows
// that reach Gemini through the OpenAI SDK's Responses route. Widening it re-partitions hundreds of
// rows that other folders already rely on.
const SDK_ROUTE_FAMILY = [
  [/\/genai\/v1(beta1?)?\/(projects\/[^/]+\/locations\/[^/]+\/)?interactions/, ["gemini", "vertex"], false],
  [/\/openai\/v1\/responses/, ["openai"], true],
];
// Extracts an explicit "<provider>/..." prefix from the top-level "model" (and optionally "agent")
// field of a JSON request body so nested fallback/prompt fields cannot override primary ownership.
// Sanitizes unquoted Postman {{var}} values before JSON.parse and falls back to regex extraction
// only when the body still cannot be parsed as JSON.
const topLevelModelProvider = (bodyRaw, allowAgent = false) => {
  if (!bodyRaw) return "";
  for (const candidate of [bodyRaw, bodyRaw.replace(/:\s*\{\{[^{}]+\}\}/g, ": 0")]) {
    try {
      const parsed = JSON.parse(candidate);
      if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
        const target =
          typeof parsed.model === "string"
            ? parsed.model
            : allowAgent && typeof parsed.agent === "string"
              ? parsed.agent
              : "";
        const slash = target.indexOf("/");
        if (slash > 0) return target.slice(0, slash).toLowerCase();
      }
      return "";
    } catch {
      // Try next candidate or regex fallback below.
    }
  }
  const re = allowAgent ? /"(?:model|agent)"\s*:\s*"([^"]+)"/i : /"model"\s*:\s*"([^"]+)"/i;
  const m = bodyRaw.match(re);
  if (!m) return "";
  const slash = m[1].indexOf("/");
  return slash > 0 ? m[1].slice(0, slash).toLowerCase() : "";
};

const sdkRouteProviderOf = (item, ancestorNames) => {
  const req = item.request || {};
  const url = (typeof req.url === "string" ? req.url : req.url?.raw) || "";
  const route = SDK_ROUTE_FAMILY.find(([re]) => re.test(url));
  if (!route) return undefined;
  if (route[2] && !(ancestorNames || []).some((n) => /interactions/i.test(n))) return undefined;
  const targetProvider = topLevelModelProvider(req.body?.raw || "", true);
  if (targetProvider && Object.hasOwn(PROVIDER_KEYWORDS, targetProvider) && !route[1].includes(targetProvider)) {
    return targetProvider;
  }
  // A typed Interactions row with no foreign prefix runs on the route's own family, whatever
  // provider a fallback or the case name mentions.
  return route[2] ? undefined : route[1];
};

// The `provider` override exists for --plan, which sizes every (provider, class) cell in one pass
// and so must evaluate this predicate once per provider in the roster. Defaulting to the global
// keeps every normal call site unchanged, and routing the collision rules through the parameter
// rather than the global is what keeps the planner's cells identical to the shards' own selection.
const itemMatchesProvider = (item, ancestorNames, provider = PROVIDER) => {
  if (!provider) return true;
  // A [PROVIDER:x] tag on the row or a folder decides outright, before any keyword can claim it.
  const tagged = taggedProviderOf(item, ancestorNames);
  if (tagged) return tagged === provider;
  // A request that names a known provider in a "provider" form field belongs to that provider
  // only. Its URL can match another provider's route keyword (an Azure upload posts to
  // /openai/v1/files), and that keyword must not pull it into the other partition.
  const declared = declaredProviderOf(item);
  if (declared && Object.hasOwn(PROVIDER_KEYWORDS, declared)) return declared === provider;
  // A request on a provider SDK route (/genai, /openai) whose body names its model or agent with
  // another provider's prefix runs on that provider: the route only picks the wire shape. The
  // route keyword must not pull it into the route's own partition, and the prefix decides.
  const routed = sdkRouteProviderOf(item, ancestorNames);
  if (typeof routed === "string") return routed === provider;
  if (routed && !routed.includes(provider)) return false;
  const keywords = PROVIDER_KEYWORDS[provider] || [provider];
  const haystack = buildHaystack(item, ancestorNames);
  const bodyRaw = item.request?.body?.raw || "";
  // Explicit "model": "uncensoredlabs/..." ownership must beat keyword-only folder/haystack
  // shortcuts (e.g. an UncensoredLabs request under an "OpenRouter compatibility" folder), while
  // keeping actual openrouter/... rows in openrouter and preventing non-UncensoredLabs primary
  // requests (e.g. an openai/... call with an uncensoredlabs fallback) from being claimed.
  const explicitModelProvider = topLevelModelProvider(bodyRaw);
  if (explicitModelProvider === "uncensoredlabs") return provider === "uncensoredlabs";
  // OpenRouter rows (model "openrouter/<vendor>/<model>") embed vendor substrings like
  // gpt-/claude-/gemini, so they'd otherwise be claimed by the openai/anthropic/gemini
  // partitions too. Route them exclusively to the openrouter partition.
  const isOpenRouter = haystack.includes("openrouter");
  if (provider === "openrouter") return isOpenRouter;
  if (isOpenRouter) return false;
  // GitHub Copilot rows (model "github-copilot/<model>") serve gpt-, claude- and gemini models,
  // so they'd otherwise be claimed by those partitions and run without Copilot credentials.
  // Route them exclusively to github-copilot, which is opt-in via PROVIDER=github-copilot.
  const isCopilot = haystack.includes("github-copilot");
  if (provider === "github-copilot") return isCopilot;
  if (isCopilot) return false;
  // Bedrock Mantle rows (model "bedrock_mantle/...") contain the substring "bedrock", so they'd
  // otherwise be claimed by the bedrock partition too. Route them exclusively to bedrock_mantle.
  const isMantle = haystack.includes("bedrock_mantle") || haystack.includes("bedrock-mantle");
  if (provider === "bedrock_mantle") return isMantle;
  if (isMantle) return false;
  // Vertex rows run Gemini models (model "vertex/gemini-..."), so they'd otherwise be claimed
  // by the gemini partition too - same collision class as openrouter/bedrock_mantle above.
  // Route them exclusively to vertex. Vertex Model Garden rows ("vertex/minimaxai/minimax-m2-maas")
  // name the model vendor the same way, so minimax is excluded for the same reason.
  const isVertex = PROVIDER_KEYWORDS.vertex.some((k) => haystack.includes(k));
  if (provider === "vertex") return isVertex;
  if (isVertex && (provider === "gemini" || provider === "anthropic" || provider === "minimax")) return false;
  // Rows that send a Gemini, OpenAI, Azure or Baseten model through the Anthropic Messages ingress
  // (POST /anthropic/v1/messages with model "gemini/...", "openai/...", "azure/..." or "baseten/...") contain
  // "anthropic" only because of the route or folder name, yet the upstream call goes to the
  // model's own provider - same collision class as vertex above. Keep them out of the anthropic
  // partition; they still match their own provider's keywords through the model prefix.
  if (provider === "anthropic" && /"model"\s*:\s*"(gemini|openai|azure|baseten)\//.test(item.request?.body?.raw || "")) return false;
  // A row that sends an OpenAI model on an OpenAI-shaped route can name Gemini in its folder or name, as one that
  // replays Gemini's items does. It calls OpenAI, so a gemini run leaves it to the openai partition. A row on a
  // Google SDK route stays: that is the ingress under test.
  if (provider === "gemini" && /"model"\s*:\s*"openai\//.test(item.request?.body?.raw || "") && /\/v1\/(responses|chat\/completions)$/.test((item.request?.url?.raw || "").split("?")[0]) && !(item.request?.url?.raw || "").includes("/genai/")) return false;
  // Runware rows name the upstream vendor inside the AIR model id ("runware/anthropic:claude@...",
  // "runware/google:gemini@...", "runware/minimax:..."), so they'd otherwise be claimed by those
  // partitions too - same collision class as openrouter/bedrock_mantle/vertex above. Route them
  // exclusively to runware, so an anthropic- or gemini-filtered run does not try to reach Runware.
  const isRunware = haystack.includes("runware");
  if (provider === "runware") return isRunware;
  if (isRunware) return false;
  // MachGen model ids often carry the original vendor ("machgen/MiniMax-H3", "machgen/FLUX.2-dev"),
  // so the minimax and replicate ("flux") partitions would claim them too. Route them exclusively
  // to machgen, so those runs do not try to reach MachGen without its key.
  const isMachGen = haystack.includes("machgen");
  if (provider === "machgen") return isMachGen;
  if (isMachGen) return false;
  // CoreWeave Forge model ids carry the upstream vendor ("coreweave_forge/openai/gpt-oss-120b",
  // "coreweave_forge/meta-llama/..."), so the openai partition would claim them too. Route them
  // exclusively to coreweave_forge, which is opt-in via PROVIDER=coreweave_forge. A Forge row is
  // known by its model prefix, name, URL or folder; prose in a request body is not identity.
  const isCoreWeaveForge =
    /"model"\s*:\s*"coreweave_forge\//.test(item.request?.body?.raw || "") ||
    buildHaystack({ ...item, request: { ...item.request, body: undefined } }, ancestorNames).includes("coreweave_forge");
  if (provider === "coreweave_forge") return isCoreWeaveForge;
  if (isCoreWeaveForge) return false;

  // Soniox rows on the OpenAI drop-in routes carry the openai keywords in their URL, so route them exclusively to soniox.
  // A Soniox row is known by its model prefix, name, URL or folder; prose in a request body is not identity.
  const isSoniox =
    /"model"\s*:\s*"soniox\//.test(item.request?.body?.raw || "") ||
    buildHaystack({ ...item, request: { ...item.request, body: undefined } }, ancestorNames).includes("soniox");
  if (provider === "soniox") return isSoniox;
  if (isSoniox) return false;
  // Alchemy rows embed upstream vendor names in model ids (e.g. "alchemy/openai/whisper-large-v3-turbo")
  // and mention OpenAI shapes in their folder description, so the openai partition would claim them
  // too. A row is Alchemy by its model prefix (JSON or formdata), name, URL or folder; prose in a
  // request body is not identity. Route them exclusively to alchemy.
  const isAlchemy =
    /"model"\s*:\s*"alchemy\//.test(item.request?.body?.raw || "") ||
    (Array.isArray(item.request?.body?.formdata) &&
      item.request.body.formdata.some((f) => f?.key === "model" && typeof f.value === "string" && f.value.toLowerCase().startsWith("alchemy/"))) ||
    buildHaystack({ ...item, request: { ...item.request, body: undefined } }, ancestorNames).includes("alchemy");
  if (provider === "alchemy") return isAlchemy;
  if (isAlchemy) return false;
  // UncensoredLabs model ids carry upstream family names ("uncensoredlabs/deepseek-v4.1-flash-1214"),
  // so the deepseek/minimax partitions would claim them too. Explicit model prefixes are already routed
  // above; here, non-body metadata (name, URL, folder) routes model-less UncensoredLabs rows (such as
  // GET /v1/models) exclusively to uncensoredlabs without letting body prose or fallback names claim
  // another provider's explicitly prefixed request.
  const isUncensoredLabs =
    !explicitModelProvider &&
    buildHaystack({ ...item, request: { ...item.request, body: undefined } }, ancestorNames).includes("uncensoredlabs");
  if (provider === "uncensoredlabs") return isUncensoredLabs;
  if (isUncensoredLabs) return false;
  // Hugging Face's router reaches Baseten-hosted models ("huggingface/baseten/..."), so those rows
  // contain "baseten" too. They call Hugging Face with a Hugging Face token, never the baseten
  // provider, so keep them out of the baseten partition. A Hugging Face row is known by what it
  // calls or is named: its model prefix, or its name, URL, description or folder. Prose in a
  // request body is not identity, so a Baseten prompt that mentions Hugging Face stays a Baseten
  // row, and the huggingface partition does not claim it either.
  const isHuggingFace =
    /"model"\s*:\s*"huggingface\//.test(bodyRaw) ||
    buildHaystack({ ...item, request: { ...item.request, body: undefined } }, ancestorNames).includes("huggingface");
  if (provider === "baseten" && isHuggingFace) return false;
  if (provider === "huggingface" && !isHuggingFace && /"model"\s*:\s*"baseten\//.test(bodyRaw)) return false;
  // bedrock_openai rows (token-parity-matrix.mjs's "one more model per provider" addition -
  // gpt-oss-family models on Bedrock) contain "openai" in the backend key/model, so they'd
  // otherwise be claimed by the openai partition too - same collision class as above. Route
  // them exclusively to bedrock (they already match PROVIDER_KEYWORDS.bedrock's "bedrock"
  // keyword with no extra logic needed for that direction).
  const isBedrockOpenai = haystack.includes("bedrock_openai");
  if (isBedrockOpenai && provider === "openai") return false;
  // Azure GPT Live rows create sessions on Azure, named by the model ("azure/gpt-live-1") or by the
  // Azure OpenAI SDK user agent, but their route and model name also match the openai keywords, so
  // an openai run would bill a second Azure session. Route them exclusively to azure.
  const isAzureLive = haystack.includes("/live/sessions") && (/"model"\s*:\s*"azure\//.test(item.request?.body?.raw || "") || haystack.includes("azureopenai"));
  if (isAzureLive && provider === "openai") return false;
  return keywords.some((k) => haystack.includes(k));
};

const itemMatchesFeature = (item, ancestorNames) => {
	if (!FEATURE_PARTS.length) return true;
	const haystack = buildHaystack(item, ancestorNames);
	return FEATURE_PARTS.every((p) => matchesKeyword(item, ancestorNames, haystack, p));
};

const itemMatchesFeatureAny = (item, ancestorNames) => {
	if (!FEATURE_ANY_PARTS.length) return true;
	const haystack = buildHaystack(item, ancestorNames);
	return FEATURE_ANY_PARTS.some((p) => matchesKeyword(item, ancestorNames, haystack, p));
};

// Matched against ancestor folder names specifically (not the whole item body) so a request
// whose prompt text happens to mention a folder's name doesn't get pulled in from elsewhere.
const itemMatchesFolder = (item, ancestorNames) => {
	if (!FOLDER) return true;
	return ancestorNames.some((name) => name.toLowerCase().includes(FOLDER));
};

// Keyed on "<immediate parent folder> <request name>", never on the name
// alone: the criss-cross rows are named after their model, so bare
// "gemini/gemini-2.5-flash" appears 25 times across the collection and a
// name-only match would drag in two dozen unintended requests per pick.
let smokeKeys = null;
const smokeKey = (folder, name) => `${folder || ""} ${name}`;
const itemMatchesSmoke = (item, ancestorNames) => {
  if (!SMOKE) return true;
  if (smokeKeys === null) {
    if (!existsSync(SMOKE)) {
      console.error(`[filter-collection] --smoke manifest not found: ${SMOKE}`);
      process.exit(2);
    }
    const manifest = JSON.parse(readFileSync(SMOKE, "utf8"));
    smokeKeys = new Set();
    for (const pillar of manifest.pillars || []) {
      // A pillar with its own harness (the relay pillar) names rows of that harness's collection.
      if (pillar.harness) continue;
      for (const req of pillar.requests || []) smokeKeys.add(smokeKey(req.folder, req.name));
    }
    console.error(`[filter-collection] smoke: ${smokeKeys.size} folder+name key(s) from ${SMOKE}`);
  }
  return smokeKeys.has(smokeKey(ancestorNames[ancestorNames.length - 1], item.name));
};

// --rerun-rate-limited selects ONLY the items whose prior execution came back 429. It is the
// retry pass's selector, and is deliberately narrower than --rerun-failed: replaying a shard's
// assertion failures would burn quota re-confirming a real defect and would turn a deterministic
// failure into a flaky-looking one. Pairs with rate-limit-backoff.mjs, which decides the wait.
// The flag keeps its --rerun-rate-limited spelling, but the set it selects is every RETRYABLE
// status (429 plus the 503/529 overload codes - see RETRYABLE_CODES). Selecting only the 429s here
// would leave a 503 shard replaying an empty collection, which the launcher reads as "nothing to
// retry" and the shard would keep its original failed verdict.
let retryableNameSet = null;
const itemMatchesRateLimited = (item) => {
  if (!RERUN_RATE_LIMITED) return true;
  if (retryableNameSet === null) {
    if (!existsSync(REPORT)) {
      console.error(`[filter-collection] --rerun-rate-limited requires ${REPORT}`);
      process.exit(2);
    }
    retryableNameSet = retryableNames(readReport(REPORT));
    console.error(
      `[filter-collection] rerun-rate-limited: ${retryableNameSet.size} retryable item(s) (429/503/529) from ${REPORT}`
    );
  }
  return retryableNameSet.has(item.name);
};

let failedNames = null;
const itemMatchesRerunFailed = (item) => {
  if (!RERUN_FAILED) return true;
  if (failedNames === null) {
    if (!existsSync(REPORT)) {
      console.error(`[filter-collection] --rerun-failed requires ${REPORT}`);
      process.exit(2);
    }
    const r = readReport(REPORT);
    failedNames = new Set();
    for (const e of r.run?.executions || []) {
      const code = e.response?.code ?? 0;
      // A row tagged [EXPECT-<status>] that got that status passed; only its assertions can fail it.
      const failed = (e.assertions || []).some((a) => !!a.error) || code === 0 || (code >= 400 && !isExpectedStatus(e.item?.name, code)) || !e.response;
      if (failed && e.item?.name) failedNames.add(e.item.name);
    }
    // Newman records script errors (a JSONError outside pm.test) only in run.failures, so an expected
    // status with a passing status assertion can still have failed there.
    for (const f of r.run?.failures || []) {
      if (f.source?.name) failedNames.add(f.source.name);
    }
    console.error(`[filter-collection] rerun-failed: ${failedNames.size} failed item(s) from prior run`);
  }
  return failedNames.has(item.name);
};

// Keeps an item in the pass it belongs to: with --only-serial only [SERIAL] folders, with
// --exclude-serial everything else, and with neither, everything.
const itemMatchesSerialPass = (ancestorNames) => {
  if (!ONLY_SERIAL && !EXCLUDE_SERIAL) return true;
  const serial = !!serialFolderKey(ancestorNames);
  return ONLY_SERIAL ? serial : !serial;
};

const itemIsExcluded = (item, ancestorNames) => {
  if (!EXCLUDE_FEATURE_ANY_PARTS.length) return false;
  const haystack = buildHaystack(item, ancestorNames);
  return EXCLUDE_FEATURE_ANY_PARTS.some((p) => matchesKeyword(item, ancestorNames, haystack, p));
};

// `overrides` lets --plan re-evaluate the same predicate stack once per (provider, class) cell.
// The planner MUST go through this function rather than reimplementing the two predicates it
// varies: the sub-shard count it prints is only correct if the cell it measured is byte-for-byte
// the set the corresponding shard will later select for itself.
const passes = (item, ancestorNames, overrides = {}) => {
  if (!item.request) return true; // folders pass; we filter their items below
  if (itemIsExcluded(item, ancestorNames)) return false;
  if (!itemMatchesSerialPass(ancestorNames)) return false;
  return itemMatchesProvider(item, ancestorNames, overrides.provider ?? PROVIDER) &&
    itemMatchesFeature(item, ancestorNames) &&
    itemMatchesFeatureAny(item, ancestorNames) &&
    itemMatchesFolder(item, ancestorNames) &&
    itemMatchesClass(item, ancestorNames, overrides.cls ?? CLASS) &&
    itemMatchesSmoke(item, ancestorNames) &&
    itemMatchesRateLimited(item) &&
    itemMatchesRerunFailed(item);
};

const filterTree = (items, keep) => {
  const out = [];
  for (const item of items) {
    if (Array.isArray(item.item)) {
      const kids = filterTree(item.item, keep);
      if (kids.length > 0) out.push({ ...item, item: kids });
    } else if (keep.has(item)) {
      out.push(item);
    }
  }
  return out;
};

// Chained requests: a body that drops in {{var}} is only valid if the request whose test script
// sets that variable ran EARLIER IN THE SAME newman process - collection variables do not survive
// across invocations. Every filter here can otherwise select a consumer without its producer:
// --rerun-failed most obviously (a failed round 2 is rerun alone, and fails again with 400
// "Invalid JSON" for a reason that has nothing to do with the defect being rerun), but also
// --provider/--feature slicing whenever the two ends of a chain match differently. So after the
// user's predicates decide the initial set, pull in each selected item's producers transitively.
// Collection order is untouched, and producers already precede consumers there.
//
// Earlier consumers of the same variable are pulled in too. A chain's middle step can change
// server state (a session binding, say) without setting any variable, so it is never anybody's
// producer, and cost slicing would otherwise run the final step in a shard without it - against
// state the middle step never touched. Consumer counts stay small (at most a handful per variable
// in this collection), so this never balloons a shard.
const expandWithProducers = (selected, entries) => {
  const producerIndex = buildProducerIndex(entries);
  // Both kinds of chain: a {{var}} in the body or URL, and a collectionVariables.get() in a
  // script. The second is the cache-parity rounds - see scriptDependencies - and was the gap that
  // let --rerun-failed replay every "round 2 (read)" without its "round 1 (write)", and let a
  // cost slice put the two rounds of one cell in different newman processes. Both read as
  // read=0 write=N: a cold write, not a cache defect.
  const depsOf = (item) => [
    ...chainedDependencies(item, producerIndex),
    ...scriptDependencies(item, producerIndex),
  ];
  const position = new Map(entries.map(({ item }, i) => [item, i]));
  const consumersOf = new Map();
  for (const { item } of entries) {
    for (const { variable } of depsOf(item)) {
      if (!consumersOf.has(variable)) consumersOf.set(variable, []);
      consumersOf.get(variable).push(item);
    }
  }

  const keep = new Set(selected);
  const queue = [...selected];
  const pulled = [];
  while (queue.length) {
    const item = queue.pop();
    // producerItem, not a by-name lookup: request names repeat throughout this
    // collection, so resolving through the name can hand back a same-named
    // request that sets nothing while the actual producer is never pulled in -
    // leaving the consumer to fail on an unsubstituted {{var}}, which is the
    // failure this whole function exists to prevent.
    for (const { producer, producerItem: dep, variable } of depsOf(item)) {
      for (const step of consumersOf.get(variable) || []) {
        if (keep.has(step) || position.get(step) >= position.get(item)) continue;
        keep.add(step);
        queue.push(step);
        pulled.push(`${item.name} <- ${variable} <- ${step.name} (earlier chain step)`);
      }
      if (!dep || keep.has(dep)) continue;
      keep.add(dep);
      queue.push(dep);
      pulled.push(`${item.name} <- ${variable} <- ${producer}`);
    }
  }
  // A cleanup step whose every producer already runs is kept too, although it comes later:
  // producers are pulled in for any consumer, so a filtered run creates the run-scoped keys and
  // stored objects it reads and would otherwise never delete them. A cleanup step is a row named
  // "cleanup: ..." or an Interactions "... interactions cleanup: ..." row. It is added alone, never
  // expanded, so it brings in no other request, and a cleanup of a producer that did not run stays out.
  const isCleanupStep = (name) => /^cleanup:/i.test(name) || /interactions cleanup:/i.test(name);
  for (const { item, ancestors } of entries) {
    if (keep.has(item) || !isCleanupStep(item.name || "")) continue;
    // An explicit exclusion still wins: the cleanup is added for its producers, not re-selected.
    if (itemIsExcluded(item, ancestors)) continue;
    const deps = depsOf(item);
    if (!deps.length || !deps.every(({ producerItem }) => producerItem && keep.has(producerItem))) continue;
    keep.add(item);
    pulled.push(`${item.name} (cleanup of ${deps.map((d) => d.variable).join(", ")})`);
  }
  if (pulled.length) {
    console.error(`[filter-collection] pulled in ${pulled.length} prerequisite request(s) for chained variables:`);
    for (const line of pulled) console.error(`  ${line}`);
  }
  return keep;
};

// Slices everything except the [SERIAL] folders, which all ride in slice 1 so that no two of them
// run concurrently. Their cost is not balanced against the other slices: there are a handful of
// such rows, and a lighter slice 1 is cheaper than a request racing its own cleanup.
const sliceKeepingSerialFolders = (matched, serialKeyOf) => {
  const serial = matched.filter((item) => serialKeyOf.get(item));
  const sliced = sliceByCost(matched.filter((item) => !serialKeyOf.get(item)), SHARD_COUNT, SHARD_INDEX, timings);
  return SHARD_INDEX === 1 ? [...serial, ...sliced] : sliced;
};

// A [SERIAL] folder is all or nothing: one selected step brings every step. A rerun of the failed
// request or a narrow FEATURE would otherwise replay it without its setup, or change the gateway
// and never run the cleanup that puts it back.
const withWholeSerialFolders = (selected, entries, serialKeyOf) => {
  const wanted = new Set(selected.map((item) => serialKeyOf.get(item)).filter(Boolean));
  if (!wanted.size) return selected;
  const have = new Set(selected);
  const pulled = entries.map(({ item }) => item).filter((item) => wanted.has(serialKeyOf.get(item)) && !have.has(item));
  if (pulled.length) {
    console.error(`[filter-collection] pulled in ${pulled.length} request(s) to keep [SERIAL] folder(s) whole`);
  }
  return [...selected, ...pulled];
};

const collection = JSON.parse(readFileSync(SOURCE, "utf8"));
const entries = walkRequests(collection.item || []);
const timings = loadTimings(TIMINGS);
if (TIMINGS && !timings) {
  // Loud on stderr, but not fatal: the sweep ran without a timing table before this existed and
  // still has to. Silence here would let a sweep quietly go back to round-robin and read as a
  // regression in the harness rather than as a missing cache file.
  console.error(`[filter-collection] no usable timings at ${TIMINGS} - falling back to round-robin slicing`);
}

// --plan: size every (provider, class) cell and print the grid, then stop. Nothing below runs,
// because the planner writes no collection.
if (PLAN) {
  // No timings means no opinion, and the planner must say so by writing NOTHING rather than by
  // sizing every cell at 1. A grid of ones is not a neutral answer - it is one shard per class,
  // which is strictly worse than the hand-written HARNESS_SUBSHARDS table it would be overriding.
  // An empty plan file is what tells the Makefile to keep using that table.
  if (!timings) {
    console.error("[filter-collection] plan: no timings available - emitting no plan so the static sub-shard table stands");
    process.exit(0);
  }
  const lines = [];
  const skipped = [];
  for (const provider of PLAN_PROVIDERS) {
    for (const cls of PLAN_CLASSES) {
      const cell = entries
        .filter(({ item, ancestors }) => passes(item, ancestors, { provider, cls }))
        .map(({ item }) => item);
      if (!cell.length) continue;
      // A cell the last sweep barely measured gets no opinion at all. Its estimate would be mostly
      // the fallback cost applied to itself, and the way that fails is asymmetric: an under-priced
      // cell is under-sharded, which puts back the exact tail this planner exists to remove.
      // Omitting it hands it to the static HARNESS_SUBSHARDS table, which has run the sweep before.
      const cov = coverage(cell, timings);
      if (cov < MIN_COVERAGE) {
        skipped.push(`${provider}/${cls} (${Math.round(cov * 100)}% measured)`);
        continue;
      }
      const cost = cellCost(cell, timings);
      const n = subshardCount(cost, PLAN_TARGET, { rowCount: cell.length });
      lines.push(`${provider} ${cls} ${n} ${cell.length} ${Math.round(cost / 1000)}`);
    }
  }
  process.stdout.write(lines.map((l) => `${l}\n`).join(""));
  console.error(
    `[filter-collection] plan: ${lines.length} cell(s), ${lines.reduce((s, l) => s + Number(l.split(" ")[2]), 0)} shard(s) at a ${PLAN_TARGET}s target (timings=${timings.size} rows)`
  );
  // Named rather than counted. "12 cells fell back" reads as a tuning detail; naming them shows a
  // reader WHICH slices of the sweep are still unbalanced, which is the actionable half.
  if (skipped.length) {
    console.error(
      `[filter-collection] plan: ${skipped.length} cell(s) below ${Math.round(MIN_COVERAGE * 100)}% coverage keep their static sub-shard count: ${skipped.join(", ")}`
    );
  }
  process.exit(0);
}

const matched = entries.filter(({ item, ancestors }) => passes(item, ancestors)).map(({ item }) => item);
// Sliced BEFORE expandWithProducers, never after: a chained consumer that lands in slice 3 still
// needs its producer to run inside slice 3's newman process, because collection variables do not
// survive across invocations. Slicing afterwards would cut producers away from the consumers that
// were just given them. The cost is that a producer shared by consumers in two slices runs in
// both, which is the same duplication --class sharding already accepts for the same reason.
const serialKeyOf = new Map(entries.map(({ item, ancestors }) => [item, serialFolderKey(ancestors)]));
const sliced = SHARD_COUNT ? sliceKeepingSerialFolders(matched, serialKeyOf) : matched;
// The sweep never pulls a [SERIAL] folder back in: those run in their own pass.
const selected = EXCLUDE_SERIAL ? sliced : withWholeSerialFolders(sliced, entries, serialKeyOf);
const keep = expandWithProducers(selected, entries);
const filtered = { ...collection, item: filterTree(collection.item || [], keep) };
const totalAfter = JSON.stringify(filtered).match(/"request":/g)?.length || 0;
writeFileSync(OUT, JSON.stringify(filtered, null, 2));
console.error(`[filter-collection] wrote ${OUT} with ${totalAfter} requests after filter (provider=${PROVIDER || "-"}, feature=${FEATURE_PARTS.join("+") || "-"}, feature-any=${FEATURE_ANY_PARTS.join("|") || "-"}, class=${CLASS || "-"}, shard=${SHARD_COUNT ? `${SHARD_INDEX}/${SHARD_COUNT} of ${matched.length}` : "-"}, smoke=${SMOKE || "-"}, rerun-failed=${RERUN_FAILED}, serial=${ONLY_SERIAL ? "only" : EXCLUDE_SERIAL ? "excluded" : "-"})`);
