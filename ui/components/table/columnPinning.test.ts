import { describe, expect, it } from "vitest";
import { visiblePinning } from "./columnPinning";

describe("visiblePinning", () => {
	it("leaves out the pinned columns that are hidden", () => {
		const pinning = { left: ["timestamp", "name"], right: ["cost"] };
		expect(visiblePinning(pinning, { timestamp: false })).toEqual({ left: ["name"], right: ["cost"] });
	});

	it("keeps every pinned column when none is hidden, and does not change the saved pins", () => {
		const pinning = { left: ["timestamp", "name"] };
		expect(visiblePinning(pinning, { name: true })).toEqual({ left: ["timestamp", "name"], right: [] });
		expect(pinning).toEqual({ left: ["timestamp", "name"] });
	});
});