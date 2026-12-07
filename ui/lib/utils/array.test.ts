import { describe, expect, it } from "vitest";
import { parseListWithRegexEntriesFromText } from "./array";

describe("parseListWithRegexEntriesFromText", () => {
	it("splits plain entries on commas", () => {
		expect(parseListWithRegexEntriesFromText(" x-tenant, x-user-id ,, ")).toEqual(["x-tenant", "x-user-id"]);
	});

	it("keeps a comma inside a regex entry's brackets", () => {
		expect(parseListWithRegexEntriesFromText("regex:x-a{1,3}, regex:x-[a,b](c|d,e), x-tenant")).toEqual([
			"regex:x-a{1,3}",
			"regex:x-[a,b](c|d,e)",
			"x-tenant",
		]);
	});

	it("ends a regex entry at a comma outside brackets and ignores escaped brackets", () => {
		expect(parseListWithRegexEntriesFromText("regex:x-\\{a, x-b")).toEqual(["regex:x-\\{a", "x-b"]);
	});

	it("round-trips the entries the sheet joins with a comma", () => {
		const entries = ["regex:x-a{1,3}", "authorization"];
		expect(parseListWithRegexEntriesFromText(entries.join(", "))).toEqual(entries);
	});

	it("treats a brace or parenthesis inside a regex character class as a literal", () => {
		expect(parseListWithRegexEntriesFromText("regex:x-[{(]a, x-secret, x-new")).toEqual(["regex:x-[{(]a", "x-secret", "x-new"]);
		expect(parseListWithRegexEntriesFromText("regex:x-[a,}]b, x-c")).toEqual(["regex:x-[a,}]b", "x-c"]);
	});

	it("keeps a POSIX class inside a character class in its entry", () => {
		expect(parseListWithRegexEntriesFromText("regex:x-[[:alpha:],]+, x-b")).toEqual(["regex:x-[[:alpha:],]+", "x-b"]);
	});

	it("keeps a negated POSIX class inside a character class in its entry", () => {
		expect(parseListWithRegexEntriesFromText("regex:x-[[:^alpha:],]+, x-b")).toEqual(["regex:x-[[:^alpha:],]+", "x-b"]);
	});

	it("reads [: as a plain class character when no letters-only POSIX class follows", () => {
		expect(parseListWithRegexEntriesFromText("regex:x-[[:], x-b, x-c:]")).toEqual(["regex:x-[[:]", "x-b", "x-c:]"]);
	});

	it("returns no entries for empty text", () => {
		expect(parseListWithRegexEntriesFromText("")).toEqual([]);
		expect(parseListWithRegexEntriesFromText(undefined)).toEqual([]);
	});
});