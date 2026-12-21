/**
 * Vite's renderBuiltUrl hook (wired in vite.config.mts), kept here so it can be
 * unit tested.
 *
 * The server may be mounted under a path prefix chosen at runtime
 * (server.base_path). Chunks and assets loaded from JS resolve against the
 * prefix the Go server injects into the HTML shell as
 * window.__BIFROST_BASE_PATH__; CSS references stay relative to the stylesheet.
 * The shell's own tags are rewritten by the Go server (handlers/ui.go).
 *
 * The global is read only when it is a string. The server sets it only to a
 * validated path, and an element with id or name "__BIFROST_BASE_PATH__" (DOM
 * clobbering) would otherwise choose the origin chunks are loaded from.
 */
export const BUILT_URL_PREFIX_EXPR = `(typeof window.__BIFROST_BASE_PATH__=="string"?window.__BIFROST_BASE_PATH__:"")`;

export function renderBuiltUrl(filename: string, { hostType }: { hostType: "js" | "css" | "html" }) {
	if (hostType === "js") {
		return {
			runtime: `${BUILT_URL_PREFIX_EXPR}+${JSON.stringify(`/${filename}`)}`,
		};
	}
	if (hostType === "css") {
		return { relative: true };
	}
	return `/${filename}`;
}

const HOISTED_BASE_PATH_IDENT = "__bifrostBp";

/**
 * Hoists repeated renderBuiltUrl base-path checks (e.g. hundreds of entries in
 * __vite__mapDeps) to a single module-local binding so the runtime expression
 * is evaluated once per chunk instead of repeated on every asset path.
 */
export function hoistBuiltUrlBasePath(code: string): string {
	const first = code.indexOf(BUILT_URL_PREFIX_EXPR);
	if (first === -1) return code;
	const second = code.indexOf(BUILT_URL_PREFIX_EXPR, first + BUILT_URL_PREFIX_EXPR.length);
	if (second === -1 || code.includes(HOISTED_BASE_PATH_IDENT)) return code;
	return `const ${HOISTED_BASE_PATH_IDENT}=${BUILT_URL_PREFIX_EXPR};${code.replaceAll(BUILT_URL_PREFIX_EXPR, HOISTED_BASE_PATH_IDENT)}`;
}