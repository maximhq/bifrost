import fs from "node:fs";
import path from "node:path";
import { crc32 } from "node:zlib";
import { argValue, createTlsEndpoints } from "./lib/tls-intercept-proxy.mjs";

// Local stand-in for the AWS Bedrock services, used to observe what the gateway sends for the
// operations it forwards through /bedrock_passthrough: InvokeAgent and knowledge-base Retrieve
// (bedrock-agent-runtime) and ApplyGuardrail (bedrock-runtime).
//
// The Bedrock provider honours per-service endpoint overrides and a trusted CA but not
// proxy_config, so the fixture is a TLS server the gateway is pointed at directly (see
// lib/tls-intercept-proxy.mjs). Every Bedrock service endpoint is overridden - not only the two
// the cases use - so nothing, not even a startup model listing, can reach AWS. Run the gateway with
// HTTPS_PROXY set to a dead port as a tripwire: loopback is exempt from proxying, so only an
// accidental external call would fail.
//
//   node bedrock-endpoint-fixture.mjs --app-dir <dir> [--port 8794]
//
// Ports: <port> is the plain-HTTP control endpoint (GET /__connects, POST /__reset); <port>+2 is the
// bedrock-agent-runtime TLS endpoint and <port>+4 is every other Bedrock service (bedrock-runtime,
// control plane, mantle, S3), so a case can tell which service the gateway chose from the port.

const args = process.argv.slice(2);
const appDir = argValue(args, "--app-dir", "");
const controlPort = Number(argValue(args, "--port", process.env.BEDROCK_FIXTURE_PORT || "8794"));
const agentPort = controlPort + 2;
const runtimePort = controlPort + 4;
if (!appDir) {
	console.error("usage: node bedrock-endpoint-fixture.mjs --app-dir <dir> [--port 8794]");
	process.exit(2);
}

// The job ARN the fixture answers CreateModelInvocationJob with.
const fixtureJobArn = "arn:aws:bedrock:us-west-2:000000000000:model-invocation-job/fixturejob01";

// A real event stream starts with a big-endian 4-byte message length, so the first byte is a
// control character; the fixture answers InvokeAgent with bytes shaped like that.
const eventStream = Buffer.concat([Buffer.from([0, 0, 0, 24, 0, 0, 0, 0, 0, 0, 0, 0]), Buffer.from("fixture-event")]);

// ConverseStream requires binary AWS frames, including both CRCs, rather than SSE text.
function converseEvent(type, payload) {
	const headers = Buffer.concat([
		[":message-type", "event"], [":event-type", type], [":content-type", "application/json"],
	].map(([name, value]) => {
		const length = Buffer.alloc(2);
		length.writeUInt16BE(Buffer.byteLength(value));
		return Buffer.concat([Buffer.from([name.length]), Buffer.from(name), Buffer.from([7]), length, Buffer.from(value)]);
	}));
	const data = Buffer.from(JSON.stringify(payload));
	const prelude = Buffer.alloc(12);
	prelude.writeUInt32BE(16 + headers.length + data.length, 0);
	prelude.writeUInt32BE(headers.length, 4);
	prelude.writeUInt32BE(crc32(prelude.subarray(0, 8)), 8);
	const message = Buffer.concat([prelude, headers, data]);
	const checksum = Buffer.alloc(4);
	checksum.writeUInt32BE(crc32(message));
	return Buffer.concat([message, checksum]);
}

