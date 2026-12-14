import { describe, expect, it } from "vitest";
import type { TreeRoute } from "./constants";
import { computeFingerprint } from "./positionPersistence";

// route is a router as the tree draws it, with a long condition and two weighted targets.
const route = (i: number): TreeRoute => ({
	id: `2f6c1a7e-8d4b-4c2a-9e31-${String(i).padStart(12, "0")}`,
	name: `Router ${i}`,
	cel_expression: `headers["x-team"] == "team-${i}" && model == "gpt-4o" && params["region"] == "eu-west-1"`,
	targets: [
		{ provider: "openai", model: "gpt-4o", weight: 0.7 },
		{ provider: "azure", model: "gpt-4o", weight: 0.3 },
	],
	scope: "global",
	priority: i,
	enabled: true,
	chain: false,
});

describe("computeFingerprint", () => {
	const routes = Array.from({ length: 50 }, (_, i) => route(i));

	it("stays short however many routers there are, so the layout cookie stays under the browser's limit", () => {
		expect(computeFingerprint(routes).length).toBeLessThanOrEqual(16);
	});

	it("changes when anything the tree draws changes", () => {
		const fingerprint = computeFingerprint(routes);
		const edited = (i: number, change: Partial<TreeRoute>) => routes.map((r, j) => (j === i ? { ...r, ...change } : r));
		expect(computeFingerprint(edited(7, { targets: [{ provider: "openai", model: "gpt-4o", weight: 1 }] }))).not.toBe(fingerprint);
		expect(computeFingerprint(edited(7, { cel_expression: 'model == "gpt-4o"' }))).not.toBe(fingerprint);
		expect(computeFingerprint(edited(7, { enabled: false }))).not.toBe(fingerprint);
		expect(computeFingerprint(routes.slice(1))).not.toBe(fingerprint);
	});

	it("does not depend on the order the routers come in", () => {
		expect(computeFingerprint([...routes].reverse())).toBe(computeFingerprint(routes));
	});
});