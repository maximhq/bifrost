import { describe, expect, it } from "vitest";
import { enterAuthToken, renameHeaderKeepingCleared, rowOrder, showsAddRow, switchAuthScheme, valueInputInTable } from "./headersTable";

describe("renameHeaderKeepingCleared", () => {
	const headers = { "X-Amz-Target": "Textract.Analyze*", "X-Kind": "poll" };

	it("keeps a cleared row in place with its value, so validation sees it instead of the entry vanishing", () => {
		expect(Object.entries(renameHeaderKeepingCleared(headers, 0, "", "Textract.Analyze*")!)).toEqual([
			["", "Textract.Analyze*"],
			["X-Kind", "poll"],
		]);
	});

	it("finishes a rename at the same position", () => {
		const cleared = renameHeaderKeepingCleared(headers, 0, "", "Textract.Analyze*")!;
		expect(Object.entries(renameHeaderKeepingCleared(cleared, 0, "X-Target", "Textract.Analyze*")!)).toEqual([
			["X-Target", "Textract.Analyze*"],
			["X-Kind", "poll"],
		]);
	});

	it("appends a name typed into the trailing empty row, and ignores clearing it", () => {
		expect(Object.entries(renameHeaderKeepingCleared(headers, 2, "X-New", "")!)).toEqual([
			["X-Amz-Target", "Textract.Analyze*"],
			["X-Kind", "poll"],
			["X-New", ""],
		]);
		expect(renameHeaderKeepingCleared(headers, 2, "", "")).toBe(headers);
	});

	it("refuses a second cleared row, which one object cannot hold", () => {
		const cleared = renameHeaderKeepingCleared(headers, 0, "", "Textract.Analyze*")!;
		expect(renameHeaderKeepingCleared(cleared, 1, "", "poll")).toBeUndefined();
	});
});
describe("showsAddRow", () => {
	it("hides the add row while a cleared row holds the empty name, so the two cannot overwrite each other", () => {
		const headers = { "X-Amz-Target": "Textract.Analyze*" };
		expect(showsAddRow(headers, true)).toBe(true);
		const cleared = renameHeaderKeepingCleared(headers, 0, "", "Textract.Analyze*")!;
		expect(showsAddRow(cleared, true)).toBe(false);
		// Callers without keepClearedNames never hold an "" entry for long, and keep their add row.
		expect(showsAddRow(cleared, false)).toBe(true);
	});
});
describe("valueInputInTable", () => {
	it("finds the row's value input in the table that holds the key input", () => {
		const own = { name: "own" } as unknown as HTMLInputElement;
		const selectors: string[] = [];
		const table = {
			querySelector: (selector: string) => {
				selectors.push(selector);
				return own;
			},
		};
		const from = { closest: (selector: string) => (selector === "table" ? table : null) } as unknown as HTMLElement;
		expect(valueInputInTable(from, 2)).toBe(own);
		expect(selectors).toEqual(['input[data-row="2"][data-column="value"]']);
	});

	it("finds nothing outside a table", () => {
		expect(valueInputInTable({ closest: () => null } as unknown as HTMLElement, 0)).toBeNull();
	});
});

describe("rowOrder", () => {
	it("keeps a row typed as an integer-like name in place, though a plain object lists it first", () => {
		const value = { include_usage: "true", "3": "x" };
		expect(Object.keys(value)).toEqual(["3", "include_usage"]);
		expect(rowOrder(value, ["include_usage", "3"])).toEqual(["include_usage", "3"]);
		// Renaming by display position renames the row the user is typing in, not the one the object lists there.
		expect(renameHeaderKeepingCleared(value, 1, "3d", "x", ["include_usage", "3"])).toEqual({ include_usage: "true", "3d": "x" });
	});

	it("drops removed names and appends new ones", () => {
		expect(rowOrder({ b: 1, c: 2 }, ["a", "b"])).toEqual(["b", "c"]);
	});
});
describe("switchAuthScheme", () => {
	it("re-prefixes the token for plain string rows", () => {
		expect(switchAuthScheme("Bearer abc", "Basic")).toBe("Basic abc");
		expect(switchAuthScheme("Bearer abc", "none")).toBe("abc");
		expect(switchAuthScheme("abc", "Bearer")).toBe("Bearer abc");
	});

	it("re-prefixes the token for SecretVar rows", () => {
		expect(switchAuthScheme({ value: "abc", ref: "" }, "Bearer")).toEqual({ value: "Bearer abc", ref: "" });
	});

	it("stores an empty value when no token has been typed, so a bare scheme cannot be saved", () => {
		expect(switchAuthScheme("", "Bearer")).toBe("");
		expect(switchAuthScheme({ value: "", ref: "" }, "Basic")).toEqual({ value: "", ref: "" });
	});
});
describe("enterAuthToken", () => {
	it("prefixes a typed token with the shown scheme", () => {
		expect(enterAuthToken("", "Bearer", "abc")).toEqual({ scheme: "Bearer", value: "Bearer abc" });
		expect(enterAuthToken({ value: "", ref: "" }, "Bearer", { value: "abc", ref: "" })).toEqual({
			scheme: "Bearer",
			value: { value: "Bearer abc", ref: "" },
		});
	});

	it("stores an empty value when the token is erased", () => {
		expect(enterAuthToken("Bearer a", "Bearer", "")).toEqual({ scheme: "Bearer", value: "" });
	});

	it("passes an env reference through unprefixed and resets the row to Raw", () => {
		const ref = { value: "", ref: "env.MY_TOKEN", type: "env" } as const;
		expect(enterAuthToken({ value: "Bearer e", ref: "" }, "Bearer", ref)).toEqual({ scheme: "none", value: ref });
	});
});