// The gateway needs a pricing datasheet on first start; serving an empty one from the control port keeps
// the whole run offline, so the HTTPS_PROXY tripwire can stay armed.
const endpoints = createTlsEndpoints({
	staticJson: { "/pricing.json": {}, "/model-parameters.json": {} },
	respond: (req, body) => {
		const url = req.url || "";
		if (/\/agents\/AGENTMISSING1\//.test(url)) {
			return { status: 404, headers: { "X-Amzn-Errortype": "ResourceNotFoundException:http://internal.amazon.com/coral/", "X-Amzn-Requestid": "req-missing" }, body: JSON.stringify({ message: "agent not found" }) };
		}
		// A slow agent run: five event-stream pieces one second apart, 5s in all. The gateway below is configured
		// with a 3s default request timeout, so only a path that streams and has no overall deadline gets through.
		if (/\/agents\/AGENTSLOW001\//.test(url)) {
			return { status: 200, headers: { "Content-Type": "application/vnd.amazon.eventstream", "X-Amzn-Requestid": "req-slow" }, chunks: [1, 2, 3, 4, 5].map((n) => ({ delayMs: n === 1 ? 0 : 1000, data: Buffer.concat([Buffer.from([0, 0, 0, 24]), Buffer.from(`slow-chunk-${n}|`)]) })) };
		}
		if (/\/agents\/[^/]+\/agentAliases\/[^/]+\/sessions\/[^/]+\/text$/.test(url)) {
			return { status: 200, headers: { "Content-Type": "application/vnd.amazon.eventstream", "X-Amzn-Requestid": "req-agent" }, body: eventStream };
		}
		// A slow Retrieve on a knowledge base whose id contains "stream": 4s in all, longer than the 3s default request
		// timeout. Retrieve is a plain request/response call, so that timeout must cut it off; a router fooled by the
		// word in the id would hand it to the streaming path, which has no overall deadline, and let it through.
		if (/\/knowledgebases\/STREAMSLOWKB\/retrieve$/.test(url)) {
			return { status: 200, headers: { "Content-Type": "application/json", "X-Amzn-Requestid": "req-kb-slow" }, chunks: [{ delayMs: 0, data: Buffer.from('{"retrievalResults":[') }, { delayMs: 4000, data: Buffer.from("]}") }] };
		}
		if (/\/knowledgebases\/[^/]+\/retrieve$/.test(url)) {
			return { status: 200, headers: { "X-Amzn-Requestid": "req-kb" }, body: JSON.stringify({ retrievalResults: [{ content: { text: "fixture chunk" }, score: 0.9 }] }) };
		}
		if (/\/guardrail\/[^/]+\/version\/[^/]+\/apply$/.test(url)) {
			return { status: 200, headers: { "X-Amzn-Requestid": "req-guardrail" }, body: JSON.stringify({ action: "NONE", outputs: [], assessments: [] }) };
		}
		// Converse on native models and application inference profiles: a minimal valid answer, so a case can
		// read the request body the gateway built, including for an opaque profile ID, from /__connects.
		// GLM 5.3 always reasons and rejects these values; a success-only mock would hide invalid conversions.
		if (/^\/model\/(?:global|us)\.zai\.glm-5\.3\/converse(?:-stream)?$/.test(url)) {
			const effort = JSON.parse(body || "{}").additionalModelRequestFields?.reasoning_effort;
			if (effort === "none" || effort === "minimal") {
				return { status: 400, headers: { "Content-Type": "application/json", "X-Amzn-Errortype": "ValidationException" }, body: JSON.stringify({ message: `reasoning_effort '${effort}' is not supported for GLM 5.3` }) };
			}
		}
		if (/^\/model\/.+\/converse-stream$/.test(url)) {
			const parsed = JSON.parse(body || "{}");
			const hasNovaGrounding = (parsed.toolConfig?.tools || []).some((t) => t?.systemTool?.name === "nova_grounding");
			if (hasNovaGrounding) {
				return { status: 200, headers: { "Content-Type": "application/vnd.amazon.eventstream" }, body: Buffer.concat([
					converseEvent("messageStart", { role: "assistant" }),
					converseEvent("contentBlockStart", { contentBlockIndex: 0, start: { toolUse: { toolUseId: "tooluse_nova_grounding_fixture_1", name: "nova_grounding", type: "server_tool_use" } } }),
					converseEvent("contentBlockStop", { contentBlockIndex: 0 }),
					converseEvent("contentBlockDelta", { delta: { text: "OK" }, contentBlockIndex: 1 }),
					converseEvent("contentBlockStop", { contentBlockIndex: 1 }),
					converseEvent("messageStop", { stopReason: "end_turn" }),
					converseEvent("metadata", { usage: { inputTokens: 1, outputTokens: 1, totalTokens: 2 }, metrics: { latencyMs: 1 } }),
				]) };
			}
			return { status: 200, headers: { "Content-Type": "application/vnd.amazon.eventstream" }, body: Buffer.concat([
				converseEvent("messageStart", { role: "assistant" }),
				converseEvent("contentBlockDelta", { delta: { text: "OK" }, contentBlockIndex: 0 }),
				converseEvent("contentBlockStop", { contentBlockIndex: 0 }),
				converseEvent("messageStop", { stopReason: "end_turn" }),
				converseEvent("metadata", { usage: { inputTokens: 1, outputTokens: 1, totalTokens: 2 }, metrics: { latencyMs: 1 } }),
			]) };
		}
		if (/^\/model\/.+\/converse$/.test(url)) {
			return { status: 200, headers: { "Content-Type": "application/json", "X-Amzn-Requestid": "req-converse" }, body: JSON.stringify({ output: { message: { role: "assistant", content: [{ text: "OK" }] } }, stopReason: "end_turn", usage: { inputTokens: 1, outputTokens: 1, totalTokens: 2 }, metrics: { latencyMs: 1 } }) };
		}
		// Batch: CreateModelInvocationJob returns only the job ARN, and the gateway reads the job straight back. A case
		// reads the modelId the gateway sent from /__connects.
		if (req.method === "POST" && url === "/model-invocation-job") {
			return { status: 200, headers: { "Content-Type": "application/json" }, body: JSON.stringify({ jobArn: fixtureJobArn }) };
		}
		if (req.method === "GET" && url.startsWith("/model-invocation-job/")) {
			return { status: 200, headers: { "Content-Type": "application/json" }, body: JSON.stringify({ jobArn: fixtureJobArn, jobName: "fixture-batch", status: "Submitted", submitTime: "2026-01-01T00:00:00Z" }) };
		}
		return { status: 404, body: JSON.stringify({ message: "fixture does not serve " + url }) };
	},
});

