// Redaction for the PUBLISHED provider-harness report.
//
// The live viewer serves this data to whoever ran the harness, on their own
// machine, from their own keys - full fidelity there is the point. The --static
// page is a different audience entirely: it is uploaded to R2 and linked from
// the public changelog, so anything inlined into it is world-readable and stays
// that way in caches and mirrors long after any key is rotated.
//
// So this is applied on the static path only. The shape is preserved - the
// report still shows WHICH headers were sent and how big a body was - because a
// report that hides what was exercised is not worth publishing either.

// Header names whose value is a credential. Matched case-insensitively against
// the whole name, since these are exact header names rather than prefixes.
const SECRET_HEADERS = new Set([
  "authorization",
  "proxy-authorization",
  "cookie",
  "set-cookie",
  "x-api-key",
  "api-key",
  "apikey",
  "x-goog-api-key",
  "x-goog-iam-authorization-token",
  "x-amz-security-token",
  "x-amz-content-sha256",
  "x-auth-token",
  "x-access-token",
  "openai-api-key",
  "anthropic-api-key",
  "x-bifrost-api-key",
]);

// Query parameters that carry credentials in the URL itself. Matched
// case-insensitively.
const SECRET_PARAMS = new Set([
  "key",
  "api_key",
  "apikey",
  "access_token",
  "token",
  "signature",
  "sig",
  "awsaccesskeyid",
  "x-amz-signature",
  "x-amz-credential",
  "x-amz-security-token",
  "x-goog-api-key",
]);

export const REDACTED = "[REDACTED]";

// Credential-shaped runs that appear INSIDE bodies. Providers echo keys back in
// error messages ("Incorrect API key provided: sk-..."), and a signed URL in a
// response body is just as live as one in a request.
//
// Ordered most specific first; each is applied globally.
const BODY_SECRET_PATTERNS = [
  /\bBearer\s+[A-Za-z0-9._~+/=-]{8,}/gi, // Authorization values quoted into errors
  /\b(?:sk|rk|pk)-[A-Za-z0-9._-]{12,}/g, // OpenAI/Anthropic-style keys
  /\bAKIA[0-9A-Z]{16}\b/g, // AWS access key id
  /\bASIA[0-9A-Z]{16}\b/g, // AWS temporary access key id
  /\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}/g, // JWT
  /\bAIza[0-9A-Za-z._-]{20,}/g, // Google API key
  /\bxox[abposr]-[A-Za-z0-9-]{8,}/g, // Slack-style token
];

// Header names whose values are known to hold no credential: content and transfer
// metadata, caching, request ids, versions and the rate-limit counters providers
// send. Only these exact names are shown; every other header's value is masked,
// whatever its name, prefix or shape. The values of the location headers
// can carry signed URLs, so they still pass through the body redactor.
const SAFE_HEADERS = new Set([
  "accept",
  "accept-encoding",
  "accept-language",
  "access-control-allow-origin",
  "age",
  "anthropic-beta",
  "anthropic-version",
  "cache-control",
  "cf-ray",
  "connection",
  "content-disposition",
  "content-encoding",
  "content-language",
  "content-length",
  "content-location",
  "content-type",
  "date",
  "etag",
  "expires",
  "host",
  "keep-alive",
  "last-modified",
  "link",
  "location",
  "openai-model",
  "openai-processing-ms",
  "openai-version",
  "request-id",
  "retry-after",
  "server",
  "strict-transport-security",
  "transfer-encoding",
  "user-agent",
  "vary",
  "via",
  "x-amzn-requestid",
  "x-content-type-options",
  "x-request-id",
  "x-ratelimit-limit-requests",
  "x-ratelimit-limit-tokens",
  "x-ratelimit-remaining-requests",
  "x-ratelimit-remaining-tokens",
  "x-ratelimit-reset-requests",
  "x-ratelimit-reset-tokens",
  "anthropic-ratelimit-requests-limit",
  "anthropic-ratelimit-requests-remaining",
  "anthropic-ratelimit-requests-reset",
  "anthropic-ratelimit-tokens-limit",
  "anthropic-ratelimit-tokens-remaining",
  "anthropic-ratelimit-tokens-reset",
  "anthropic-ratelimit-input-tokens-limit",
  "anthropic-ratelimit-input-tokens-remaining",
  "anthropic-ratelimit-input-tokens-reset",
  "anthropic-ratelimit-output-tokens-limit",
  "anthropic-ratelimit-output-tokens-remaining",
  "anthropic-ratelimit-output-tokens-reset",
]);

// isSafeHeader reports whether a header's value may be shown.
const isSafeHeader = (name) => {
  const lower = name.toLowerCase();
  if (SECRET_HEADERS.has(lower)) return false;
  return SAFE_HEADERS.has(lower);
};

// redactHeaders rebuilds each header from its name, its value and, when present,
// its disabled flag. The value of a header not known to be safe is masked; a safe
// one goes through the body redactor, which removes signed URLs and
// credential-shaped runs and keeps the rest legible.
const redactHeaders = (headers) =>
  (headers || []).map((h) => {
    const name = String(h.key || "");
    const out = { key: name };
    if (!isSafeHeader(name)) {
      out.value = REDACTED;
    } else {
      out.value = typeof h.value === "string" ? redactBody(h.value) : h.value;
    }
    if (typeof h.disabled === "boolean") out.disabled = h.disabled;
    return out;
  });

