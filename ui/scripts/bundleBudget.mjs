// Fails when a page needs more JavaScript, or more files, than its limit before it can render.
// Usage: npx vite build --manifest --outDir <dir> && node scripts/bundleBudget.mjs <dir>
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const ENTRY_ROUTE = /^app\/(.+)\/layout\.tsx\?tsr-split=component$/;

/**
 * Limits for one page's first load: JavaScript files, and their Brotli kilobytes. Raise one only with a reason in the pull request.
 * @type {{ default: { files: number, kb: number }, routes: Record<string, { files: number, kb: number }>, faviconBytes: number }}
 */
export const LIMITS = {
	default: { files: 55, kb: 450 },
	// Pages already past the default when the check was added, with about 5% to spare.
	routes: {
		"workspace/logs/connectors": { files: 60, kb: 450 },
		"workspace/mcp-registry/library": { files: 64, kb: 450 },
		"workspace/model-routers": { files: 62, kb: 455 },
		"workspace/model-routers/tree": { files: 64, kb: 520 },
	},
	faviconBytes: 10_000,
};

/** routeLoads lists each route with every JavaScript file its first load fetches, parent layouts included. */
export function routeLoads(manifest) {
	const routes = new Map();
	for (const key of Object.keys(manifest)) {
		const route = ENTRY_ROUTE.exec(key)?.[1];
		if (route) routes.set(route, key);
	}
	const entries = Object.keys(manifest).filter((key) => manifest[key].isEntry);
	return [...routes.keys()].sort().map((route) => {
		const layouts = [...routes].filter(([other]) => route === other || route.startsWith(`${other}/`)).map(([, key]) => key);
		const seen = new Set();
		const stack = [...entries, ...layouts];
		for (let key = stack.pop(); key !== undefined; key = stack.pop()) {
			if (seen.has(key)) continue;
			seen.add(key);
			stack.push(...(manifest[key].imports ?? []));
		}
		const files = new Set([...seen].map((key) => manifest[key].file).filter((file) => file.endsWith(".js")));
		return { route, files: [...files] };
	});
}

/** measure returns the measured size of every route, with `over` set on those past their limit. */
export function measure(manifest, sizeOf, limits = LIMITS) {
	return routeLoads(manifest).map(({ route, files }) => {
		const limit = limits.routes[route] ?? limits.default;
		const bytes = files.reduce((sum, file) => sum + sizeOf(file), 0);
		// Rounded up, so a page a few bytes over its limit does not print as being at it.
		const kb = Math.ceil(bytes / 1024);
		return { route, files: files.length, kb, limit, over: files.length > limit.files || bytes > limit.kb * 1024 };
	});
}

function main(outDir) {
	const manifest = JSON.parse(fs.readFileSync(path.join(outDir, ".vite/manifest.json"), "utf8"));
	// Files too small to precompress have no .br copy and are sent as they are.
	const sizeOf = (file) => {
		const compressed = path.join(outDir, `${file}.br`);
		return fs.statSync(fs.existsSync(compressed) ? compressed : path.join(outDir, file)).size;
	};
	const results = measure(manifest, sizeOf);
	if (results.length === 0) throw new Error("bundle budget: no routes in the manifest, update ENTRY_ROUTE");

	for (const { route, files, kb, limit, over } of results.toSorted((a, b) => b.kb - a.kb)) {
		console.log(`${over ? "OVER" : "ok  "} ${route.padEnd(48)} ${files}/${limit.files} files  ${kb}/${limit.kb} KB`);
	}
	const favicon = fs.statSync(path.join(outDir, "favicon.ico")).size;
	const faviconOver = favicon > LIMITS.faviconBytes;
	console.log(`${faviconOver ? "OVER" : "ok  "} favicon.ico ${favicon}/${LIMITS.faviconBytes} bytes`);
	if (faviconOver || results.some((result) => result.over)) {
		console.error(
			"\nA page loads more than its limit. Import the new code lazily, or raise the limit in scripts/bundleBudget.mjs and say why.",
		);
		process.exitCode = 1;
	}
}

if (process.argv[1] === fileURLToPath(import.meta.url)) main(process.argv[2] ?? "out");