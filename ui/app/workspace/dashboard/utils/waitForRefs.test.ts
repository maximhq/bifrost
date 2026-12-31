import type { RefObject } from "react";
import { describe, expect, it } from "vitest";
import { waitForAttachedRefs } from "./waitForRefs";

const tick = () => new Promise<void>((r) => setTimeout(r, 5));

describe("waitForAttachedRefs", () => {
	it("waits past React's lazy retry delay until every ref attaches", async () => {
		const overview: RefObject<object | null> = { current: {} };
		const mcp: RefObject<object | null> = { current: null };
		// A lazy tab that suspended once retries ~300 ms after its fallback commits.
		setTimeout(() => {
			mcp.current = {};
		}, 320);
		await expect(waitForAttachedRefs({ overview, mcp }, { timeoutMs: 2000, wait: tick })).resolves.toBeUndefined();
		expect(mcp.current).not.toBeNull();
	});

	it("rejects naming every tab still missing when the timeout passes", async () => {
		const refs = { overview: { current: {} }, mcp: { current: null }, rankings: { current: null } };
		await expect(waitForAttachedRefs(refs, { timeoutMs: 30, wait: tick })).rejects.toThrow(/mcp, rankings/);
	});
});