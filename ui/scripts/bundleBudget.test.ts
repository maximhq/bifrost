import { describe, expect, it } from "vitest";
import { measure, routeLoads } from "./bundleBudget.mjs";

const layout = (route: string) => `app/${route}/layout.tsx?tsr-split=component`;
const manifest = {
	"app/main.tsx": { file: "assets/entry.js", isEntry: true, imports: ["_react.js"], dynamicImports: [layout("workspace")] },
	"_react.js": { file: "assets/react.js" },
	"_charts.js": { file: "assets/charts.js", imports: ["_react.js"] },
	"_lazy.js": { file: "assets/lazy.js" },
	"style.css": { file: "assets/style.css" },
	[layout("workspace")]: { file: "assets/shell.js", imports: ["_react.js", "style.css"] },
	[layout("workspace/logs")]: { file: "assets/logs.js", imports: ["_charts.js"], dynamicImports: ["_lazy.js"] },
	[layout("workspace/logs-archive")]: { file: "assets/archive.js" },
};
const route = (name: string) =>
	routeLoads(manifest)
		.find((entry) => entry.route === name)
		?.files.toSorted();

describe("bundle budget", () => {
	it("counts the entry, every parent layout and static imports once each", () => {
		expect(route("workspace/logs")).toEqual([
			"assets/charts.js",
			"assets/entry.js",
			"assets/logs.js",
			"assets/react.js",
			"assets/shell.js",
		]);
	});

	it("does not take a route with the same prefix for a parent", () => {
		expect(route("workspace/logs-archive")).not.toContain("assets/logs.js");
	});

	it("flags a route over its size or its file count, and honours a route's own limit", () => {
		const size = () => 10 * 1024;
		const over = (limits: Parameters<typeof measure>[2]) =>
			measure(manifest, size, limits)
				.filter((result) => result.over)
				.map((result) => result.route);
		expect(over({ default: { files: 5, kb: 50 }, routes: {}, faviconBytes: 0 })).toEqual([]);
		expect(over({ default: { files: 5, kb: 49 }, routes: {}, faviconBytes: 0 })).toEqual(["workspace/logs"]);
		expect(over({ default: { files: 4, kb: 50 }, routes: {}, faviconBytes: 0 })).toEqual(["workspace/logs"]);
		expect(over({ default: { files: 4, kb: 50 }, routes: { "workspace/logs": { files: 5, kb: 50 } }, faviconBytes: 0 })).toEqual([]);
	});

	it("flags a route one byte over its limit", () => {
		const limits = { default: { files: 5, kb: 50 }, routes: {}, faviconBytes: 0 };
		const logsOver = (extra: number) => {
			const size = (file: string) => 10 * 1024 + (file === "assets/logs.js" ? extra : 0);
			return measure(manifest, size, limits).find((result) => result.route === "workspace/logs")!;
		};
		expect(logsOver(0)).toMatchObject({ kb: 50, over: false });
		expect(logsOver(1)).toMatchObject({ kb: 51, over: true });
	});
});