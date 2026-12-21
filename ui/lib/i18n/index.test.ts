import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { NAMESPACES } from "./resources";
import { routeNamespaces } from "./routeNamespaces";

const documentElement = { lang: "" };
const loadedRequests: string[] = [];

// Catalogs for "de" fail to load, so i18next falls back to English for that selection.
async function loadI18n() {
	vi.resetModules();
	vi.stubGlobal("document", { documentElement });
	vi.doMock("./resources", async (importOriginal) => {
		const actual = await importOriginal<typeof import("./resources")>();
		return {
			...actual,
			loadCatalog: (lang: string, ns: string) => {
				loadedRequests.push(`${lang}/${ns}`);
				return lang === "de" ? Promise.reject(new Error("offline")) : actual.loadCatalog(lang, ns);
			},
		};
	});
	return import("./index");
}

beforeEach(() => {
	documentElement.lang = "";
	loadedRequests.length = 0;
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
	it("loads every namespace once the delay passes and the browser is idle", async () => {
		vi.useFakeTimers();
		try {
			const idle: Array<() => void> = [];
			vi.stubGlobal("window", { setTimeout, requestIdleCallback: (cb: () => void) => idle.push(cb) });
			const { default: i18n, NAMESPACES, i18nReady, prefetchRemainingNamespaces } = await loadI18n();
			await i18nReady;

			prefetchRemainingNamespaces();
			expect(loadedRequests).toEqual([]);
			await vi.advanceTimersByTimeAsync(3000);
			expect(idle).toHaveLength(1);
			idle[0]();
			await vi.runAllTimersAsync();

			for (const ns of NAMESPACES) expect(i18n.hasLoadedNamespace(ns), ns).toBe(true);
		} finally {
			vi.useRealTimers();
		}
	});
});

describe("lazy namespace loading", () => {
	it("boots English without fetching lazy catalogs and loads only eager namespaces on non-English switch", async () => {
		const { changeLocale, i18nReady } = await loadI18n();
		await i18nReady;
		expect(loadedRequests).toEqual([]);

		await changeLocale("ja");
		expect(loadedRequests.sort()).toEqual(["ja/common", "ja/shell"]);
	});

	it("loads requested namespaces on demand and skips already-loaded ones synchronously", async () => {
		const { default: i18n, ensureNamespaces, i18nReady } = await loadI18n();
		await i18nReady;
		expect(i18n.hasLoadedNamespace("login")).toBe(false);

		await ensureNamespaces(["login"]);
		expect(i18n.hasLoadedNamespace("login")).toBe(true);
		expect(loadedRequests).toEqual(["en/login"]);

		// Second call returns synchronously with no new backend fetch.
		expect(ensureNamespaces(["login"])).toBeUndefined();
		expect(loadedRequests).toEqual(["en/login"]);
	});

	it("boots non-English with only eager namespaces and loads route namespaces on demand", async () => {
		vi.stubGlobal("navigator", { languages: ["ja"], language: "ja" });
		const { default: i18n, ensureNamespaces, getLocale, i18nReady } = await loadI18n();
		await i18nReady;
		expect(getLocale()).toBe("ja");
		expect(loadedRequests.sort()).toEqual(["ja/common", "ja/shell"]);

		loadedRequests.length = 0;
		await ensureNamespaces(["login"]);
		expect(i18n.hasLoadedNamespace("login")).toBe(true);
		expect(loadedRequests).toContain("ja/login");
		expect(i18n.hasResourceBundle("ja", "login")).toBe(true);
	});

	it("maps routes to their required namespaces", () => {
		expect(routeNamespaces("/login")).toEqual(["login"]);
		expect(routeNamespaces("/oauth/consent")).toEqual(["login"]);
		expect(routeNamespaces("/workspace/providers/")).toContain("models");
		expect(routeNamespaces("/workspace/config/mcp-gateway")).toContain("mcp");
		expect(routeNamespaces("/workspace/config/mcp-gateway")).toContain("config");
		expect(routeNamespaces("/workspace/logs")).toContain("observability");
		expect(routeNamespaces("/workspace/logs")).toContain("config");
		expect(routeNamespaces("/workspace/plugins")).toEqual(NAMESPACES);
		expect(routeNamespaces("/workspace/home")).toEqual(NAMESPACES);
		expect(routeNamespaces("/workspace/")).toEqual([]);
		expect(routeNamespaces("/pprof")).toEqual([]);
	});
});