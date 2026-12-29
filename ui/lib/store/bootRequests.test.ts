// @vitest-environment jsdom
import fs from "node:fs";
import path from "node:path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fetchWithBootRequests } from "./bootRequests";

const CONFIG = "/api/config?from_db=false";
const url = (p: string) => new URL(p, window.location.origin).href;
const network = vi.fn(async () => new Response("network"));

beforeEach(() => {
	network.mockClear();
	vi.stubGlobal("fetch", network);
});

afterEach(() => {
	delete window.__bifrostBootRequests;
	vi.unstubAllGlobals();
});

describe("fetchWithBootRequests", () => {
	const start = (response: Promise<Response>) => {
		window.__bifrostBootRequests = { [CONFIG]: response };
	};

	it("answers the first matching GET with the started request, and the next from the network", async () => {
		start(Promise.resolve(new Response("boot", { status: 401 })));
		const first = await fetchWithBootRequests(url(CONFIG));
		expect(first.status).toBe(401);
		expect(await first.text()).toBe("boot");
		expect(await (await fetchWithBootRequests(url(CONFIG))).text()).toBe("network");
		expect(network).toHaveBeenCalledTimes(1);
	});

	it("goes to the network for another query string", async () => {
		start(Promise.resolve(new Response("boot")));
		expect(await (await fetchWithBootRequests(url("/api/config?from_db=true"))).text()).toBe("network");
	});

	it("goes to the network when the request reads as another user", async () => {
		start(Promise.resolve(new Response("boot")));
		const response = await fetchWithBootRequests(url(CONFIG), { headers: { "X-Bifrost-View-As": "user-1" } });
		expect(await response.text()).toBe("network");
	});

	it("retries on the network when the started request failed", async () => {
		start(Promise.reject(new TypeError("network error")));
		expect(await (await fetchWithBootRequests(url(CONFIG))).text()).toBe("network");
	});

	it("drops the started requests once something is written", async () => {
		start(Promise.resolve(new Response("boot")));
		await fetchWithBootRequests(url("/api/config"), { method: "PUT", body: "{}" });
		expect(await (await fetchWithBootRequests(url(CONFIG))).text()).toBe("network");
	});
});

describe("index.html boot requests", () => {
	const html = fs.readFileSync(path.resolve(__dirname, "../../index.html"), "utf8");
	const script = [...html.matchAll(/<script>([\s\S]*?)<\/script>/g)].map((m) => m[1]).find((s) => s.includes("__bifrostBootRequests"))!;

	/** Runs the script as a page at pathname would and returns the URLs it requested. */
	function requestedAt(pathname: string, basePath?: string): string[] {
		const win: Record<string, unknown> = { fetch: network, __BIFROST_BASE_PATH__: basePath };
		new Function("window", "location", "fetch", script)(win, { pathname }, network);
		return Object.keys((win.__bifrostBootRequests as object) ?? {});
	}

	it("starts the core config on a dashboard page, and the provider list where the page shows it", () => {
		expect(requestedAt("/workspace/logs")).toEqual([CONFIG]);
		expect(requestedAt("/workspace/providers")).toEqual([CONFIG, "/api/providers"]);
		expect(requestedAt("/workspace/model-catalog/")).toEqual([CONFIG, "/api/providers"]);
	});

	it("requests under the base path", () => {
		expect(requestedAt("/bifrost/workspace/logs", "/bifrost")).toEqual([`/bifrost${CONFIG}`]);
	});

	it("requests nothing on pages that work without a session", () => {
		for (const page of ["/login", "/oauth/consent", "/workspace/mcp-sessions/auth", "/workspace/mcp-registry/oauth-callback"]) {
			expect(requestedAt(page), page).toEqual([]);
		}
	});
});