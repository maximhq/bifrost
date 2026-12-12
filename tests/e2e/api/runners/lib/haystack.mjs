// The searchable text a collection item is matched against, for both provider
// partitioning and feature selection.
//
// What goes in here decides which provider fork a row runs in, so it has to be
// the row's IDENTITY - what it calls and what it is named - and nothing else.
//
// Test-script source is deliberately excluded. It used to be folded in, and the
// consequence was not theoretical: every implicit cell of the cross-provider
// cache matrix carried the comment
//
//     // means the same thing it does on the anthropic shape.
//
// in its generated assertion script, which was the ONLY occurrence of
// "anthropic" in a gemini or openai cell. Those cells therefore matched the
// anthropic partition, and the `--provider anthropic` cache fork came out 85%
// foreign - 140 of 164 matrix rows belonging to openai, gemini, bedrock and
// azure, billed and reported as anthropic. Prose in a comment must never route a
// request.
//
// Pre-request/test scripts also routinely name provider-specific fields while
// asserting on them ("cached_tokens", "cachePoint"), so including them makes any
// row that merely CHECKS for a provider's shape look like that provider's row.

export const stripBase64Blobs = (s) => s.replace(/[A-Za-z0-9+/]{40,}={0,2}/g, "");

// Postman writes a description either as a bare string or as { content, type },
// and --extra-collection pushes external items in verbatim - so both encodings
// arrive here. Reading only the string form meant the same description routed a
// row or not depending on which shape its authoring tool happened to emit.
const descriptionTextOf = (description) => {
  if (typeof description === "string") return description;
  if (description && typeof description.content === "string") return description.content;
  return undefined;
};

// identityOf reduces an item to the parts that say what it is and what it calls.
// Anything omitted here cannot influence provider or feature matching.
const identityOf = (item) => ({
  name: item.name,
  request: item.request,
  // Folder-level items carry no request; their name still identifies them.
  description: descriptionTextOf(item.description),
});

export function buildHaystack(item, ancestorNames) {
  return stripBase64Blobs(
    JSON.stringify(identityOf(item)) + " " + (ancestorNames || []).join(" ")
  ).toLowerCase();
}

// taggedProviderOf returns the provider named by a [PROVIDER:<name>] tag on the item or its nearest
// tagged folder, lowercased, or undefined. A tag pins a row whose names, URLs and models mention other
// providers (an openai_config setup row for fireworks) to the one provider it calls.
export function taggedProviderOf(item, ancestorNames) {
  const names = [item?.name, ...[...(ancestorNames || [])].reverse()];
  for (const name of names) {
    const m = String(name || "").match(/\[PROVIDER:([a-z0-9_-]+)\]/i);
    if (m) return m[1].toLowerCase();
  }
  return undefined;
}

// The shard planner inspects the same request for every provider. Skip parsing
// non-Gnani bodies when only checking for a Gnani model prefix.
export function requestModel(request, parseAll = true) {
  const body = request?.body;
  if (body?.mode === "formdata") {
    return body.formdata?.find((field) => !field.disabled && field.key === "model" && typeof field.value === "string")?.value;
  }
  const raw = body?.raw;
  if ((body?.mode && body.mode !== "raw") || typeof raw !== "string") return undefined;
  if (!parseAll && !raw.includes("gnani") && !raw.includes("\\u")) return undefined;
  try {
    // Newman can fill unquoted numeric or boolean variables after the collection has been filtered.
    let json = raw;
    if (body.mode === "raw" && (json.includes("//") || json.includes("/*"))) {
      const language = body.options?.raw?.language;
      const contentType = Array.isArray(request.header)
        ? request.header.find((h) => !h.disabled && h.key?.toLowerCase() === "content-type")?.value
        : typeof request.header === "string" ? /^content-type:[ \t]*([^\r\n]+)/im.exec(request.header)?.[1] : undefined;
      if (language ? language === "json" : /^application\/(\S+\+)?json/.test(contentType || "")) {
        // Match Newman's whitespace: false while preserving comment markers in strings.
        json = json.replace(/"(?:\\.|[^"\\])*"|\/\/[^\r\n]*|\/\*[\s\S]*?(?:\*\/|$)/g, (token) => token[0] === '"' ? token : "");
      }
    }
    if (json.includes("{{")) {
      json = json.replace(/"(?:\\.|[^"\\])*"|\{\{[^{}"]+\}\}/g, (token) => token[0] === '"' ? token : "null");
    }
    const model = JSON.parse(json)?.model;
    return typeof model === "string" ? model : undefined;
  } catch {
    return undefined;
  }
}

// Inference requests select their provider from the model. A provider query
// overrides the route only for resources whose handlers actually read it.
function usesProviderQuery(method, path) {
  if (/\/(?:models|files|batches|containers)(?:\/|$)/.test(path)) return true;
  if (/\/live\/sessions\/[^/]+\/(?:content|attach)\/?$/.test(path)) return method === "GET";
  if (/\/(?:responses|interactions)\/[^/]+(?:\/(?:input_items|cancel))?\/?$/.test(path)) {
    return method !== "POST" || /\/cancel\/?$/.test(path);
  }
  return method === "GET" ? /\/videos\/?$/.test(path) : method === "POST" && /\/videos\/edits\/?$/.test(path);
}

// declaredProviderOf reads the model prefix on batch creates, or the provider form field
// or query parameter on requests that route by provider. Files API calls on
// /openai/v1/files carry their real provider there ("azure", "gemini"), while their URL matches the
// openai route keyword, so provider partitioning has to read it before it matches keywords.
export function declaredProviderOf(item) {
  const request = item?.request;
  const body = request?.body;
  const fields = body?.mode === "formdata" ? body.formdata : body?.mode === "urlencoded" ? body.urlencoded : null;
  const named = (list) => (list || []).find((f) => f && f.key === "provider" && !f.disabled && typeof f.value === "string")?.value;
  let value = named(fields);
  if (value === undefined) {
    const url = request?.url;
    const raw = typeof url === "string" ? url : url?.raw;
    const path = typeof raw === "string" ? raw.split(/[?#]/, 1)[0] :
      "/" + (Array.isArray(url?.path) ? url.path.join("/") : url?.path || "");
    // Native batch creation uses the query only when the body omits the model.
    if (request?.method === "POST" && /\/v1\/batches\/?$/.test(path)) {
      const model = requestModel(request);
      if (model) return model.includes("/") ? model.split("/", 1)[0] : undefined;
    }
    if (!usesProviderQuery(request?.method ?? "GET", path)) return undefined;
    if (Array.isArray(url?.query)) {
      value = named(url.query);
    } else if (typeof raw === "string" && raw.includes("?")) {
      value = new URLSearchParams(raw.slice(raw.indexOf("?") + 1)).get("provider") ?? undefined;
    }
  }
  return value ? value.trim().toLowerCase() : undefined;
}