// redactUrl blanks credential-bearing query parameters while leaving the path
// and every other parameter legible, so the report still says which endpoint
// was called.
// decodeParamName tolerates a malformed escape rather than throwing: a name that
// cannot be decoded is compared as-is, which is the pre-existing behaviour.
const decodeParamName = (name) => {
  try {
    return decodeURIComponent(name.replace(/\+/g, " "));
  } catch {
    return name;
  }
};

// redactUserinfo blanks a `user:password@` credential embedded in the authority.
//
// This is not reachable from the query-parameter path at all - such a URL often
// has no query string - and it is a live credential just the same.
const redactUserinfo = (raw) =>
  // The WHOLE userinfo goes, username included. Keeping the username "because it is only a name"
  // was the bug: token-in-URL auth is normally written with the credential in the username
  // position and no password at all (https://sk-proj-...@host/), so preserving it published the
  // key while redacting an empty password beside it.
  raw.replace(/^([a-zA-Z][a-zA-Z0-9+.-]*:\/\/)[^/?#@]*@/, `$1${REDACTED}@`);

// redactParamList blanks credential-bearing entries in an `a=1&b=2` list,
// leaving every other entry legible. Shared by the query string and the
// fragment, which use the same encoding.
const redactParamList = (list) =>
  list
    .split("&")
    .map((pair) => {
      const eq = pair.indexOf("=");
      if (eq === -1) return pair;
      const name = pair.slice(0, eq);
      // Decode before matching: `api%5Fkey` is the same parameter as `api_key`,
      // and comparing the raw name published its value.
      return SECRET_PARAMS.has(decodeParamName(name).toLowerCase()) ? `${name}=${REDACTED}` : pair;
    })
    .join("&");

export function redactUrl(url) {
  const raw = redactUserinfo(String(url || ""));

  // The fragment comes off FIRST, before the query is located. Splitting on "?"
  // alone leaves `a=1#access_token=...` as a single pair named "a", which
  // matches nothing in SECRET_PARAMS and publishes the token - and a URL whose
  // credential lives in the fragment (the implicit-flow OAuth response puts it
  // there by design) often has no query string to split on at all.
  const h = raw.indexOf("#");
  const beforeFragment = h === -1 ? raw : raw.slice(0, h);
  const fragment = h === -1 ? "" : raw.slice(h + 1);

  const q = beforeFragment.indexOf("?");
  const base =
    q === -1
      ? beforeFragment
      : `${beforeFragment.slice(0, q)}?${redactParamList(beforeFragment.slice(q + 1))}`;

  return fragment ? `${base}#${redactParamList(fragment)}` : base;
}

// URLs embedded in a body. Bounded by whitespace and the delimiters a URL cannot
// contain unescaped, so a link inside JSON ("...") or HTML (<a href=...>) ends where
// the payload says it ends rather than swallowing the rest of the document.
//
// Both spellings of the separators are accepted: `\/` is a legal JSON escape for `/`
// and many serializers emit it, so the same signed URL reaches us as
// https:\/\/host\/path just as often as the literal form. Matching only the literal
// one left the escaped variant unredacted, which is the harder case to notice.
const URL_IN_BODY = /https?:(?:\\?\/){2}(?:\\\/|[^\s"'<>\\)\]}])+/g;

export function redactBody(body) {
  let out = String(body || "");
  // A signed URL is a live credential wherever it appears, and providers hand them
  // back inside response payloads - a presigned S3 link in a body is exactly as usable
  // as one in the request line. BODY_SECRET_PATTERNS cannot cover this: it matches
  // credential SHAPES, and an HMAC signature is just hex. So run the same
  // SECRET_PARAMS logic the request URL gets, rather than enumerating more shapes.
  // redactUrl parses a real URL, so an escaped one is unescaped before redaction and
  // re-escaped afterwards - stripping the escaping here would leave the body invalid
  // JSON, and a report that will not parse is no more publishable than one that leaks.
  out = out.replace(URL_IN_BODY, (url) => {
    if (!url.includes("\\/")) return redactUrl(url);
    return redactUrl(url.split("\\/").join("/")).split("/").join("\\/");
  });
  for (const re of BODY_SECRET_PATTERNS) out = out.replace(re, REDACTED);
  return out;
}

// Fields of a viewer item that the static page renders and that hold no text a
// test script or provider wrote, copied as they are. Any other field an item
// carries (an environment, globals, cursors) is left out of the published copy.
const PLAIN_ITEM_FIELDS = ["idx", "folder", "method", "respCode", "respStatus", "respTimeMs", "failed"];

// redactText redacts a string the way a body is redacted and leaves null and
// non-string values as they are.
const redactText = (value) => (typeof value === "string" ? redactBody(value) : value);

// redactItemsForPublic returns a copy safe to inline into a world-readable page.
// Each item is rebuilt from the fields the page renders: every header value,
// body, request name and assertion text goes through the redactors.
export function redactItemsForPublic(items) {
  return (items || []).map((item) => {
    const out = {};
    for (const field of PLAIN_ITEM_FIELDS) {
      if (field in item) out[field] = item[field];
    }
    if ("name" in item) out.name = redactText(item.name);
    if (typeof out.folder === "string") out.folder = redactBody(out.folder);
    out.url = redactUrl(item.url);
    out.reqHeaders = redactHeaders(item.reqHeaders);
    out.reqBody = redactBody(item.reqBody);
    out.respHeaders = redactHeaders(item.respHeaders);
    out.respBody = redactBody(item.respBody);
    if ("assertions" in item) {
      out.assertions = (item.assertions || []).map((a) => ({
        name: redactText(a.name),
        passed: a.passed,
        error: redactText(a.error),
      }));
    }
    return out;
  });
}
