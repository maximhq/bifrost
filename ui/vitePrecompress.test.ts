import { randomBytes } from "node:crypto";
import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import zlib from "node:zlib";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { precompressFile, shouldPrecompress } from "./vitePrecompress";

let dir = "";

beforeEach(async () => {
	dir = await fs.mkdtemp(path.join(os.tmpdir(), "precompress-"));
});

afterEach(async () => {
	await fs.rm(dir, { recursive: true, force: true });
});

describe("shouldPrecompress", () => {
	it("takes text assets at or above the size floor", () => {
		expect(shouldPrecompress("assets/index-abc.js", 1024)).toBe(true);
		expect(shouldPrecompress("assets/index-abc.css", 4096)).toBe(true);
		expect(shouldPrecompress("images/logo.svg", 2048)).toBe(true);
	});

	it("skips small files, HTML and binary assets", () => {
		expect(shouldPrecompress("assets/tiny.js", 1023)).toBe(false);
		expect(shouldPrecompress("index.html", 100_000)).toBe(false);
		expect(shouldPrecompress("fonts/geist.woff2", 100_000)).toBe(false);
		expect(shouldPrecompress("logo.webp", 100_000)).toBe(false);
	});
});

describe("precompressFile", () => {
	it("writes Brotli and gzip copies that decode to the original", async () => {
		const file = path.join(dir, "chunk.js");
		const body = Buffer.from("export const greeting = 'hello';\n".repeat(200));
		await fs.writeFile(file, body);

		const written = await precompressFile(file);

		expect(written.map((w) => w.encoding)).toEqual(["br", "gzip"]);
		expect(zlib.brotliDecompressSync(await fs.readFile(file + ".br")).equals(body)).toBe(true);
		expect(zlib.gunzipSync(await fs.readFile(file + ".gz")).equals(body)).toBe(true);
		for (const w of written) expect(w.size).toBeLessThan(body.length);
	});

	it("writes nothing for a file it skips", async () => {
		const file = path.join(dir, "index.html");
		await fs.writeFile(file, "<html>".repeat(1000));

		expect(await precompressFile(file)).toEqual([]);
		await expect(fs.stat(file + ".br")).rejects.toThrow();
	});

	it("keeps no copy that is not smaller than the original", async () => {
		const file = path.join(dir, "random.js");
		// Random bytes do not compress, so neither copy comes out smaller.
		await fs.writeFile(file, randomBytes(2048));

		const written = await precompressFile(file);

		expect(written).toEqual([]);
		await expect(fs.stat(file + ".gz")).rejects.toThrow();
	});
});