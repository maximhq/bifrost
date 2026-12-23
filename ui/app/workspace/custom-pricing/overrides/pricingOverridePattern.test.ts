import { describe, expect, it } from "vitest";

import { patternError, trimPricingPattern } from "./pricingOverridePattern";

describe("trimPricingPattern", () => {
	it.each([
		["", ""],
		["\t\u0085\u3000\n", ""],
		["\u0085\uFEFFmodel\uFEFF\u3000", "\uFEFFmodel\uFEFF"],
		["\u00A0*sonnet*\u2029", "*sonnet*"],
	])("trims only boundary whitespace in %j", (input, expected) => {
		expect(trimPricingPattern(input)).toBe(expected);
	});

	it("preserves long runs of interior whitespace", () => {
		const model = `model${" ".repeat(16_000)}name`;
		expect(trimPricingPattern(`\u0085${model}\u3000`)).toBe(model);
	});
});

describe("patternError", () => {
	it.each([
		["exact", "gpt-4o"],
		["exact", "\uFEFF"],
		["wildcard", "\u0085*sonnet*\u3000"],
		["wildcard", "gpt-4*"],
		["wildcard", "*-free"],
		["wildcard", "*sonnet*"],
		["wildcard", "*"],
	] as const)("accepts %s pattern %s", (matchType, pattern) => {
		expect(patternError(matchType, pattern)).toBeUndefined();
	});

	it.each([
		["exact", "\u0085", "Pattern is required"],
		["wildcard", "gpt-4*\uFEFF", "Wildcard (*) is only supported at the beginning, end, or both ends"],
		["exact", "gpt-*", "Exact pattern cannot contain *"],
		["wildcard", "gpt-4o", "Wildcard pattern must include * at the beginning, end, or both ends"],
		["wildcard", "gpt-*-mini", "Wildcard (*) is only supported at the beginning, end, or both ends"],
		["wildcard", "**-free", "Wildcard (*) is only supported at the beginning, end, or both ends"],
		["wildcard", "gpt-**", "Wildcard (*) is only supported at the beginning, end, or both ends"],
		["wildcard", "**", "Wildcard pattern must include at least one non-wildcard character"],
	] as const)("rejects %s pattern %s", (matchType, pattern, error) => {
		expect(patternError(matchType, pattern)).toBe(error);
	});
});