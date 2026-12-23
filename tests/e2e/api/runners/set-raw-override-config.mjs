#!/usr/bin/env node
// Ensures client_config.allow_per_request_raw_override on the target gateway before a
// harness run. Without it core/bifrost.go ignores x-bf-send-back-raw-request/-response,
// so every row that asserts on extra_fields.raw_request fails with "raw_request missing"
// instead of naming the real defect. The harness config.json already enables it for a
// gateway the runner starts itself.
//
//   enable | disable  set the value (used on a gateway the harness started itself)
//   check             read the value and exit non-zero, naming the setting and the call
//                     that turns it on, when it is off; never writes
// Messages name the setting and an HTTP status only: never the gateway URL, an
// error text or a response body, which can carry credentials.

// One source for the gateway URL: the caller passes the URL its requests go to.
const baseURL = (process.env.BIFROST_BASE_URL || "http://localhost:8080").replace(/\/+$/, "");
const mode = process.argv[2];
const authHeader = process.env.BIFROST_E2E_AUTH_HEADER || "";
// OSS setup lock: while dashboard auth is not active, /api needs the setup token. Must
// match the server's setup_token; the server ignores it once auth is enabled.
const setupToken = (process.env.BIFROST_E2E_SETUP_TOKEN || process.env.BIFROST_SETUP_TOKEN || "bifrost-e2e-setup-token").trim();

if (mode !== "enable" && mode !== "disable" && mode !== "check") {
  console.error("Usage: set-raw-override-config.mjs <enable|disable|check>");
  process.exit(1);
}

async function request(method, path, body) {
  const headers = { "content-type": "application/json" };
  if (authHeader) {
    headers.Authorization = authHeader;
  }
  if (setupToken) {
    headers["X-Bifrost-Setup-Token"] = setupToken;
  }
  const res = await fetch(`${baseURL}${path}`, {
    method,
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
  }).catch(() => {
    throw new Error(`${method} ${path} could not reach the gateway`);
  });
  const text = await res.text();
  if (!res.ok) {
    throw new Error(`${method} ${path} failed with HTTP ${res.status}`);
  }
  try {
    return text ? JSON.parse(text) : null;
  } catch {
    throw new Error(`${method} ${path} answered a body that is not JSON`);
  }
}

let current;
try {
  current = await request("GET", "/api/config");
} catch (err) {
  console.error(`Could not read client_config.allow_per_request_raw_override: ${err.message}`);
  process.exit(1);
}
const want = mode !== "disable";

if (!current || !current.client_config) {
  console.error("GET /api/config returned no client_config");
  process.exit(1);
}

if (mode === "check") {
  if (current.client_config.allow_per_request_raw_override === true) {
    console.log("allow_per_request_raw_override is on");
    process.exit(0);
  }
  console.error(
    "client_config.allow_per_request_raw_override is off on the gateway. Rows that assert on " +
      "extra_fields.raw_request need it. The harness never changes a gateway's config: turn the " +
      "setting on in the dashboard (Config, Client settings) or in config.json, or send " +
      "GET /api/config, set client_config.allow_per_request_raw_override to true and send it back " +
      "with PUT /api/config, then run the harness again."
  );
  process.exit(1);
}

if (!!current.client_config.allow_per_request_raw_override === want) {
  console.log(`allow_per_request_raw_override already ${mode}d`);
  process.exit(0);
}

// The server reports log_retention_days:0 by default but rejects that on write
// (it must be >= 1), so a straight round-trip of client_config would 400.
if (!(current.client_config.log_retention_days >= 1)) {
  current.client_config.log_retention_days = 1;
}
current.client_config.allow_per_request_raw_override = want;

// auth_config is omitted on purpose: the handler takes it as a pointer and leaves
// auth untouched when it is absent, so this never has to resend admin credentials.
await request("PUT", "/api/config", {
  client_config: current.client_config,
  framework_config: current.framework_config,
});

console.log(`allow_per_request_raw_override ${mode}d`);
