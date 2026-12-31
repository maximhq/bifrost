import { describe, expect, it } from "vitest";
import { BUILT_URL_PREFIX_EXPR, hoistBuiltUrlBasePath, renderBuiltUrl } from "./builtUrl";

/** Evaluates the runtime expression Vite inlines for a JS-loaded chunk, against a stub window. */
function chunkUrl(win: Record<string, unknown>): string {
	const out = renderBuiltUrl("assets/page-abc.js", { hostType: "js" });
	if (typeof out !== "object" || !("runtime" in out)) throw new Error("expected a runtime expression");
	return new Function("window", `return ${out.runtime}`)(win);
}

describe("renderBuiltUrl", () => {
	it("prefixes JS-loaded chunks with the injected base path", () => {
		expect(chunkUrl({ __BIFROST_BASE_PATH__: "/bifrost" })).toBe("/bifrost/assets/page-abc.js");
	});

	it("loads chunks from the domain root when no base path is injected", () => {
		expect(chunkUrl({})).toBe("/assets/page-abc.js");
	});

	it("ignores a non-string global, such as an element clobbering window.__BIFROST_BASE_PATH__", () => {
		const clobbered = { toString: () => "https://evil.example.org" };
		expect(chunkUrl({ __BIFROST_BASE_PATH__: clobbered })).toBe("/assets/page-abc.js");
	});

	it("keeps CSS references relative and other hosts root-absolute", () => {
		expect(renderBuiltUrl("assets/font.woff2", { hostType: "css" })).toEqual({ relative: true });
		expect(renderBuiltUrl("assets/index.js", { hostType: "html" })).toBe("/assets/index.js");
	});
});

describe("hoistBuiltUrlBasePath", () => {
	it("hoists repeated base-path expressions to one module-local binding while preserving behaviour", () => {
		const chunk = `const deps=[${BUILT_URL_PREFIX_EXPR}+"/assets/a.js",${BUILT_URL_PREFIX_EXPR}+"/assets/b.js"];return deps;`;
		const hoisted = hoistBuiltUrlBasePath(chunk);
		expect(hoisted.length).toBeLessThan(chunk.length);
		expect(hoisted.match(/__BIFROST_BASE_PATH__/g)).toHaveLength(2);

		const run = (win: Record<string, unknown>) => new Function("window", hoisted)(win);
		expect(run({ __BIFROST_BASE_PATH__: "/bifrost" })).toEqual(["/bifrost/assets/a.js", "/bifrost/assets/b.js"]);
		expect(run({})).toEqual(["/assets/a.js", "/assets/b.js"]);
		expect(run({ __BIFROST_BASE_PATH__: { toString: () => "https://evil.example.org" } })).toEqual(["/assets/a.js", "/assets/b.js"]);
	});

	it("leaves chunks with zero or one occurrence untouched", () => {
		const single = `const url=${BUILT_URL_PREFIX_EXPR}+"/assets/a.js";`;
		expect(hoistBuiltUrlBasePath(single)).toBe(single);
		expect(hoistBuiltUrlBasePath("console.log(1);")).toBe("console.log(1);");
	});
});