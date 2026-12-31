import { randomBytes } from "node:crypto";
import http from "node:http";
import type { AddressInfo } from "node:net";
import { createServer, type ViteDevServer } from "vite";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { devServerProxy } from "./viteDevProxy";

/**
 * Boots a Vite dev server with the real dev proxy table in front of a recorder that stands in
 * for the Go server, and checks what reaches the gateway. The gateway accepts a
 * cookie-authenticated write or WebSocket upgrade only when the browser Origin is its own origin
 * (Origin host equals the Host it receives) or Sec-Fetch-Site is same-origin. Browsers send no
 * Sec-Fetch-Site on WebSocket upgrades, so a dashboard upgrade passes only if the proxy keeps
 * the page's Host. Paths the UI does not call must stay on Vite: Go's development catch-all
 * sends unmatched paths back to Vite, so a proxied unmatched path would loop.
 */

interface Recorded {
	method: string;
	url: string;
	host?: string;
	origin?: string;
	cookie?: string;
	upgrade: boolean;
}

let backend: http.Server;
let vite: ViteDevServer;
let vitePort = 0;
const recorded: Recorded[] = [];

beforeAll(async () => {
	backend = http.createServer((req, res) => {
		recorded.push({
			method: req.method ?? "",
			url: req.url ?? "",
			host: req.headers.host,
			origin: req.headers.origin,
			cookie: req.headers.cookie,
			upgrade: false,
		});
		res.setHeader("content-type", "application/json");
		res.setHeader("connection", "close");
		res.end("{}");
	});
	backend.on("upgrade", (req, socket) => {
		recorded.push({
			method: req.method ?? "",
			url: req.url ?? "",
			host: req.headers.host,
			origin: req.headers.origin,
			cookie: req.headers.cookie,
			upgrade: true,
		});
		socket.end("HTTP/1.1 403 Forbidden\r\nConnection: close\r\nContent-Length: 0\r\n\r\n");
	});
	await new Promise<void>((resolve) => backend.listen(0, "127.0.0.1", resolve));
	const backendPort = (backend.address() as AddressInfo).port;
	vite = await createServer({
		configFile: false,
		root: __dirname,
		logLevel: "silent",
		appType: "custom",
		server: { host: "127.0.0.1", port: 0, strictPort: false, hmr: false, ws: false, proxy: devServerProxy(String(backendPort)) },
	});
	await vite.listen();
	vitePort = (vite.httpServer?.address() as AddressInfo).port;
}, 30_000);

afterAll(async () => {
	await vite?.close();
	await new Promise<void>((resolve) => backend?.close(() => resolve()));
});

/** Sends an HTTP request to the Vite server and resolves with the status (0 on timeout). */
function send(method: string, path: string, headers: Record<string, string> = {}): Promise<number> {
	return new Promise((resolve, reject) => {
		const req = http.request(
			{ host: "127.0.0.1", port: vitePort, method, path, headers: { host: `localhost:${vitePort}`, ...headers }, timeout: 2000 },
			(res) => {
				res.resume();
				res.on("end", () => resolve(res.statusCode ?? 0));
			},
		);
		req.on("timeout", () => {
			req.destroy();
			resolve(0);
		});
		req.on("error", reject);
		req.end();
	});
}

/**
 * Opens a WebSocket handshake through the Vite server as a browser does (no Sec-Fetch-Site) and
 * resolves with the handshake status (the recorder answers 403). A socket error or a handshake
 * that never completes (a path Vite kept instead of proxying) rejects.
 */
function upgrade(path: string, origin: string, cookie: string): Promise<number> {
	return new Promise((resolve, reject) => {
		const req = http.request({
			host: "127.0.0.1",
			port: vitePort,
			path,
			headers: {
				host: `localhost:${vitePort}`,
				connection: "Upgrade",
				upgrade: "websocket",
				"sec-websocket-version": "13",
				"sec-websocket-key": "dGhlIHNhbXBsZSBub25jZQ==",
				origin,
				cookie,
			},
			timeout: 2000,
		});
		req.on("response", (res) => {
			res.resume();
			resolve(res.statusCode ?? 0);
		});
		req.on("upgrade", (res, socket) => {
			socket.destroy();
			resolve(res.statusCode ?? 101);
		});
		req.on("timeout", () => {
			req.destroy(new Error(`upgrade ${path} timed out`));
		});
		req.on("error", reject);
		req.end();
	});
}

/**
 * Returns a ticket in the gateway's signed format (WSTicketStore.issueSigned): the encrypted
 * payload and its HMAC, each base64url without padding, joined by a dot.
 */
function signedTicket(): string {
	return `${randomBytes(120).toString("base64url")}.${randomBytes(32).toString("base64url")}`;
}

/** Returns the requests the recorder saw for url (exact match). */
function seen(url: string): Recorded[] {
	return recorded.filter((r) => r.url === url);
}

