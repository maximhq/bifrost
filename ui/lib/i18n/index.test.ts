import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { getAllChunks } from "./catalogChunks";
import { NAMESPACES } from "./resources";
import { routeNamespaces } from "./routeNamespaces";

const documentElement = { lang: "" };
const loadedRequests: string[] = [];
// Chunks listed here load only once their promise resolves.
const heldChunks = new Map<string, Promise<void>>();

/** Holds a chunk back and returns the function that lets it load. */
function hold(chunk: string): () => void {
	const { promise, resolve } = Promise.withResolvers<void>();
	heldChunks.set(chunk, promise);
	return resolve;
}

// Catalog chunks for "de" fail to load, so i18next falls back to English for that selection.
async function loadI18n() {
	vi.resetModules();
	vi.stubGlobal("document", { documentElement });
	vi.doMock("./resources", async (importOriginal) => {
		const actual = await importOriginal<typeof import("./resources")>();
		return {
			...actual,
			loadCatalogChunk: async (lang: string, ns: string, chunk: string) => {
				loadedRequests.push(`${lang}/${ns}/${chunk}`);
				await heldChunks.get(`${lang}/${ns}/${chunk}`);
				return lang === "de" ? Promise.reject(new Error("offline")) : actual.loadCatalogChunk(lang, ns, chunk);
			},
		};
	});
	return import("./index");
}

beforeEach(() => {
	documentElement.lang = "";
	loadedRequests.length = 0;
	heldChunks.clear();
});

afterEach(() => {
	vi.doUnmock("./resources");
	vi.unstubAllGlobals();
	vi.resetModules();
});

describe("document language", () => {
	it("follows the active language", async () => {
		const { changeLocale, i18nReady } = await loadI18n();
		await i18nReady;
		await changeLocale("ja");
		expect(documentElement.lang).toBe("ja");
	});

	it("stays on the displayed language when the requested catalogs fail to load", async () => {
		const { changeLocale, i18nReady } = await loadI18n();
		await i18nReady;
		await changeLocale("ja");
		await changeLocale("de");
		expect(documentElement.lang).toBe("en");
	});
});

describe("prefetchRemainingNamespaces", () => {
	it("loads every remaining chunk once the delay passes and the browser is idle, even after partial loads", async () => {
		vi.useFakeTimers();
		try {
			const idle: Array<() => void> = [];
			vi.stubGlobal("window", { setTimeout, requestIdleCallback: (cb: () => void) => idle.push(cb) });
			const {
				default: i18n,
				NAMESPACES,
				ensureNamespaces,
				i18nReady,
				isNamespaceFullyLoaded,
				prefetchRemainingNamespaces,
			} = await loadI18n();
			await i18nReady;

			// Partly load `models` before prefetch runs; prefetch must still pull the remaining chunks.
			await ensureNamespaces(["models/modelCatalog"]);
			expect(isNamespaceFullyLoaded("models")).toBe(false);
			loadedRequests.length = 0;

			prefetchRemainingNamespaces();
			expect(loadedRequests).toEqual([]);
			await vi.advanceTimersByTimeAsync(3000);
			expect(idle).toHaveLength(1);
			idle[0]();
			await vi.runAllTimersAsync();

			for (const ns of NAMESPACES) {
				expect(i18n.hasLoadedNamespace(ns), ns).toBe(true);
				expect(isNamespaceFullyLoaded(ns), ns).toBe(true);
			}
			// `models/core` was already loaded and must not be fetched twice.
			expect(loadedRequests).not.toContain("en/models/core");
			expect(loadedRequests).toContain("en/models/providers");
			expect(loadedRequests).toContain("en/models/routing");
		} finally {
			vi.useRealTimers();
		}
	});
});

