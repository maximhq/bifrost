#!/usr/bin/env node
// Deterministic Anthropic Messages upstream for the provider harness.
import fs from "node:fs";
import http from "node:http";
import path from "node:path";

const appDir = process.argv[2];
if (!appDir || process.argv.length !== 3) throw new Error("Usage: node run-anthropic-refusal-fixture.mjs <new-app-directory>");
const profile = path.resolve(appDir);
fs.mkdirSync(profile);
const server = http.createServer(async (req, res) => {
  const send = (code, value) => {
    res.writeHead(code, { "content-type": "application/json" });
    res.end(JSON.stringify(value));
  };
  if (req.method !== "POST" || req.url !== "/v1/messages") return send(404, { error: { message: "unknown fixture route" } });
  try {
    let raw = "";
    for await (const chunk of req) {
      raw += chunk;
      if (Buffer.byteLength(raw) > 65536) throw new Error("request too large");
    }
    const body = JSON.parse(raw);
    if (body.model !== "refusal" || req.headers["x-api-key"] !== "fixture-only") throw new Error("expected fixture model and dummy key");
    const details = { type: "refusal", explanation: "Fixture refusal explanation" };
    const message = { id: "msg-fixture", type: "message", role: "assistant", model: "refusal", content: [], stop_reason: "refusal", stop_details: details, stop_sequence: null, usage: { input_tokens: 1, output_tokens: 1 } };
    if (!body.stream) return send(200, message);
    res.writeHead(200, { "content-type": "text/event-stream" });
    const frame = (type, data) => res.write(`event: ${type}\ndata: ${JSON.stringify(data)}\n\n`);
    frame("message_start", { type: "message_start", message: { ...message, stop_reason: null, stop_details: null, usage: { input_tokens: 1, output_tokens: 0 } } });
    frame("message_delta", { type: "message_delta", delta: { stop_reason: "refusal", stop_details: details, stop_sequence: null }, usage: { output_tokens: 1 } });
    frame("message_stop", { type: "message_stop" });
    res.end();
  } catch (error) {
    if (res.headersSent) res.destroy();
    else send(400, { error: { message: error.message } });
  }
});
await new Promise((resolve, reject) => { server.once("error", reject); server.listen(0, "127.0.0.1", resolve); });
const baseURL = `http://127.0.0.1:${server.address().port}`;
try {
  fs.writeFileSync(path.join(profile, "config.json"), JSON.stringify({
    $schema: "https://www.getbifrost.ai/schema",
    client: { enforce_auth_on_inference: false, allow_per_request_raw_override: true },
    governance: { auth_config: { is_enabled: true, admin_username: "refusal-fixture", admin_password: "fixture-only-password" } },
    providers: { "anthropic-refusal-fixture": {
      keys: [{ name: "fixture", value: "fixture-only", models: ["refusal"], weight: 1 }],
      network_config: { base_url: baseURL, allow_private_network: true, max_retries: 0 },
      custom_provider_config: { base_provider_type: "anthropic" },
    } },
  }, null, 2) + "\n", { flag: "wx", mode: 0o600 });
} catch (error) { server.close(); throw error; }
console.log(`Upstream: ${baseURL}\nAPP_DIR=${profile}`);
for (const signal of ["SIGINT", "SIGTERM"]) process.once(signal, () => { server.close(); server.closeAllConnections(); });
