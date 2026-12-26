import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

const SCRIPT = path.resolve(__dirname, "thirdPartyLicenses.mjs");

let root: string;

type LockEntry = { version?: string; dev?: boolean; optional?: boolean; peer?: boolean; link?: boolean };

function write(file: string, content: string | object) {
	const target = path.join(root, file);
	fs.mkdirSync(path.dirname(target), { recursive: true });
	fs.writeFileSync(target, typeof content === "string" ? content : `${JSON.stringify(content, null, 2)}\n`);
}

// Installs a package under the given node_modules location and returns its lockfile entry.
function install(location: string, manifest: object, files: Record<string, string> = {}, entry: LockEntry = {}) {
	write(`${location}/package.json`, manifest);
	for (const [name, text] of Object.entries(files)) {
		write(`${location}/${name}`, text);
	}
	return [location, entry] as const;
}

function lock(entries: (readonly [string, LockEntry])[]) {
	write("package-lock.json", { name: "ui", lockfileVersion: 3, packages: { "": { name: "ui" }, ...Object.fromEntries(entries) } });
}

function run() {
	const out = path.join(root, "out", "ui-licenses.txt");
	const result = spawnSync("node", [SCRIPT, out], { env: { ...process.env, THIRD_PARTY_LICENSES_ROOT: root }, encoding: "utf8" });
	return { status: result.status, stderr: result.stderr, text: fs.existsSync(out) ? fs.readFileSync(out, "utf8") : "" };
}

beforeEach(() => {
	root = fs.mkdtempSync(path.join(os.tmpdir(), "third-party-licenses-"));
});

afterEach(() => {
	fs.rmSync(root, { recursive: true, force: true });
});

describe("thirdPartyLicenses", () => {
	it("lists production packages with their license files and leaves dev packages out", () => {
		lock([
			install(
				"node_modules/alpha",
				{ name: "alpha", version: "1.2.3", license: "MIT" },
				{ LICENSE: "ALPHA LICENSE TEXT\n", "NOTICE.md": "ALPHA NOTICE TEXT\n" },
			),
			install(
				"node_modules/@scope/beta",
				{ name: "@scope/beta", version: "0.4.0", license: "BSD-3-Clause" },
				{ "LICENCE.txt": "BETA LICENCE TEXT\r\n" },
			),
			install(
				"node_modules/devtool",
				{ name: "devtool", version: "9.0.0", license: "MIT" },
				{ LICENSE: "DEVTOOL LICENSE TEXT\n" },
				{ dev: true },
			),
		]);

		const result = run();

		expect(result.status, result.stderr).toBe(0);
		expect(result.text).toContain("2 packages, taken from the production dependency tree");
		expect(result.text).toContain("alpha 1.2.3\n");
		expect(result.text).toContain("License: MIT");
		expect(result.text).toContain("[LICENSE]\nALPHA LICENSE TEXT");
		expect(result.text).toContain("[NOTICE.md]\nALPHA NOTICE TEXT");
		expect(result.text).toContain("@scope/beta 0.4.0\n");
		expect(result.text).toContain("[LICENCE.txt]\nBETA LICENCE TEXT\n");
		expect(result.text).not.toContain("\r");
		expect(result.text).not.toContain("devtool");
		expect(result.text.indexOf("@scope/beta 0.4.0")).toBeLessThan(result.text.indexOf("alpha 1.2.3"));
	});

	it("lists a dev package whose output is bundled into the dashboard", () => {
		lock([
			install(
				"node_modules/tailwindcss",
				{ name: "tailwindcss", version: "4.0.0", license: "MIT" },
				{ LICENSE: "TAILWIND LICENSE TEXT\n" },
				{ dev: true },
			),
			install(
				"node_modules/host/node_modules/tailwindcss",
				{ name: "tailwindcss", version: "3.0.0", license: "MIT" },
				{ LICENSE: "NESTED\n" },
				{ dev: true },
			),
		]);

		const result = run();

		expect(result.status, result.stderr).toBe(0);
		expect(result.text).toContain("tailwindcss 4.0.0\n");
		expect(result.text).toContain("TAILWIND LICENSE TEXT");
		expect(result.text).not.toContain("tailwindcss 3.0.0");
	});

	it("lists a package installed at two locations once and keeps distinct versions apart", () => {
		lock([
			install("node_modules/alpha", { name: "alpha", version: "1.0.0", license: "MIT" }, { LICENSE: "ALPHA ONE\n" }),
			install("node_modules/host/node_modules/alpha", { name: "alpha", version: "1.0.0", license: "MIT" }, { LICENSE: "ALPHA ONE\n" }),
			install("node_modules/other/node_modules/alpha", { name: "alpha", version: "2.0.0", license: "MIT" }, { LICENSE: "ALPHA TWO\n" }),
		]);

		const result = run();

		expect(result.status, result.stderr).toBe(0);
		expect(result.text.split("alpha 1.0.0\n").length - 1).toBe(1);
		expect(result.text).toContain("alpha 2.0.0\n");
		expect(result.text).toContain("ALPHA TWO");
	});

	it("records the declared license when a package ships no license file", () => {
		lock([
			install("node_modules/bare", {
				name: "bare",
				version: "3.1.0",
				license: "ISC",
				author: { name: "Bare Author" },
				repository: { url: "https://example.test/bare" },
			}),
		]);

		const result = run();

		expect(result.status, result.stderr).toBe(0);
		expect(result.text).toContain("bare 3.1.0\n");
		expect(result.text).toContain("License: ISC");
		expect(result.text).toContain("Author: Bare Author");
		expect(result.text).toContain("Source: https://example.test/bare");
		expect(result.text).toContain("The package ships no license file.");
	});

	it("fails when a package has neither a license file nor a license field", () => {
		lock([install("node_modules/unknown", { name: "unknown", version: "0.0.1" })]);

		const result = run();

		expect(result.status).toBe(1);
		expect(result.stderr).toContain("unknown@0.0.1 has no license file and no license field");
		expect(result.text).toBe("");
	});

	it("fails when a required package is not installed and skips optional ones that are absent", () => {
		lock([
			install("node_modules/alpha", { name: "alpha", version: "1.0.0", license: "MIT" }, { LICENSE: "ALPHA\n" }),
			["node_modules/native-linux", { version: "1.0.0", optional: true }],
			["node_modules/linked", { link: true }],
		]);
		expect(run().status).toBe(0);

		lock([["node_modules/gone", { version: "1.0.0" }]]);
		const result = run();

		expect(result.status).toBe(1);
		expect(result.stderr).toContain("node_modules/gone is in package-lock.json but not installed");
	});
});