describe("lazy namespace and section loading", () => {
	it("boots English without fetching lazy catalogs and loads only eager namespaces on non-English switch", async () => {
		const { changeLocale, i18nReady } = await loadI18n();
		await i18nReady;
		expect(loadedRequests).toEqual([]);

		await changeLocale("ja");
		expect(loadedRequests.sort()).toEqual(["ja/common/full", "ja/shell/full"]);
	});

	it("loads requested namespaces on demand and skips already-loaded ones synchronously", async () => {
		const { default: i18n, ensureNamespaces, i18nReady, isNamespaceFullyLoaded } = await loadI18n();
		await i18nReady;
		expect(i18n.hasLoadedNamespace("login")).toBe(false);
		expect(isNamespaceFullyLoaded("login")).toBe(false);

		await ensureNamespaces(["login"]);
		expect(i18n.hasLoadedNamespace("login")).toBe(true);
		expect(isNamespaceFullyLoaded("login")).toBe(true);
		expect(loadedRequests).toEqual(["en/login/full"]);

		// Second call returns synchronously with no new backend fetch.
		expect(ensureNamespaces(["login"])).toBeUndefined();
		expect(loadedRequests).toEqual(["en/login/full"]);
	});

	it("loads only the requested section chunk and merges additional sections without overwriting", async () => {
		const { default: i18n, ensureNamespaces, i18nReady, isNamespaceFullyLoaded } = await loadI18n();
		await i18nReady;

		await ensureNamespaces(["models/modelCatalog"]);
		expect(loadedRequests).toEqual(["en/models/core"]);
		expect(isNamespaceFullyLoaded("models")).toBe(false);
		expect(i18n.t("modelCatalog.title", { ns: "models" })).not.toBe("modelCatalog.title");

		// Calling again for another section in the same chunk returns synchronously.
		expect(ensureNamespaces(["models/pricing"])).toBeUndefined();
		expect(loadedRequests).toEqual(["en/models/core"]);

		// Loading a second chunk deep-merges into `models` while preserving the first chunk.
		const addedEvents: string[] = [];
		i18n.store.on("added", (_lng: string, ns: string) => addedEvents.push(ns));

		await ensureNamespaces(["models/providers"]);
		expect(loadedRequests).toEqual(["en/models/core", "en/models/providers"]);
		expect(addedEvents).toContain("models");
		expect(i18n.t("modelCatalog.title", { ns: "models" })).not.toBe("modelCatalog.title");
		expect(i18n.t("providers.title", { ns: "models" })).not.toBe("providers.title");
		expect(isNamespaceFullyLoaded("models")).toBe(false);

		// Requesting the whole namespace fetches only the remaining chunks, never re-fetching loaded ones.
		await ensureNamespaces(["models"]);
		const remaining = getAllChunks("models").filter((c) => c !== "core" && c !== "providers");
		expect(loadedRequests.slice(2).sort()).toEqual(remaining.map((c) => `en/models/${c}`).sort());
		expect(isNamespaceFullyLoaded("models")).toBe(true);
		expect(ensureNamespaces(["models"])).toBeUndefined();
	});

	it("switches languages loading only needed sections, backfills newly visited sections, and keeps English fallback", async () => {
		const { default: i18n, changeLocale, ensureNamespaces, i18nReady } = await loadI18n();
		await i18nReady;

		await ensureNamespaces(["models/modelCatalog"]);
		loadedRequests.length = 0;

		// Switching to Japanese fetches only the sections requested so far, not the full `models` catalog.
		await changeLocale("ja");
		expect(loadedRequests.sort()).toEqual(["ja/common/full", "ja/models/core", "ja/shell/full"]);
		const jaCatalogTitle = i18n.t("modelCatalog.title", { ns: "models" });
		expect(jaCatalogTitle).not.toBe("modelCatalog.title");

		// Switch back to English, load `models/providers`, then return to Japanese:
		// `ja/models/providers` must be backfilled even though `ja/models` already has a bundle.
		await changeLocale("en");
		loadedRequests.length = 0;
		await ensureNamespaces(["models/providers"]);
		expect(loadedRequests).toEqual(["en/models/providers"]);

		loadedRequests.length = 0;
		await changeLocale("ja");
		expect(loadedRequests).toEqual(["ja/models/providers"]);
		expect(i18n.t("providers.title", { ns: "models" })).not.toBe("providers.title");
		expect(i18n.t("modelCatalog.title", { ns: "models" })).toBe(jaCatalogTitle);

		// Switching to offline "de" keeps English translations rather than showing raw keys.
		await changeLocale("de");
		expect(i18n.t("providers.title", { ns: "models" })).not.toBe("providers.title");
	});

	it("boots non-English with only eager namespaces and loads route sections + English fallback on demand", async () => {
		vi.stubGlobal("navigator", { languages: ["ja"], language: "ja" });
		const { default: i18n, ensureNamespaces, getLocale, i18nReady } = await loadI18n();
		await i18nReady;
		expect(getLocale()).toBe("ja");
		expect(loadedRequests.sort()).toEqual(["ja/common/full", "ja/shell/full"]);

		loadedRequests.length = 0;
		await ensureNamespaces(["models/modelCatalog"]);
		expect(loadedRequests.sort()).toEqual(["en/models/core", "ja/models/core"]);
		expect(i18n.hasResourceBundle("ja", "models")).toBe(true);
		expect(i18n.hasResourceBundle("en", "models")).toBe(true);
	});

	it("tells mounted components about a whole batch once", async () => {
		const { default: i18n, ensureNamespaces, i18nReady } = await loadI18n();
		await i18nReady;
		const added = vi.fn();
		i18n.store.on("added", added);
		await ensureNamespaces(["models", "observability"]);
		expect(loadedRequests.length).toBeGreaterThan(5);
		expect(added).toHaveBeenCalledTimes(1);
		expect(i18n.t("providers.title", { ns: "models" })).not.toBe("providers.title");
	});

	it("tells mounted components about loaded sections while another one is still loading", async () => {
		const { default: i18n, ensureNamespaces, i18nReady } = await loadI18n();
		await i18nReady;
		const release = hold("en/config/core");
		const added = vi.fn();
		i18n.store.on("added", added);

		const batch = ensureNamespaces(["models/providers", "config/caching"]);
		await vi.waitFor(() => expect(added).toHaveBeenCalledTimes(1), { timeout: 2000 });
		expect(i18n.t("providers.title", { ns: "models" })).not.toBe("providers.title");

		release();
		await batch;
		expect(added).toHaveBeenCalledTimes(2);
	});

	it("keeps the last language picked when an earlier pick is still loading", async () => {
		const { changeLocale, ensureNamespaces, getLocale, i18nReady } = await loadI18n();
		await i18nReady;
		await ensureNamespaces(["models/modelCatalog"]);
		await changeLocale("ja");
		await changeLocale("en");
		await ensureNamespaces(["models/providers"]);

		// "ja" has to fetch models/providers first. "fr" is picked meanwhile and needs no such fetch.
		const release = hold("ja/models/providers");
		const earlier = changeLocale("ja");
		await changeLocale("fr");
		release();
		await earlier;
		expect(getLocale()).toBe("fr");
	});

	it("maps routes to their required sections", () => {
		expect(routeNamespaces("/login")).toEqual(["login"]);
		expect(routeNamespaces("/oauth/consent")).toEqual(["login"]);
		expect(routeNamespaces("/workspace/providers/")).toContain("models/providers");
		expect(routeNamespaces("/workspace/config/mcp-gateway")).toContain("mcp/registry");
		expect(routeNamespaces("/workspace/config/mcp-gateway")).toContain("config/mcpSettings");
		expect(routeNamespaces("/workspace/logs")).toContain("observability/logs");
		expect(routeNamespaces("/workspace/plugins")).toEqual(NAMESPACES);
		expect(routeNamespaces("/workspace/home")).toEqual(NAMESPACES);
		expect(routeNamespaces("/workspace/")).toEqual([]);
		expect(routeNamespaces("/pprof")).toEqual([]);
	});
});