const agentHost = `localhost:${agentPort}`;
const runtimeHost = `localhost:${runtimePort}`;
// The S3 endpoint value must carry the literal "bucket." prefix (see endpoints.s3 in config.schema.json): Bifrost
// builds https://<bucket>.<value>/<key>, so this resolves to <bucket>.bucket.localhost, covered by the wildcard
// names on the fixture certificate.
const s3Host = `bucket.${runtimeHost}`;
const config = {
	client: { enforce_auth_on_inference: false },
	framework: { pricing: { pricing_url: `http://127.0.0.1:${controlPort}/pricing.json`, model_parameters_url: `http://127.0.0.1:${controlPort}/model-parameters.json`, mcp_library_sync_interval: 0 } },
	providers: {
		bedrock: {
			send_back_raw_request: true,
			keys: [
				{
					name: "bedrock-fixture",
					models: ["*"],
					weight: 1,
					bedrock_key_config: {
						access_key: "AKIAFIXTUREEXAMPLE0",
						secret_key: "fixture-secret-key-not-real",
						region: "us-west-2",
						endpoints: { runtime: runtimeHost, control_plane: runtimeHost, mantle: runtimeHost, s3: s3Host, agent_runtime: agentHost },
					},
					aliases: {
						"gpt-4o-kimi": { model_id: "global.moonshotai.kimi-k3.1", model_name: "global.moonshotai.kimi-k3.1" },
						"gpt-4o-glm": { model_id: "global.zai.glm-5.3", model_name: "global.zai.glm-5.3" },
						// An application inference profile: the wire model is an opaque ARN, and only model_name says it is Claude.
						"claude-app-profile": {
							model_id: "arn:aws:bedrock:us-west-2:000000000000:application-inference-profile/fixtureprof01",
							model_name: "anthropic.claude-sonnet-4-20250514-v1:0",
						},
					},
				},
				// An API-key-only key, for the operations AWS does not accept API keys on. Weight 0 keeps it out of random key
				// selection; a case picks it by name with x-bf-api-key.
				{
					name: "bedrock-api-key-only",
					value: "fixture-bedrock-api-key",
					models: ["*"],
					weight: 0,
					bedrock_key_config: {
						region: "us-west-2",
						endpoints: { runtime: runtimeHost, control_plane: runtimeHost, mantle: runtimeHost, s3: s3Host, agent_runtime: agentHost },
					},
				},
				// A key whose ARN prefix turns its aliases' bare profile IDs into application inference profile ARNs, for batch
				// create. It is a key of its own so the prefix does not change the wire model of the cases above. Weight 0
				// keeps it out of random key selection; a case picks it by name with x-bf-api-key.
				{
					name: "bedrock-batch-profile",
					models: ["*"],
					weight: 0,
					use_for_batch_api: true,
					bedrock_key_config: {
						access_key: "AKIAFIXTUREEXAMPLE1",
						secret_key: "fixture-secret-key-not-real",
						region: "us-west-2",
						arn: "arn:aws:bedrock:us-west-2:000000000000:application-inference-profile",
						batch_role_arn: "arn:aws:iam::000000000000:role/fixture-batch",
						endpoints: { runtime: runtimeHost, control_plane: runtimeHost, mantle: runtimeHost, s3: s3Host, agent_runtime: agentHost },
					},
					aliases: {
						"batch-profile": { model_id: "fixtureprof02", model_name: "anthropic.claude-sonnet-4-20250514-v1:0" },
					},
				},
			],
			network_config: { max_retries: 0, default_request_timeout_in_seconds: 3, ca_cert_pem: endpoints.caPem, allow_private_network: true },
			// Off by default so no other case changes; a case opts in per request with x-bf-prompt-cache-auto-inject.
			prompt_cache: { auto_inject: false },
		},
	},
};
fs.mkdirSync(appDir, { recursive: true });
fs.writeFileSync(path.join(appDir, "config.json"), JSON.stringify(config, null, 2));

let ready = 0;
const up = () => {
	if (++ready === 3) console.log(`bedrock-endpoint-fixture listening: control http://127.0.0.1:${controlPort}, agent-runtime https://${agentHost}, runtime https://${runtimeHost} (config written to ${path.join(appDir, "config.json")})`);
};
endpoints.listenEndpoint(agentPort, up);
endpoints.listenEndpoint(runtimePort, up);
endpoints.listenControl(controlPort, up);
