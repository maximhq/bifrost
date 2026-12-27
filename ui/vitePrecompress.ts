import fs from "node:fs/promises";
import path from "node:path";
import { promisify } from "node:util";
import zlib from "node:zlib";
import type { Plugin } from "vite";

const brotli = promisify(zlib.brotliCompress);
const gzip = promisify(zlib.gzip);

// Text assets worth compressing. HTML is left out: the Go server rewrites the shell per
// request (base path, branding), so a stored compressed copy would be stale.
const COMPRESSIBLE = /\.(js|mjs|css|svg|json|txt|map|wasm)$/i;

// Below this size the encoding overhead outweighs the saving.
const MIN_SIZE = 1024;

export interface PrecompressedFile {
	encoding: "br" | "gzip";
	path: string;
	size: number;
}

/** shouldPrecompress reports whether a built file gets .br and .gz siblings. */
export function shouldPrecompress(fileName: string, size: number): boolean {
	return size >= MIN_SIZE && COMPRESSIBLE.test(fileName);
}

/**
 * precompressFile writes <file>.br and <file>.gz next to file, each only when it is smaller than
 * the original, and returns what it wrote.
 */
export async function precompressFile(file: string): Promise<PrecompressedFile[]> {
	const data = await fs.readFile(file);
	if (!shouldPrecompress(file, data.length)) return [];
	const [br, gz] = await Promise.all([
		brotli(data, {
			params: {
				[zlib.constants.BROTLI_PARAM_QUALITY]: zlib.constants.BROTLI_MAX_QUALITY,
				[zlib.constants.BROTLI_PARAM_SIZE_HINT]: data.length,
				[zlib.constants.BROTLI_PARAM_MODE]: zlib.constants.BROTLI_MODE_TEXT,
			},
		}),
		gzip(data, { level: zlib.constants.Z_BEST_COMPRESSION }),
	]);
	const written: PrecompressedFile[] = [];
	for (const [encoding, ext, body] of [
		["br", ".br", br],
		["gzip", ".gz", gz],
	] as const) {
		if (body.length >= data.length) continue;
		await fs.writeFile(file + ext, body);
		written.push({ encoding, path: file + ext, size: body.length });
	}
	return written;
}

/**
 * precompress writes Brotli and gzip copies of the built text assets, so the Go server can send
 * a stored compressed copy instead of compressing on each request.
 */
export function precompress(): Plugin {
	return {
		name: "bifrost-precompress",
		apply: "build",
		async writeBundle(options, bundle) {
			const dir = options.dir;
			if (!dir) return;
			const files = Object.keys(bundle).map((name) => path.join(dir, name));
			// Bound the concurrency: libuv's pool runs four compressions at a time anyway.
			const queue = [...files];
			const workers = Array.from({ length: 8 }, async () => {
				for (let file = queue.shift(); file; file = queue.shift()) {
					await precompressFile(file);
				}
			});
			await Promise.all(workers);
		},
	};
}