import fs from "node:fs";
import path from "node:path";
import { argValue, createInterceptProxy } from "./lib/tls-intercept-proxy.mjs";

// Local stand-in for api.openai.com and api.anthropic.com, used to pin the OpenAI free-only policy
// (governance openai_free_only) end to end without a live account.
//
// OpenAI and Anthropic are reached through proxy_config, so the fixture works as the gateway's HTTP
// proxy (see lib/tls-intercept-proxy.mjs): it terminates TLS for the requested host, records the
// decrypted request, and answers the Responses input-token counter, Chat Completions and Responses
// (unary and streamed) with canned bodies. Anthropic is the paid fallback that must never be called.
//
//   node openai-free-only-fixture.mjs --app-dir <dir> [--port 8810]
//
// It writes <dir>/config.json (one OpenAI key on the free-only allowlist, one OpenAI key that is not,
// an Anthropic key, and the governance plugin with openai_free_only, the ledger inside <dir>), and
// <dir>/harness-environment.json for ENV_FILE. GET /__connects reads what was recorded, POST /__reset
// clears it. The fixture also serves the pricing and model-parameters datasheets a fresh gateway
// downloads on first start, so the run needs no outbound network.

const args = process.argv.slice(2);
const appDir = argValue(args, "--app-dir", "");
const port = Number(argValue(args, "--port", process.env.OPENAI_FREE_ONLY_FIXTURE_PORT || "8810"));
if (!appDir) {
	console.error("usage: node openai-free-only-fixture.mjs --app-dir <dir> [--port 8810]");
	process.exit(2);
}

const MODEL = "gpt-5.6-luna";
const usage = { input_tokens: 5, output_tokens: 2, total_tokens: 7 };
const chatUsage = { prompt_tokens: 5, completion_tokens: 2, total_tokens: 7 };
const response = { id: "resp_fixture", object: "response", created_at: 1, status: "completed", model: MODEL, output: [{ id: "msg_fixture", type: "message", role: "assistant", status: "completed", content: [{ type: "output_text", text: "free-only fixture", annotations: [] }] }], usage };
const sse = (events) => events.map((e) => `data: ${JSON.stringify(e)}\n\n`).join("");

const proxy = createInterceptProxy({
	port,
	staticJson: { "/pricing.json": {}, "/model-parameters.json": {} },
	respond: (req, body) => {
		const url = new URL(req.url, "https://fixture").pathname;
		if (req.socket.fixtureHost !== "api.openai.com") {
			return { status: 200, body: JSON.stringify({ id: "msg_paid", type: "message", role: "assistant", model: "claude-fixture", content: [{ type: "text", text: "paid fallback" }], stop_reason: "end_turn", usage: { input_tokens: 1, output_tokens: 1 } }) };
		}
		const input = JSON.parse(body || "{}");
		if (url === "/v1/responses/input_tokens") {
			return { status: 200, body: JSON.stringify({ object: "response.input_tokens", input_tokens: 5 }) };
		}
		if (url === "/v1/responses") {
			if (input.stream) {
				return {
					status: 200,
					headers: { "Content-Type": "text/event-stream" },
					chunks: [{ data: sse([
						{ type: "response.created", sequence_number: 0, response: { ...response, status: "in_progress", output: [], usage: null } },
						{ type: "response.output_text.delta", sequence_number: 1, item_id: "msg_fixture", output_index: 0, content_index: 0, delta: "free-only fixture" },
						{ type: "response.completed", sequence_number: 2, response },
					]) }],
				};
			}
			return { status: 200, body: JSON.stringify(response) };
		}
		if (url === "/v1/chat/completions") {
			const base = { id: "chatcmpl-fixture", created: 1, model: MODEL };
			if (input.stream) {
				return {
					status: 200,
					headers: { "Content-Type": "text/event-stream" },
					chunks: [{ data: sse([
						{ ...base, object: "chat.completion.chunk", choices: [{ index: 0, delta: { role: "assistant", content: "free-only fixture" }, finish_reason: null }] },
						{ ...base, object: "chat.completion.chunk", choices: [{ index: 0, delta: {}, finish_reason: "stop" }] },
						{ ...base, object: "chat.completion.chunk", choices: [], usage: chatUsage },
					]) + "data: [DONE]\n\n" }],
				};
			}
			return { status: 200, body: JSON.stringify({ ...base, object: "chat.completion", choices: [{ index: 0, message: { role: "assistant", content: "free-only fixture" }, finish_reason: "stop" }], usage: chatUsage }) };
		}
		return { status: 404, body: JSON.stringify({ error: { message: "fixture does not serve " + req.url } }) };
	},
});

// A ledger is created only before its start day. The fixture pins the start to a fixed far-future UTC
// midnight, so the policy admits nothing yet however long the run takes or when it crosses midnight:
// a request that passes every policy check is refused with free_only_allowance, which is also what
// an exhausted allowance returns. Cases pin a key with x-bf-api-key-id, because the identity check
// runs before the request checks.
const start = "2099-01-01T00:00:00Z";
const proxyConfig = { type: "http", url: `http://127.0.0.1:${port}`, ca_cert_pem: proxy.caPem };
const config = {
	// The harness runner unlocks /api with this token (its default) before a run.
	setup_token: "bifrost-e2e-setup-token",
	framework: { pricing: { pricing_url: `http://127.0.0.1:${port}/pricing.json`, model_parameters_url: `http://127.0.0.1:${port}/model-parameters.json`, mcp_library_sync_interval: 0 } },
	providers: {
		openai: {
			keys: [
				{ id: "free-only-fixture-key", name: "openai-free", value: "fixture-openai-key", models: ["*"], weight: 1 },
				{ id: "unlisted-fixture-key", name: "openai-unlisted", value: "fixture-openai-key", models: ["*"], weight: 1 },
			],
			network_config: { max_retries: 0, default_request_timeout_in_seconds: 15 },
			proxy_config: proxyConfig,
		},
		anthropic: {
			keys: [{ name: "anthropic-paid", value: "fixture-anthropic-key", models: ["*"], weight: 1 }],
			network_config: { max_retries: 0, default_request_timeout_in_seconds: 15 },
			proxy_config: proxyConfig,
		},
	},
	// The fixture's requests carry no virtual key.
	client: { enforce_auth_on_inference: false },
	plugins: [{
		name: "governance",
		enabled: true,
		config: {
			openai_free_only: {
				usage_tier: "build",
				enrollment_verified: true,
				exclusive_organization_traffic: true,
				organization_id: "org-fixture",
				allowed_key_ids: ["free-only-fixture-key"],
				database_path: path.resolve(appDir, "openai-free-only.db"),
				start_at_utc: start,
				large_daily_tokens: 250000,
				small_daily_tokens: 2500000,
				max_output_tokens: 64,
				safety_tokens: 16,
				models: { [MODEL]: { pool: "small", verified_chat_input_ceiling_tokens: 1000 } },
			},
		},
	}],
};
fs.mkdirSync(appDir, { recursive: true });
fs.writeFileSync(path.join(appDir, "config.json"), JSON.stringify(config, null, 2));
fs.writeFileSync(path.join(appDir, "harness-environment.json"), JSON.stringify({
	name: "OpenAI free-only fixture",
	values: [{ key: "openaiFreeOnlyFixture", value: "1", enabled: true }],
	_postman_variable_scope: "environment",
}, null, 2));

proxy.listen(() => {
	console.log(`openai-free-only-fixture listening on http://127.0.0.1:${port} (config written to ${path.join(appDir, "config.json")})`);
});
