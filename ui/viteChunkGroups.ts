export interface ModuleGraphNode {
	importedIds: readonly string[];
	dynamicallyImportedIds: readonly string[];
}

export type GetModule = (id: string) => ModuleGraphNode | null;

// The TanStack Router plugin splits each route's component into a virtual module of its own.
const WORKSPACE_LAYOUT = /[\\/]app[\\/]workspace[\\/]layout\.tsx\?tsr-split=component$/;

/** staticClosure returns every module a browser must have before the root module can run. */
export function staticClosure(root: string, getModule: GetModule): Set<string> {
	const seen = new Set<string>();
	const stack = [root];
	for (let id = stack.pop(); id !== undefined; id = stack.pop()) {
		if (seen.has(id)) continue;
		seen.add(id);
		stack.push(...(getModule(id)?.importedIds ?? []));
	}
	return seen;
}

/**
 * chunkGroupOf returns the function that names a module's chunk:
 * - "entry" for what main.tsx imports, which every page needs.
 * - "shell" for what the workspace layout adds to that, which every dashboard page needs.
 * - null for the rest, which the bundler splits on its own.
 *
 * On its own, the bundler makes one chunk per distinct set of pages that share a module. That cut the
 * shell into more than 130 files, most under 2 KB, and an HTTP/1.1 browser fetches six at a time.
 *
 * Both groups hold what their pages already loaded, plus every lucide-react icon the UI uses: importing
 * one icon reaches the package's index, which imports them all. That adds 4-5 KB (Brotli) to a page.
 * Leaving icons to the bundler saves those, but adds 5 to 11 small files to each dashboard page.
 */
export function chunkGroupOf(mainId: string, getModule: GetModule): (id: string) => "entry" | "shell" | null {
	// Module ids have forward slashes on every platform. A path built on Windows does not.
	const entry = staticClosure(mainId.replaceAll("\\", "/"), getModule);
	const layout = [...entry].flatMap((id) => getModule(id)?.dynamicallyImportedIds ?? []).find((id) => WORKSPACE_LAYOUT.test(id));
	if (!layout) throw new Error("chunk groups: the workspace layout is not reachable from the entry, update WORKSPACE_LAYOUT");
	const shell = staticClosure(layout, getModule);
	return (id) => {
		if (entry.has(id)) return "entry";
		return shell.has(id) ? "shell" : null;
	};
}