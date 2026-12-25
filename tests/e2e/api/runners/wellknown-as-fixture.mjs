import http from "node:http";
import { argValue } from "./lib/tls-intercept-proxy.mjs";

// Local stand-ins for the token endpoints of widely deployed authorization servers, each refusing a
// client_credentials request the way the real one does, so the MCP harness catches a request shape one
// of them rejects. Both know client C1 with secret S1, sent with HTTP Basic or in the body.
//
//   POST /auth0/oauth/token                 Auth0 without its compatibility profile: the API comes from audience
//                                           (resource is ignored); no audience is 403 access_denied, an unknown
//                                           one "Service not found"
//   POST /entra/tenant/oauth2/v2.0/token    Entra ID v2: resource is 400 AADSTS901002, and the scope must be
//                                           one <App ID URI>/.default (400 AADSTS1002012 otherwise)
//
// GET /__hits returns the recorded token requests, POST /__reset clears them.
//
//   node wellknown-as-fixture.mjs [--port 8499]

const args = process.argv.slice(2);
const port = Number(argValue(args, "--port", process.env.WELLKNOWN_AS_FIXTURE_PORT || "8499"));
const origin = `http://127.0.0.1:${port}`;

// AUTH0_API is the Identifier of the one API the Auth0 stand-in knows.
const AUTH0_API = "https://api.example.com/mcp";

let hits = [];

const refusals = {
	auth0: (form) => {
		const audience = form.get("audience") || "";
		if (audience === "") return [403, "access_denied", "No audience parameter was provided, and no default audience has been configured"];
		if (audience !== AUTH0_API) return [403, "access_denied", `Service not found: ${audience}`];
		return null;
	},
	entra: (form) => {
		if (form.has("resource")) return [400, "invalid_request", "AADSTS901002: The 'resource' request parameter is not supported."];
		const scope = form.get("scope") || "";
		if (scope.includes(" ") || !scope.endsWith("/.default")) {
			return [400, "invalid_scope", "AADSTS1002012: Client credential flows must have a scope value with /.default suffixed to the resource identifier."];
		}
		return null;
	},
};

const tokenPaths = { "/auth0/oauth/token": "auth0", "/entra/tenant/oauth2/v2.0/token": "entra" };

function sendJSON(res, status, body) {
	res.writeHead(status, { "Content-Type": "application/json" });
	res.end(JSON.stringify(body));
}

// clientAuth returns how the request authenticated as C1, or "" when it did not.
function clientAuth(req, form) {
	const basic = /^Basic (.+)$/i.exec(req.headers.authorization || "");
	if (basic) return Buffer.from(basic[1], "base64").toString() === "C1:S1" ? "client_secret_basic" : "";
	return form.get("client_id") === "C1" && form.get("client_secret") === "S1" ? "client_secret_post" : "";
}

const server = http.createServer((req, res) => {
	const path = new URL(req.url, origin).pathname;
	let body = "";
	req.on("data", (chunk) => {
		body += chunk;
	});
	req.on("end", () => {
		if (path === "/__hits" && req.method === "GET") return sendJSON(res, 200, hits);
		if (path === "/__reset" && req.method === "POST") {
			hits = [];
			return sendJSON(res, 200, { ok: true });
		}
		const as = tokenPaths[path];
		if (!as || req.method !== "POST") return sendJSON(res, 404, { error: "not_found" });
		const form = new URLSearchParams(body);
		const hit = {
			as,
			grant_type: form.get("grant_type") || "",
			client_auth: clientAuth(req, form),
			scope: form.get("scope"),
			resource: form.get("resource"),
			audience: form.get("audience"),
		};
		hits.push(hit);
		let refusal = null;
		if (!hit.client_auth) refusal = [401, "invalid_client", "unknown client"];
		else if (hit.grant_type !== "client_credentials") refusal = [400, "unsupported_grant_type", ""];
		else refusal = refusals[as](form);
		if (refusal) {
			[hit.status, hit.error] = refusal;
			return sendJSON(res, refusal[0], { error: refusal[1], error_description: refusal[2] });
		}
		hit.status = 200;
		return sendJSON(res, 200, { access_token: `${as}-token-${hits.length}`, token_type: "Bearer", expires_in: 3600 });
	});
});

server.listen(port, "127.0.0.1", () => {
	console.log(`wellknown-as-fixture listening on ${origin}`);
});