describe("dateFnsLocale", () => {
	it("resolves locale keys and ignores English and inherited properties", async () => {
		await loadI18n();
		const { resolveDateLocaleKey } = await import("./dateLocale");

		expect(resolveDateLocaleKey(undefined)).toBeUndefined();
		expect(resolveDateLocaleKey(null)).toBeUndefined();
		expect(resolveDateLocaleKey("")).toBeUndefined();
		expect(resolveDateLocaleKey("en")).toBeUndefined();
		expect(resolveDateLocaleKey("en-US")).toBeUndefined();
		expect(resolveDateLocaleKey("xx-YY")).toBeUndefined();
		expect(resolveDateLocaleKey("toString")).toBeUndefined();
		expect(resolveDateLocaleKey("constructor")).toBeUndefined();

		expect(resolveDateLocaleKey("ja")).toBe("ja");
		expect(resolveDateLocaleKey("fr-CA")).toBe("fr");
		expect(resolveDateLocaleKey("zh")).toBe("zh-CN");
		expect(resolveDateLocaleKey("zh-Hans")).toBe("zh-CN");
		expect(resolveDateLocaleKey("zh-CN")).toBe("zh-CN");
		expect(resolveDateLocaleKey("zh-TW")).toBe("zh-TW");
		expect(resolveDateLocaleKey("zh-Hant")).toBe("zh-TW");
		expect(resolveDateLocaleKey("zh-Hant-HK")).toBe("zh-TW");
	});

	it("returns undefined for English without loading a locale", async () => {
		await loadI18n();
		const { dateFnsLocale, loadDateFnsLocale } = await import("./dateLocale");

		expect(dateFnsLocale("en")).toBeUndefined();
		await expect(loadDateFnsLocale("en")).resolves.toBeUndefined();
	});

	it("falls back to English synchronously until loaded, then returns the cached locale", async () => {
		await loadI18n();
		const { dateFnsLocale, loadDateFnsLocale } = await import("./dateLocale");

		// First synchronous call before loading falls back to undefined (English) and triggers the load.
		expect(dateFnsLocale("ja")).toBeUndefined();
		const loaded = await loadDateFnsLocale("ja");
		expect(loaded?.code).toBe("ja");
		expect(dateFnsLocale("ja")).toBe(loaded);
	});

	it("deduplicates concurrent loads for the same language", async () => {
		await loadI18n();
		const { loadDateFnsLocale } = await import("./dateLocale");

		const first = loadDateFnsLocale("es");
		const second = loadDateFnsLocale("es-MX");
		expect(first).toBe(second);
		const locale = await first;
		expect(locale?.code).toBe("es");
	});

	it("preloads the date-fns locale when the UI language changes", async () => {
		const { default: i18n, changeLocale, i18nReady } = await loadI18n();
		await import("./dateLocale");
		await i18nReady;
		const changes: string[] = [];
		i18n.on("languageChanged", (language: string) => changes.push(language));

		await changeLocale("fr");
		// Nothing here asks for the locale: the second "fr" is dateLocale announcing it finished
		// the load the language switch started, so date cells can re-render in French.
		await vi.waitFor(() => expect(changes.filter((l) => l === "fr")).toHaveLength(2));
		const { dateFnsLocale } = await import("./dateLocale");
		expect(dateFnsLocale("fr")?.code).toBe("fr");
	});
});