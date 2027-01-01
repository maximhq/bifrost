import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { liveDocumentNavigation } from "./documentNavigation";

beforeEach(() => {
	vi.stubGlobal("window", { location: { origin: "https://bifrost.test" }, __BIFROST_BASE_PATH__: "/gateway" });
});

afterEach(() => vi.unstubAllGlobals());

describe("Live document permission boundary", () => {
	it("loads a new document on entry and exit, preserving the base path, search and hash", () => {
		expect(liveDocumentNavigation("/gateway/workspace/logs", "/workspace/live?foo=bar#media", false)).toBe(
			"/gateway/workspace/live?foo=bar#media",
		);
		expect(liveDocumentNavigation("/gateway/workspace/live", "/gateway/workspace/logs?tab=all", false)).toBe(
			"/gateway/workspace/logs?tab=all",
		);
	});

	it("does not reload the initial Live document, ordinary SPA navigation, or preloads", () => {
		expect(liveDocumentNavigation("/gateway/workspace/live", "/workspace/live/", false)).toBeUndefined();
		expect(liveDocumentNavigation("/gateway/workspace/logs", "/workspace/providers", false)).toBeUndefined();
		expect(liveDocumentNavigation("/gateway/workspace/logs", "/workspace/livestream", false)).toBeUndefined();
		expect(liveDocumentNavigation("/gateway/workspace/logs", "/workspace/live", true)).toBeUndefined();
	});

	it("works at the domain root", () => {
		vi.stubGlobal("window", { location: { origin: "https://bifrost.test" } });
		expect(liveDocumentNavigation("/workspace/live", "/workspace/logs", false)).toBe("/workspace/logs");
		expect(liveDocumentNavigation("/workspace/logs", "/workspace/live", false)).toBe("/workspace/live");
	});
});
