import { afterEach, describe, expect, it, vi } from "vitest";
import { getApiBaseUrl, getEndpointUrl, getExampleBaseUrl, getWebSocketUrl } from "./port";

/** Stubs a production `window` at https://abc.com with the injected base path. */
function stubWindow(basePath: string | undefined) {
	vi.stubGlobal("window", {
		__BIFROST_BASE_PATH__: basePath,
		location: { protocol: "https:", host: "abc.com", port: "", pathname: "/", search: "" },
	});
}

/** Stubs the Vite dev server page at http://localhost:3000 (no base path is injected there). */
function stubDevWindow() {
	vi.stubEnv("NODE_ENV", "development");
	vi.stubGlobal("window", {
		location: { protocol: "http:", host: "localhost:3000", port: "3000", pathname: "/", search: "" },
	});
}

afterEach(() => {
	vi.unstubAllGlobals();
	vi.unstubAllEnvs();
});

describe("port URLs", () => {
	it("stay at the root without a base path", () => {
		stubWindow(undefined);
		expect(getApiBaseUrl()).toBe("/api");
		expect(getWebSocketUrl("/ws")).toBe("wss://abc.com/ws");
		expect(getExampleBaseUrl()).toBe("https://abc.com");
		expect(getEndpointUrl("/api/version")).toBe("/api/version");
	});

	it("carry the base path when one is injected", () => {
		stubWindow("/bifrost");
		expect(getApiBaseUrl()).toBe("/bifrost/api");
		expect(getWebSocketUrl("/ws")).toBe("wss://abc.com/bifrost/ws");
		expect(getExampleBaseUrl()).toBe("https://abc.com/bifrost");
		expect(getEndpointUrl("/api/version")).toBe("/bifrost/api/version");
	});

	// The dev dashboard must reach the gateway through the Vite proxy on its own origin, so the
	// browser sends Sec-Fetch-Site: same-origin. A direct call to localhost:8080 is a same-site
	// cross-origin request, which the gateway refuses for cookie-authenticated writes.
	it("stay on the page's own origin in development", () => {
		stubDevWindow();
		expect(getApiBaseUrl()).toBe("/api");
		expect(getWebSocketUrl("/ws")).toBe("ws://localhost:3000/ws");
		expect(getEndpointUrl("/api/version")).toBe("/api/version");
		expect(getEndpointUrl("/oauth2/device/verify")).toBe("/oauth2/device/verify");
	});

	it("keep pointing examples at the gateway in development", () => {
		stubDevWindow();
		expect(getExampleBaseUrl()).toBe("http://localhost:8080");
	});
});