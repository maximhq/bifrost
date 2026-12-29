import fs from "node:fs";
import path from "node:path";
import { createInstance } from "i18next";
import { afterEach, describe, expect, it, vi } from "vitest";

import { ENTERPRISE_NAMESPACES, enterpriseResources } from "../../app/_fallbacks/enterprise/lib/i18n/resources";
import { getAllChunks, getChunkName, resolveSpecsToChunks, sliceCatalogForChunk, SPLIT_NAMESPACE_CHUNKS } from "./catalogChunks";

const EAGER_OSS_NAMESPACES = ["common", "shell"];
const LAZY_OSS_NAMESPACES = ["login", "observability", "models", "mcp", "governance", "config"];
const OSS_NAMESPACES = [...EAGER_OSS_NAMESPACES, ...LAZY_OSS_NAMESPACES];
const LOCALES_DIR = path.resolve(__dirname, "../../locales");
const otherLocales = fs
	.readdirSync(LOCALES_DIR, { withFileTypes: true })
	.filter((entry) => entry.isDirectory() && entry.name !== "en")
	.map((entry) => entry.name)
	.sort();

const readCatalog = (lang: string, ns: string) => JSON.parse(fs.readFileSync(path.join(LOCALES_DIR, lang, `${ns}.json`), "utf8"));

async function loadResourcesWith(enterprise: { namespaces: readonly string[]; en: object }) {
	vi.resetModules();
	vi.doMock("@enterprise/lib/i18n/resources", () => ({
		ENTERPRISE_NAMESPACES: enterprise.namespaces,
		enterpriseResources: { en: enterprise.en },
	}));
	return import("./resources");
}

afterEach(() => {
	vi.doUnmock("@enterprise/lib/i18n/resources");
	vi.resetModules();
});

describe("OSS enterprise fallback", () => {
	it("registers no namespaces and no English catalogs", () => {
		expect(ENTERPRISE_NAMESPACES).toEqual([]);
		expect(enterpriseResources).toEqual({ en: {} });
	});

	it("bundles only the eager English OSS namespaces", async () => {
		const { EAGER_NAMESPACES, NAMESPACES, resources } = await loadResourcesWith({ namespaces: [], en: {} });
		expect([...EAGER_NAMESPACES]).toEqual(EAGER_OSS_NAMESPACES);
		expect([...NAMESPACES]).toEqual(OSS_NAMESPACES);
		expect(Object.keys(resources)).toEqual(["en"]);
		expect(Object.keys(resources.en).sort()).toEqual([...EAGER_OSS_NAMESPACES].sort());
	});
});

describe("enterprise catalogs", () => {
	it("appends enterprise namespaces after the OSS ones and bundles their English", async () => {
		const agent = { title: "Agent sign-in" };
		const { EAGER_NAMESPACES, NAMESPACES, resources } = await loadResourcesWith({ namespaces: ["agent"], en: { agent } });
		expect([...EAGER_NAMESPACES]).toEqual([...EAGER_OSS_NAMESPACES, "agent"]);
		expect([...NAMESPACES]).toEqual([...OSS_NAMESPACES, "agent"]);
		expect((resources.en as Record<string, unknown>).agent).toEqual(agent);
	});
});

describe("loadCatalog", () => {
	it("loads lazy English OSS catalogs and every non-English OSS catalog from disk", async () => {
		const { loadCatalog } = await import("./resources");
		for (const ns of LAZY_OSS_NAMESPACES) expect(await loadCatalog("en", ns)).toEqual(readCatalog("en", ns));
		for (const lang of otherLocales) for (const ns of OSS_NAMESPACES) expect(await loadCatalog(lang, ns)).toEqual(readCatalog(lang, ns));
	});

	it("does not duplicate eager English catalogs in lazy loaders", async () => {
		const { loadCatalog } = await import("./resources");
		for (const ns of EAGER_OSS_NAMESPACES) await expect(loadCatalog("en", ns)).rejects.toThrow();
	});

	it("rejects a language or namespace that has no catalog", async () => {
		const { loadCatalog } = await import("./resources");
		await expect(loadCatalog("xx", "common")).rejects.toThrow();
		await expect(loadCatalog("ja", "nope")).rejects.toThrow();
	});
});

describe("catalog chunk splitting", () => {
	it("partitions every split catalog cleanly with no missing or duplicated top-level keys", async () => {
		const { loadCatalogChunk } = await import("./resources");
		const locales = ["en", ...otherLocales];
		for (const ns of Object.keys(SPLIT_NAMESPACE_CHUNKS)) {
			const chunks = getAllChunks(ns);
			expect(chunks.length).toBeGreaterThan(1);
			for (const lang of locales) {
				const full = readCatalog(lang, ns) as Record<string, unknown>;
				const reconstructed: Record<string, unknown> = {};
				for (const chunk of chunks) {
					const part = await loadCatalogChunk(lang, ns, chunk);
					expect(part).toEqual(sliceCatalogForChunk(full, ns, chunk));
					for (const [key, value] of Object.entries(part)) {
						expect(Object.prototype.hasOwnProperty.call(reconstructed, key), `${lang}/${ns}/${chunk}:${key}`).toBe(false);
						reconstructed[key] = value;
					}
				}
				expect(reconstructed).toEqual(full);
			}
		}
	});

	it("resolves section specs to their owning chunk and whole namespaces to every chunk", () => {
		expect(getChunkName("models", "providers")).toBe("providers");
		expect(getChunkName("models", "modelCatalog")).toBe("core");
		expect(getChunkName("login", "title")).toBe("full");

		expect(resolveSpecsToChunks(["models/modelCatalog", "models/pricing"])).toEqual([{ namespace: "models", chunk: "core" }]);
		expect(resolveSpecsToChunks(["models"]).map((t) => t.chunk)).toEqual(getAllChunks("models"));
	});
});

describe("lazy language switch", () => {
	it("serves the translated string after a switch and falls back to English for a missing catalog", async () => {
		const { EAGER_NAMESPACES, loadCatalog, resources } = await import("./resources");
		const instance = createInstance();
		await instance
			.use({
				type: "backend",
				init: () => {},
				read: (lng: string, ns: string, cb: (err: unknown, data: unknown) => void) =>
					loadCatalog(lng, ns).then(
						(data) => cb(null, data),
						(err) => cb(err, false),
					),
			})
			.init({
				resources,
				partialBundledLanguages: true,
				ns: [...EAGER_NAMESPACES],
				defaultNS: "common",
				nsSeparator: false,
				fallbackLng: "en",
				lng: "en",
			});
		const save = () => (instance.t as unknown as (key: string) => string)("save");
		expect(save()).toBe(readCatalog("en", "common").save);

		await instance.loadNamespaces("models");
		expect(instance.hasResourceBundle("en", "models")).toBe(true);

		await instance.changeLanguage("ja");
		expect(save()).toBe(readCatalog("ja", "common").save);
		expect(instance.hasResourceBundle("ja", "models")).toBe(true);

		await instance.changeLanguage("xx");
		expect(save()).toBe(readCatalog("en", "common").save);
	});
});