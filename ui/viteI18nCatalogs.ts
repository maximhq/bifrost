import fs from "node:fs";
import path from "node:path";
import type { Plugin } from "vite";
import { getAllChunks, sliceCatalogForChunk } from "./lib/i18n/catalogChunks";

const LOADERS_VIRTUAL_ID = "virtual:i18n-catalog-loaders";
const RESOLVED_LOADERS_ID = `\0${LOADERS_VIRTUAL_ID}`;
const CHUNK_VIRTUAL_PREFIX = "virtual:i18n-chunk/";
const RESOLVED_CHUNK_PREFIX = "\0i18n-chunk/";

// English common and shell catalogs are bundled in the entry chunk, and enterprise English
// catalogs are imported statically through @enterprise/lib/i18n/resources.
const EAGER_OSS_EN_NAMESPACES = new Set(["common", "shell"]);

interface CatalogSource {
	readonly lang: string;
	readonly namespace: string;
	readonly filePath: string;
}

function collectCatalogSources(uiRoot: string): Map<string, CatalogSource> {
	const sources = new Map<string, CatalogSource>();
	const roots: Array<{ dir: string; skipEnglish: boolean }> = [
		{ dir: path.join(uiRoot, "locales"), skipEnglish: false },
		{ dir: path.join(uiRoot, "app", "enterprise", "locales"), skipEnglish: true },
	];

	for (const { dir, skipEnglish } of roots) {
		if (!fs.existsSync(dir)) continue;
		for (const langEntry of fs.readdirSync(dir, { withFileTypes: true })) {
			const langDir = path.join(dir, langEntry.name);
			const isDir = langEntry.isDirectory() || (langEntry.isSymbolicLink() && safeIsDirectory(langDir));
			if (!isDir) continue;
			const lang = langEntry.name;
			if (skipEnglish && lang === "en") continue;
			for (const fileEntry of fs.readdirSync(langDir, { withFileTypes: true })) {
				if (!fileEntry.name.endsWith(".json")) continue;
				const namespace = fileEntry.name.slice(0, -5);
				if (!skipEnglish && lang === "en" && EAGER_OSS_EN_NAMESPACES.has(namespace)) continue;
				sources.set(`${lang}/${namespace}`, {
					lang,
					namespace,
					filePath: path.join(langDir, fileEntry.name),
				});
			}
		}
	}
	return sources;
}

function safeIsDirectory(target: string): boolean {
	try {
		return fs.statSync(target).isDirectory();
	} catch {
		return false;
	}
}

/**
 * Splits large locale JSON catalogs into per-chunk ES modules at build/load time without moving
 * or renaming the source JSON files. Works across `vite dev`, `vite build`, and `vitest`.
 */
export function i18nCatalogs(uiRoot: string): Plugin {
	// Map resolved virtual chunk ID -> { source, chunk } so load() serves each slice cleanly
	// and avoids Vite's built-in JSON plugin interfering with virtual IDs.
	const chunkMetaByResolvedId = new Map<string, { source: CatalogSource; chunk: string }>();
	const resolvedIdsByFile = new Map<string, Set<string>>();

	function refreshSources(): Map<string, CatalogSource> {
		chunkMetaByResolvedId.clear();
		resolvedIdsByFile.clear();
		const sources = collectCatalogSources(uiRoot);
		for (const source of sources.values()) {
			const realFile = fs.realpathSync(source.filePath);
			let fileIds = resolvedIdsByFile.get(realFile);
			if (!fileIds) {
				fileIds = new Set();
				resolvedIdsByFile.set(realFile, fileIds);
			}
			for (const chunk of getAllChunks(source.namespace)) {
				const resolvedId = `${RESOLVED_CHUNK_PREFIX}${source.lang}-${source.namespace}-${chunk}`;
				chunkMetaByResolvedId.set(resolvedId, { source, chunk });
				fileIds.add(resolvedId);
			}
		}
		return sources;
	}

	return {
		name: "bifrost-i18n-catalogs",
		enforce: "pre",
		resolveId(id) {
			if (id === LOADERS_VIRTUAL_ID) return RESOLVED_LOADERS_ID;
			if (id.startsWith(CHUNK_VIRTUAL_PREFIX)) {
				const rest = id.slice(CHUNK_VIRTUAL_PREFIX.length);
				return `${RESOLVED_CHUNK_PREFIX}${rest}`;
			}
			return null;
		},
		load(id) {
			if (id === RESOLVED_LOADERS_ID) {
				const sources = refreshSources();
				const entries: string[] = [];
				for (const source of [...sources.values()].sort((a, b) => `${a.lang}/${a.namespace}`.localeCompare(`${b.lang}/${b.namespace}`))) {
					for (const chunk of getAllChunks(source.namespace)) {
						const key = `${source.lang}/${source.namespace}/${chunk}`;
						const spec = `${CHUNK_VIRTUAL_PREFIX}${source.lang}-${source.namespace}-${chunk}`;
						entries.push(`\t${JSON.stringify(key)}: () => import(${JSON.stringify(spec)}).then((m) => m.default),`);
					}
				}
				return `export const catalogChunkLoaders = {\n${entries.join("\n")}\n};\n`;
			}
			if (id.startsWith(RESOLVED_CHUNK_PREFIX)) {
				if (chunkMetaByResolvedId.size === 0) refreshSources();
				const meta = chunkMetaByResolvedId.get(id);
				if (!meta) return null;
				this.addWatchFile(meta.source.filePath);
				const parsed = JSON.parse(fs.readFileSync(meta.source.filePath, "utf8")) as Record<string, unknown>;
				const slice = sliceCatalogForChunk(parsed, meta.source.namespace, meta.chunk);
				return `export default ${JSON.stringify(slice)};\n`;
			}
			return null;
		},
		handleHotUpdate(ctx) {
			if (!ctx.file.endsWith(".json")) return;
			let realFile = ctx.file;
			try {
				realFile = fs.realpathSync(ctx.file);
			} catch {
				// File may have been deleted; let Vite handle reload normally.
			}
			const affected = resolvedIdsByFile.get(realFile);
			if (!affected) return;
			const modules = [];
			for (const resolvedId of affected) {
				const mod = ctx.server.moduleGraph.getModuleById(resolvedId);
				if (mod) {
					ctx.server.moduleGraph.invalidateModule(mod);
					modules.push(mod);
				}
			}
			return modules;
		},
	};
}