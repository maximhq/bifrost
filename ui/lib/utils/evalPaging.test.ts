import { describe, expect, it } from "vitest";
import { hasMorePages } from "./evalPaging";

describe("hasMorePages", () => {
	it("continues while rows are left", () => {
		expect(hasMorePages(200, 450, 200)).toBe(true);
		expect(hasMorePages(400, 450, 200)).toBe(true);
	});

	it("stops once every row is read", () => {
		expect(hasMorePages(450, 450, 50)).toBe(false);
		expect(hasMorePages(0, 0, 0)).toBe(false);
	});

	it("stops on an empty page even when the total is ahead", () => {
		expect(hasMorePages(200, 450, 0)).toBe(false);
	});
});