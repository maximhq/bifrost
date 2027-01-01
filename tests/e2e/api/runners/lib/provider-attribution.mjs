// Which provider does a harness row belong to?
//
// This has to answer the same question twice from two different views of the
// same request, and the two answers must agree:
//
//   denominator - the collection on disk, where URLs still carry {{variables}}
//   numerator   - newman's log, where those variables have been substituted
//
// A signal that reads differently in those two views silently splits a provider
// in half: its rows are counted under one name and its passes recorded under
// another, so the table shows a provider stuck below its own total forever
// while another reports more passes than it has requests.
//
// Extracted from harness-monitor.mjs so it can be tested directly; the keyword
// table mirrors filter-collection.mjs.

import { taggedProviderOf } from "./haystack.mjs";

export const PROVIDER_KEYWORDS = {
  openai: ["openai", "/openai", "gpt-", "o3", "o1"],
  anthropic: ["anthropic", "claude-"],
  bedrock: ["bedrock", "/bedrock"],
  bedrock_mantle: ["bedrock_mantle", "bedrock-mantle"],
  gemini: ["gemini", "/genai", "googlesearch"],
  vertex: ["vertex", "/genai/v1beta/models/{{vertexmodel}}"],
  azure: ["azure", "deployments"],
  passthrough: ["_passthrough", "passthrough"],
  openrouter: ["openrouter"],
  "github-copilot": ["github-copilot"],
  huggingface: ["huggingface", "hugging face"],
  replicate: ["replicate", "/replicate", "flux", "black-forest-labs"],
};

// filter-collection asks "does this item match provider P?" once per fork, so an
// item may legitimately land in several partitions. Sequential attribution has to
// pick exactly ONE owner, so keyword order becomes load-bearing: match most
// specific first, or a vertex row (whose URL contains "/genai") is claimed by
// gemini, and a bedrock_mantle row by bedrock.
export const MATCH_ORDER = [
  "passthrough",
  "openrouter",
  "github-copilot",
  "huggingface",
  "replicate",
  // After huggingface, whose router serves Baseten-hosted models; ahead of anthropic and
  // openai, which Baseten rows name through the /anthropic route and OpenAI-only fields.
  "baseten",
  // Ahead of openai, which Alchemy rows name in vendor-prefixed model ids like
  // alchemy/openai/whisper-large-v3-turbo and in folder descriptions.
  "alchemy",
  "vertex",
  "azure",
  "bedrock_mantle",
  "bedrock",
  "gemini",
  "anthropic",
  "openai",
  // Last, so a row that also names an earlier provider keeps its existing owner.
  "groq",
  "xai",
  "mistral",
  "cohere",
  // Ahead of deepseek, whose name appears inside UncensoredLabs model ids.
  "uncensoredlabs",
  "deepseek",
];

// Long base64 runs are media payloads, not searchable text; a 2-char keyword like
// "o1" hits inside them by chance and mis-assigns the row. Same guard as
// filter-collection.mjs buildHaystack.
export const stripBase64Blobs = (s) => s.replace(/[A-Za-z0-9+/]{40,}={0,2}/g, "");

// makeMatchProvider builds a keyword matcher restricted to the providers this
// run actually tracks, so a keyword cannot assign a row to a provider that has
// no column in the table.
export function makeMatchProvider(isActive) {
  function matchProvider(haystack) {
    for (const p of MATCH_ORDER) {
      if (!isActive(p)) continue;
      for (const k of PROVIDER_KEYWORDS[p] || [p]) if (haystack.includes(k)) return p;
    }
    return null;
  }
  // Tags name a provider exactly, so they resolve against the active set, not the keyword table.
  matchProvider.isActive = isActive;
  return matchProvider;
}

// resolveTag returns the tagged provider when this run tracks it, else null: a tag is an identity,
// never a keyword, so an inactive tag cannot fall to a provider whose keywords it contains.
const resolveTag = (tagged, matchProvider) => (matchProvider.isActive && matchProvider.isActive(tagged) ? tagged : null);

// providerOfRowTag attributes a request by the [PROVIDER:x] tag in its own name, or undefined when
// it has none. It outranks the folder on the log side, as the row's tag does in providerOfItem.
export function providerOfRowTag(requestName, matchProvider) {
  const tagged = taggedProviderOf({ name: requestName }, []);
  return tagged ? resolveTag(tagged, matchProvider) : undefined;
}

