import { describe, expect, it } from "vitest";
import { permittedContentSearch } from "./logContentSearch";

describe("permittedContentSearch", () => {
	it("keeps the content search for a caller who may read log content", () => {
		expect(permittedContentSearch("hello", true)).toBe("hello");
	});

	it("drops a content search from the URL for a caller who may not read log content", () => {
		expect(permittedContentSearch("hello", false)).toBe("");
	});

	it("leaves an empty search empty", () => {
		expect(permittedContentSearch("", true)).toBe("");
		expect(permittedContentSearch(undefined, false)).toBe("");
	});
});