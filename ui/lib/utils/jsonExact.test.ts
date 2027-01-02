import { describe, expect, it } from "vitest";
import { exactJSONNumbers, parseJSONExact, roundsWholeNumber } from "./jsonExact";

describe("roundsWholeNumber", () => {
	it("detects whole numbers that lose precision or serialize differently in IEEE-754", () => {
		expect(roundsWholeNumber("9007199254740993")).toBe(true);
		expect(roundsWholeNumber("-9007199254740993")).toBe(true);
		expect(roundsWholeNumber("1000000000000000128")).toBe(true);
		expect(roundsWholeNumber("9007199254740993.0")).toBe(true);
		expect(roundsWholeNumber("9007199254740993e0")).toBe(true);
		expect(roundsWholeNumber("90071992547409930e-1")).toBe(true);
		expect(roundsWholeNumber("12345678901234567890123")).toBe(true);
	});

	it("leaves safe integers, fractions, and large-exponent floats alone", () => {
		expect(roundsWholeNumber("9007199254740991")).toBe(false);
		expect(roundsWholeNumber("9007199254740992.0")).toBe(false);
		expect(roundsWholeNumber("0.5")).toBe(false);
		expect(roundsWholeNumber("100e-4")).toBe(false);
		expect(roundsWholeNumber("1e300")).toBe(false);
		expect(roundsWholeNumber("-0")).toBe(false);
		expect(roundsWholeNumber("not-a-number")).toBe(false);
	});
});

describe("parseJSONExact", () => {
	it("preserves exact digits for unsafe whole numbers while leaving normal values parsed", () => {
		expect(exactJSONNumbers).toBe(true);
		const parsed = parseJSONExact('{"id":9007199254740993,"ok":42,"nested":{"big":12345678901234567891}}') as {
			ok: number;
		};
		expect(parsed.ok).toBe(42);
		expect(JSON.stringify(parsed)).toBe('{"id":9007199254740993,"ok":42,"nested":{"big":12345678901234567891}}');
	});
});