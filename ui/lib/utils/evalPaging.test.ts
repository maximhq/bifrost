import { describe, expect, it } from "vitest";
import { appendNewRows, hasMorePages, readAllPages } from "./evalPaging";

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
describe("appendNewRows", () => {
	it("adds only rows not read yet, so a row that moved to the next page is listed once", () => {
		const all = [{ id: "a" }, { id: "b" }];
		const seen = new Set(["a", "b"]);
		appendNewRows(all, seen, [{ id: "b" }, { id: "c" }]);
		expect(all.map((row) => row.id)).toEqual(["a", "b", "c"]);
		expect(seen.size).toBe(3);
	});

	it("leaves the list as it is when a page holds nothing new", () => {
		const all = [{ id: "a" }];
		appendNewRows(all, new Set(["a"]), [{ id: "a" }]);
		expect(all).toEqual([{ id: "a" }]);
	});
});
describe("readAllPages", () => {
	it("advances the offset by the raw page length, so a repeated row neither stalls nor skips rows", async () => {
		const pages = [
			{ rows: [{ id: "a" }, { id: "b" }], total: 5 },
			{ rows: [{ id: "b" }, { id: "c" }], total: 5 },
			{ rows: [{ id: "d" }], total: 5 },
		];
		const offsets: number[] = [];
		const result = await readAllPages<{ id: string }, string>(async (offset) => {
			offsets.push(offset);
			return pages[offsets.length - 1];
		});
		expect(offsets).toEqual([0, 2, 4]);
		expect(result).toEqual({ data: [{ id: "a" }, { id: "b" }, { id: "c" }, { id: "d" }] });
	});

	it("returns a later page's error alone, without the rows read before it", async () => {
		let calls = 0;
		const result = await readAllPages<{ id: string }, string>(async () => {
			calls++;
			return calls === 1 ? { rows: [{ id: "a" }], total: 2 } : { error: "boom" };
		});
		expect(result).toEqual({ error: "boom" });
	});
});