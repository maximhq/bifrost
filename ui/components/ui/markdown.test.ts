import { compile } from "@tailwindcss/node";
import { readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";

const MARKDOWN_CSS = path.resolve(__dirname, "markdown.css");
const GLOBALS_CSS = path.resolve(__dirname, "../../app/globals.css");

async function build(file: string, candidates: string[]): Promise<string> {
	const compiler = await compile(readFileSync(file, "utf8"), { base: path.dirname(file), onDependency: () => {} });
	return compiler.build(candidates);
}

// The layer order the main stylesheet fixes: its first `@layer a, b, c;` statement.
function layerOrder(css: string): string[] {
	const match = /@layer\s+([\w-]+(?:\s*,\s*[\w-]+)+)\s*;/.exec(css);
	return match ? match[1].split(",").map((s) => s.trim()) : [];
}

// Returns the names of the @layer blocks enclosing each rule whose selector is exactly `selector`.
function layersOf(css: string, selector: string): string[][] {
	const found: string[][] = [];
	const stack: string[] = [];
	let start = 0;
	for (let i = 0; i < css.length; i++) {
		const ch = css[i];
		if (ch === "{") {
			const prelude = css.slice(start, i).trim();
			if (prelude === selector) found.push(stack.filter((s) => s.startsWith("@layer")));
			stack.push(prelude);
			start = i + 1;
		} else if (ch === "}") {
			stack.pop();
			start = i + 1;
		} else if (ch === ";") {
			start = i + 1;
		}
	}
	return found;
}

describe("markdown.css", () => {
	it("puts its utilities in a layer below the main utilities, so a deferred .hidden never beats md:flex", async () => {
		// markdown.css loads after the main sheet, so a utility it repeats would win over the main
		// sheet's responsive variants at equal specificity unless its layer sorts before `utilities`.
		const order = layerOrder(await build(GLOBALS_CSS, []));
		expect(order).toContain("utilities");

		const layers = layersOf(await build(MARKDOWN_CSS, ["hidden"]), ".hidden");
		expect(layers.length).toBeGreaterThan(0);
		for (const enclosing of layers) {
			expect(enclosing).toHaveLength(1);
			const name = enclosing[0].replace(/^@layer\s+/, "");
			expect(order).toContain(name);
			expect(order.indexOf(name)).toBeLessThan(order.indexOf("utilities"));
		}
	});
});