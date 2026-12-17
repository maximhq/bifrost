import { readdirSync, readFileSync, statSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";
import { pollWhileVisible } from "./polling";

const UI_ROOT = path.resolve(__dirname, "../..");
const SKIP = new Set(["node_modules", "out", "dist", ".git", "enterprise"]);

function sourceFiles(dir: string): string[] {
	return readdirSync(dir).flatMap((name) => {
		if (SKIP.has(name)) return [];
		const full = path.join(dir, name);
		if (statSync(full).isDirectory()) return sourceFiles(full);
		return /\.tsx?$/.test(name) && !/\.test\.tsx?$/.test(name) ? [full] : [];
	});
}

describe("pollWhileVisible", () => {
	it("pauses a polling query in a hidden tab and refetches it when the tab comes back", () => {
		expect(pollWhileVisible(5000)).toEqual({ pollingInterval: 5000, skipPollingIfUnfocused: true, refetchOnFocus: true });
	});

	it("does not refetch on focus a query whose polling is off on purpose, such as while an edit sheet is open", () => {
		expect(pollWhileVisible(0)).toEqual({ pollingInterval: 0, skipPollingIfUnfocused: true, refetchOnFocus: false });
	});
});

describe("query polling options", () => {
	// Set by hand, refetchOnFocus drifts from the poll: a query paused for an open edit sheet, or
	// with live updates off, would still refetch on focus and reset what the user is doing.
	it("all come from pollWhileVisible", () => {
		const handSet: string[] = [];
		let files = 0;
		for (const dir of ["app", "components", "hooks", "lib"]) {
			for (const file of sourceFiles(path.join(UI_ROOT, dir))) {
				files++;
				if (file === path.join(UI_ROOT, "lib/store/polling.ts")) continue;
				const src = readFileSync(file, "utf8");
				for (const m of src.matchAll(/(skipPollingIfUnfocused|refetchOnFocus):/g)) {
					const line = src.slice(0, m.index).split("\n").length;
					handSet.push(`${path.relative(UI_ROOT, file)}:${line}`);
				}
			}
		}
		expect(files).toBeGreaterThan(0);
		expect(handSet).toEqual([]);
	});
});