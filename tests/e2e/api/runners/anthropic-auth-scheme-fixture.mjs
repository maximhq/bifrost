// Synthetic Anthropic Messages endpoint for the "custom provider auth scheme"
// folder. It stands in for an Anthropic-compatible host on loopback and answers
// with HOW the key reached it, so the cases can assert the header Bifrost sends
// for `custom_provider_config.auth_scheme` without a real key or a paid call.
//
// The reply text is "key arrived as: authorization-bearer" when the fixture key
// came as `Authorization: Bearer <key>` and no `x-api-key` was sent, and
// "key arrived as: x-api-key" when it came as `x-api-key` and no `Authorization`
// was sent. Anything else (both headers, neither, another value) is answered 401
// naming the headers that were present, never their values.
//
// Run it, then run the folder against any gateway that can reach loopback:
//   node tests/e2e/api/runners/anthropic-auth-scheme-fixture.mjs
// See tests/e2e/api/README.md, "Custom provider auth scheme".

import http from "node:http";
import { pathToFileURL } from "node:url";

const port = Number(process.env.ANTHROPIC_AUTH_SCHEME_FIXTURE_PORT || "8793");

// The key the folder stores on its run-scoped providers. Not a secret.
export const FIXTURE_KEY = "harness-auth-scheme-fixture-key";

// keyArrival names the one header the fixture key arrived in, or null when the
// request does not carry exactly that key in exactly one of the two headers.
export function keyArrival(headers) {
	const authorization = headers["authorization"];
	const apiKey = headers["x-api-key"];
	if (authorization === `Bearer ${FIXTURE_KEY}` && apiKey === undefined) return "authorization-bearer";
	if (apiKey === FIXTURE_KEY && authorization === undefined) return "x-api-key";
	return null;
}

export async function handleFixtureRequest(req, res) {
	let path = null;
	try {
		path = new URL(req.url ?? "", "http://localhost").pathname;
	} catch {
		path = null;
	}
	if (req.method !== "POST" || path !== "/v1/messages") {
		res.writeHead(404).end();
		return;
	}
	let body;
	try {
		req.setEncoding("utf8");
		let raw = "";
		for await (const chunk of req) raw += chunk;
		body = JSON.parse(raw);
	} catch {
		res.writeHead(400).end("invalid fixture request");
		return;
	}

	const arrival = keyArrival(req.headers);
	if (arrival === null) {
		const present = ["authorization", "x-api-key"].filter((name) => req.headers[name] !== undefined);
		res.writeHead(401, { "Content-Type": "application/json" }).end(JSON.stringify({
			type: "error",
			error: {
				type: "authentication_error",
				message: `fixture key not found in exactly one auth header; headers present: ${present.join(", ") || "none"}`,
			},
		}));
		return;
	}
	res.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify({
		id: "msg_auth_scheme_fixture",
		type: "message",
		role: "assistant",
		model: body.model,
		content: [{ type: "text", text: `key arrived as: ${arrival}` }],
		stop_reason: "end_turn",
		stop_sequence: null,
		usage: { input_tokens: 10, output_tokens: 5 },
	}));
}

// Listen only when run as the fixture; importing it must not bind a port.
if (process.argv[1] && pathToFileURL(process.argv[1]).href === import.meta.url) {
	const server = http.createServer(handleFixtureRequest);
	server.listen(port, "127.0.0.1", () => {
		console.log(`Anthropic auth-scheme fixture: http://127.0.0.1:${port}`);
	});
	for (const signal of ["SIGINT", "SIGTERM"]) {
		process.on(signal, () => server.close(() => process.exit(0)));
	}
}
