import { describe, expect, it } from "vitest";

import { hasTimeFilterSubItems, preserveTimeFilters, selectTimeFilterSearch } from "@/components/navigation/navItem";
import { mergeExpandedItems, readSidebarOpenCookie } from "./sidebar.utils";

describe("readSidebarOpenCookie", () => {
	it("returns the persisted collapsed state", () => {
		expect(readSidebarOpenCookie("theme=dark; sidebar_state=false", true)).toBe(false);
	});

	it("returns the persisted expanded state", () => {
		expect(readSidebarOpenCookie("sidebar_state=true; theme=dark", false)).toBe(true);
	});

	it("falls back when the cookie is missing", () => {
		expect(readSidebarOpenCookie("theme=dark", true)).toBe(true);
		expect(readSidebarOpenCookie("", false)).toBe(false);
	});

	it("falls back on an unexpected value", () => {
		expect(readSidebarOpenCookie("sidebar_state=maybe", true)).toBe(true);
	});

	it("does not match a cookie whose name only ends with sidebar_state", () => {
		expect(readSidebarOpenCookie("other_sidebar_state=false", true)).toBe(true);
	});
});

describe("mergeExpandedItems", () => {
	it("adds every id from a one-shot iterable such as a generator", () => {
		function* ids() {
			yield "observability";
			yield "governance";
		}
		const next = mergeExpandedItems(new Set(["models"]), ids());
		expect([...next].sort()).toEqual(["governance", "models", "observability"]);
	});

	it("returns the exact same Set instance when all ids are already expanded", () => {
		const prev = new Set(["observability", "governance"]);
		const next = mergeExpandedItems(prev, ["observability"]);
		expect(next).toBe(prev);
	});

	it("returns the exact same Set instance when adding an empty set", () => {
		const prev = new Set(["observability"]);
		expect(mergeExpandedItems(prev, [])).toBe(prev);
	});

	it("returns a new Set with missing ids added without mutating prev", () => {
		const prev = new Set(["observability"]);
		const next = mergeExpandedItems(prev, ["observability", "governance"]);
		expect(next).not.toBe(prev);
		expect(prev.has("governance")).toBe(false);
		expect(Array.from(next)).toEqual(["observability", "governance"]);
	});
});

describe("selectTimeFilterSearch", () => {
	it("returns empty string on pages outside TimeFilterPages regardless of query params", () => {
		expect(selectTimeFilterSearch("/workspace/providers", "?period=1h&offset=25")).toBe("");
		expect(selectTimeFilterSearch("/workspace/config/security", "?start_time=100&end_time=200")).toBe("");
	});

	it("ignores non-time query params on time-filter pages so pagination/filters do not change the result", () => {
		const a = selectTimeFilterSearch("/workspace/logs", "?period=1h&offset=0&limit=50&providers=openai");
		const b = selectTimeFilterSearch("/workspace/logs", "?period=1h&offset=50&limit=50&selected_log=abc");
		expect(a).toBe("period=1h");
		expect(b).toBe(a);
	});

	it("preserves explicit start_time and end_time on time-filter pages", () => {
		const result = selectTimeFilterSearch("/workspace/dashboard", "?start_time=1000&end_time=2000&tab=overview");
		expect(result).toBe("start_time=1000&end_time=2000");
		expect(preserveTimeFilters("/workspace/logs", "/workspace/logs", "/workspace/dashboard", result)).toBe(
			"/workspace/logs?start_time=1000&end_time=2000",
		);
	});

	it("identifies whether a nav group contains time-filter subitems", () => {
		expect(hasTimeFilterSubItems({ subItems: [{ url: "/workspace/logs" }] as never })).toBe(true);
		expect(hasTimeFilterSubItems({ subItems: [{ url: "/workspace/providers" }] as never })).toBe(false);
		expect(hasTimeFilterSubItems({})).toBe(false);
	});
});