// providerOfFolder attributes from a folder heading.
//
// This is the one signal that reads identically on both sides: newman echoes
// folder names verbatim on its "❏ <name>" lines, and the collection carries the
// same string. Nothing in a folder name is variable-substituted, so it cannot
// drift the way a URL does. Only the LEAF name is used, because a leaf is all
// newman prints - matching the full ancestor path here would reintroduce the
// very asymmetry this exists to remove.
export function providerOfFolder(folderName, matchProvider) {
  if (!folderName) return null;
  // A tagged folder belongs to its tag alone; an inactive tagged provider stays unattributed.
  const tagged = taggedProviderOf({ name: folderName }, []);
  if (tagged) return resolveTag(tagged, matchProvider);
  return matchProvider(String(folderName).toLowerCase());
}

// providerOfItem attributes a collection leaf (the denominator side).
//
// Folder first, for the reason above. The URL is only a fallback now: it is the
// signal that disagrees across substitution, and a Vertex row is exactly where
// that bites - its raw URL matches the vertex keyword through the literal
// {{vertexModel}}, while the substituted URL newman logs matches gemini through
// "/genai" instead.
//
// The request name is tried next: cross-cut rows route through a unified
// /v1/chat/completions that names no provider, and the name
// ("openai/gpt-4o-mini ...") is the only other thing the log prints.
//
// Item JSON + ancestor folder names is the last resort - rows the log cannot
// attribute at all. Those inflate a denominator the numerator can never reach,
// which is the safe direction to be wrong in: the table under-reports progress
// rather than over-reporting passes.
export function providerOfItem(item, ancestors, matchProvider) {
  const req = item.request || {};
  const url = (typeof req.url === "string" ? req.url : req.url?.raw) || "";
  const leafFolder = ancestors.length ? ancestors[ancestors.length - 1] : "";
  const tagged = taggedProviderOf(item, ancestors);
  if (tagged) return resolveTag(tagged, matchProvider);
  return (
    providerOfFolder(leafFolder, matchProvider) ||
    matchProvider(url.toLowerCase()) ||
    matchProvider(String(item.name || "").toLowerCase()) ||
    matchProvider(stripBase64Blobs(JSON.stringify(withoutAlchemyProse(item)) + " " + ancestors.join(" ")).toLowerCase())
  );
}

// withoutAlchemyProse drops the word "alchemy" from a request body that does not name an
// alchemy/ model, so a prompt mentioning Alchemy cannot claim the row. Same identity rule as
// filter-collection.mjs: a row is Alchemy by its model prefix, name, URL or folder, never by
// prose in its body.
function withoutAlchemyProse(item) {
  const body = item.request?.body;
  if (!body) return item;
  const raw = typeof body.raw === "string" ? body.raw : "";
  const namesAlchemyModel =
    /"model"\s*:\s*"alchemy\//i.test(raw) ||
    (Array.isArray(body.formdata) &&
      body.formdata.some((f) => f?.key === "model" && typeof f.value === "string" && f.value.toLowerCase().startsWith("alchemy/")));
  if (namesAlchemyModel) return item;
  const scrubbed = JSON.parse(JSON.stringify(body).replace(/alchemy/gi, ""));
  return { ...item, request: { ...item.request, body: scrubbed } };
}

// providerOfLogLine attributes a newman output line (the numerator side).
//
// currentFolder is the last "❏ <name>" heading seen. When it resolves it wins,
// which is what keeps this in step with providerOfItem above; the line's own
// text is the fallback for rows that sit under an unattributable heading.
export function providerOfLogLine(line, currentFolder, matchProvider) {
  // A tagged folder decides alone, as it does for the denominator: an untracked tag is no one's,
  // never a URL keyword match.
  const tagged = providerOfFolderTag(currentFolder, matchProvider);
  if (tagged !== undefined) return tagged;
  return providerOfFolder(currentFolder, matchProvider) || matchProvider(line.toLowerCase());
}

// providerOfFolderTag resolves a folder heading's [PROVIDER:x] tag: undefined without a tag, the
// provider when this run tracks it, null when it does not.
export function providerOfFolderTag(folderName, matchProvider) {
  const tagged = taggedProviderOf({ name: folderName }, []);
  return tagged ? resolveTag(tagged, matchProvider) : undefined;
}