/** Mirrors the gateway's own-origin test: the Origin's host:port equals the Host it received. */
function originMatchesHost(r: Recorded): boolean {
	return !!r.origin && !!r.host && new URL(r.origin).host === r.host;
}

describe("Vite dev proxy", () => {
	it("forwards a same-origin dashboard WebSocket upgrade with the setup cookie so Origin and Host agree", async () => {
		const pageOrigin = `http://localhost:${vitePort}`;
		expect(await upgrade("/ws?ticket=0123456789abcdef", pageOrigin, "bifrost_setup_session=v1.1.a.b")).toBe(403);
		const [r] = seen("/ws?ticket=0123456789abcdef");
		expect(r, "the upgrade reached the gateway").toBeDefined();
		expect(r.upgrade).toBe(true);
		expect(r.cookie).toContain("bifrost_setup_session=");
		expect(r.origin).toBe(pageOrigin);
		expect(originMatchesHost(r), `Host ${r.host} must match Origin ${r.origin}`).toBe(true);
	});

	it("forwards an upgrade carrying a signed ticket (gateways with an encryption key)", async () => {
		const ticket = signedTicket();
		const url = `/ws?ticket=${ticket}`;
		expect(ticket).toMatch(/[-_]|[A-Z]/);
		expect(await upgrade(url, `http://localhost:${vitePort}`, "token=s")).toBe(403);
		const [r] = seen(url);
		expect(r?.upgrade, "the signed-ticket upgrade reached the gateway").toBe(true);
		expect(originMatchesHost(r)).toBe(true);
	});

	it("forwards the ticket-less cookie fallback upgrade the same way", async () => {
		expect(await upgrade("/ws", `http://localhost:${vitePort}`, "token=s")).toBe(403);
		const [r] = seen("/ws");
		expect(r?.upgrade).toBe(true);
		expect(originMatchesHost(r)).toBe(true);
	});

	it("keeps a foreign origin foreign", async () => {
		expect(await upgrade("/ws?ticket=fedcba9876543210", "http://localhost:1", "token=s")).toBe(403);
		const [r] = seen("/ws?ticket=fedcba9876543210");
		expect(r?.origin).toBe("http://localhost:1");
		expect(originMatchesHost(r)).toBe(false);
	});

	it("keeps the page's Host on API and device verification calls", async () => {
		expect(await send("POST", "/api/mcp/client", { origin: `http://localhost:${vitePort}` })).toBe(200);
		expect(await send("POST", "/oauth2/device/verify", { origin: `http://localhost:${vitePort}` })).toBe(200);
		for (const url of ["/api/mcp/client", "/oauth2/device/verify"]) {
			const [r] = seen(url);
			expect(r, `${url} reached the gateway`).toBeDefined();
			expect(originMatchesHost(r), `${url}: Host ${r.host} must match Origin ${r.origin}`).toBe(true);
		}
	});

	it("forwards the Client Delegation POST to the gateway", async () => {
		const url = "/v1/responses";
		expect(await send("POST", url, { origin: `http://localhost:${vitePort}` })).toBe(200);
		const [r] = seen(url);
		expect(r).toBeDefined();
		expect(originMatchesHost(r)).toBe(true);
	});

	it("forwards Live signaling and documented custom voice management methods", async () => {
		for (const [method, path] of [
			["POST", "/openai/v1/live/sessions"],
			["POST", "/openai/v1/live/sessions/sess_test/fork"],
			["POST", "/openai/v1/audio/voices"],
			["GET", "/bifrost/live/voices"],
			["POST", "/bifrost/live/voices"],
			["DELETE", "/openai/v1/audio/voices/voice_test"],
		]) {
			expect(await send(method, path)).toBe(200);
			expect(seen(path).some((request) => request.method === method)).toBe(true);
		}
	});
	it("leaves paths the UI does not call on Vite, answering promptly", async () => {
		for (const [method, url] of [
			["GET", "/oauth2/device/verify"],
			["GET", "/v1/responses"],
			["GET", "/openai/v1/live/sessions"],
			["GET", "/openai/v1/live/sessions/sess_test/fork"],
			["GET", "/openai/v1/audio/voices"],
			["DELETE", "/bifrost/live/voices"],
			["GET", "/openai/v1/audio/voices/voice_test"],
			["POST", "/v1/responses/unknown"],
			["GET", "/oauth2/unknown"],
			["POST", "/oauth2/token"],
			["GET", "/ws/extra"],
			["GET", "/wsx"],
			["GET", "/ws?other=1"],
		] as const) {
			const started = Date.now();
			const status = await send(method, url);
			expect(status, `${method} ${url} answered`).not.toBe(0);
			expect(Date.now() - started, `${method} ${url} answered promptly`).toBeLessThan(1500);
			expect(
				seen(url).filter((r) => r.method === method),
				`${method} ${url} must not reach the gateway`,
			).toHaveLength(0);
		}
	});
});