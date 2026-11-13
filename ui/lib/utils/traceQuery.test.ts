import { describe, expect, it } from "vitest";
import { isAllTime, validZoomWindow } from "./traceQuery";

describe("validZoomWindow", () => {
	it("accepts an ordered window inside the dates a browser can show", () => {
		expect(validZoomWindow(1_763_000_000, 1_763_000_060)).toBe(true);
	});

	it("refuses a window that is missing, reversed, empty, negative, or past the last valid date", () => {
		expect(validZoomWindow(null, 1_763_000_060)).toBe(false);
		expect(validZoomWindow(1_763_000_060, 1_763_000_000)).toBe(false);
		expect(validZoomWindow(1_763_000_000, 1_763_000_000)).toBe(false);
		expect(validZoomWindow(-5, 10)).toBe(false);
		// In seconds this is past 8.64e15 ms, where toISOString throws.
		expect(validZoomWindow(9_000_000_000_000, 9_000_000_000_060)).toBe(false);
		expect(validZoomWindow(Number.NaN, 10)).toBe(false);
	});
});
describe("isAllTime", () => {
	it("is true for All time without a zoom window", () => {
		expect(isAllTime("all", null, null)).toBe(true);
	});

	it("is false when a valid zoom window narrows All time", () => {
		expect(isAllTime("all", 1_763_000_000, 1_763_000_060)).toBe(false);
	});

	it("stays true when the window in the URL is rejected, as the selector shows All time", () => {
		expect(isAllTime("all", 200, 100)).toBe(true);
		expect(isAllTime("all", 200, null)).toBe(true);
	});

	it("is false for any other range", () => {
		expect(isAllTime("24h", null, null)).toBe(false);
	});
});