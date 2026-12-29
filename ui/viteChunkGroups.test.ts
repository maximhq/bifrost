import { describe, expect, it } from "vitest";
import { chunkGroupOf, type GetModule } from "./viteChunkGroups";

const LAYOUT = "/ui/app/workspace/layout.tsx?tsr-split=component";

/** graph builds a module lookup from "id: [static imports, dynamic imports]". */
function graph(modules: Record<string, [string[], string[]?]>): GetModule {
	return (id) => (modules[id] ? { importedIds: modules[id][0], dynamicallyImportedIds: modules[id][1] ?? [] } : null);
}

describe("chunkGroupOf", () => {
	const groupOf = chunkGroupOf(
		"main",
		graph({
			main: [["routeTree", "react"]],
			routeTree: [["router"], [LAYOUT, "logsPage"]],
			router: [["react"]],
			react: [[]],
			[LAYOUT]: [["sidebar", "react"], ["onboarding"]],
			sidebar: [["button", "sidebar"]],
			button: [["sidebar"]],
			onboarding: [["button"]],
			logsPage: [["table", "button"]],
			table: [[]],
		}),
	);

	it("puts what main.tsx imports in the entry chunk, even when the shell imports it too", () => {
		for (const id of ["main", "routeTree", "router", "react"]) expect(groupOf(id)).toBe("entry");
	});

	it("puts what only the workspace layout adds in the shell chunk, through import cycles", () => {
		for (const id of [LAYOUT, "sidebar", "button"]) expect(groupOf(id)).toBe("shell");
	});

	it("leaves page code and lazily imported shell code to the bundler", () => {
		for (const id of ["logsPage", "table", "onboarding"]) expect(groupOf(id)).toBeNull();
	});

	it("finds the entry from a Windows path", () => {
		const windows = chunkGroupOf(
			"C:\\ui\\app\\main.tsx",
			graph({ "C:/ui/app/main.tsx": [["react"], [LAYOUT]], react: [[]], [LAYOUT]: [[]] }),
		);
		expect(windows("react")).toBe("entry");
	});

	it("fails the build when the workspace layout cannot be found, instead of dropping the shell chunk", () => {
		expect(() => chunkGroupOf("main", graph({ main: [[]] }))).toThrow(/workspace layout/);
	});
});