import { describe, expect, it } from "vitest";
import { serverClockOffset } from "./date";

describe("serverClockOffset", () => {
	it("is the gateway's Date header minus the browser's clock at the response", () => {
		const local = Date.UTC(2026, 10, 12, 10, 13, 0);
		expect(serverClockOffset("Thu, 12 Nov 2026 10:10:00 GMT", local)).toBe(-180_000);
	});
	it("is zero without a readable Date header", () => {
		expect(serverClockOffset(null, Date.now())).toBe(0);
		expect(serverClockOffset("not a date", Date.now())).toBe(0);
	});
});