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

describe("Portuguese variants", () => {
	it("offers pt-BR and pt as separate, distinguishable languages", async () => {
		const { SUPPORTED_LOCALES } = await loadI18n();
		const labels = SUPPORTED_LOCALES.filter((locale) => locale.code.startsWith("pt")).map((locale) => [locale.code, locale.label]);
		expect(labels).toEqual([
			["pt-BR", "Português (Brasil)"],
			["pt", "Português (Portugal)"],
		]);
	});

	it.each([
		[["pt-BR"], "pt-BR"],
		[["pt-PT"], "pt"],
		[["pt"], "pt"],
	])("resolves a browser asking for %j to %s", async (languages, expected) => {
		vi.stubGlobal("navigator", { languages, language: languages[0] });
		const { getLocale, i18nReady, default: i18n } = await loadI18n();
		await i18nReady;
		// vi.resetModules() keeps the i18next singleton, so detection has to be re-run for this navigator.
		await i18n.changeLanguage();
		expect(getLocale()).toBe(expected);
		expect(documentElement.lang).toBe(expected);
	});

	it("serves pt-BR from its own catalog, not the European one or English", async () => {
		const { changeLocale, i18nReady, default: i18n } = await loadI18n();
		await i18nReady;
		const label = () => i18n.t("nav.modelProviders", { ns: "shell" });
		await changeLocale("pt");
		const european = label();
		await changeLocale("pt-BR");
		expect(i18n.resolvedLanguage).toBe("pt-BR");
		expect(label()).not.toBe(european);
	});

	// CLDR puts 0 in the `one` category for pt-BR, which would read "0 ferramenta".
	it("reads a count of zero in the plural in pt-BR and keeps the singular for one", async () => {
		const { changeLocale, ensureNamespaces, i18nReady, default: i18n } = await loadI18n();
		await i18nReady;
		await changeLocale("pt-BR");
		// mcp, config and models are lazy: a language switch only loads the eager namespaces.
		await ensureNamespaces(["mcp", "config", "models"]);
		expect(i18n.t("trialBanner.expiresIn", { ns: "common", count: 0 })).toContain("expira em 0 dias.");
		expect(i18n.t("trialBanner.expiresIn", { ns: "common", count: 1 })).toContain("expira em 1 dia.");
		expect(i18n.t("multiSelect.announce.found", { ns: "common", count: 0, query: "x" })).toBe('Nenhuma opção encontrada para "x"');
		expect(i18n.t("multiSelect.announce.found", { ns: "common", count: 1, query: "x" })).toBe('1 opção encontrada para "x"');
		expect(i18n.t("openapi.preview.toolCount", { ns: "mcp", count: 0 })).toBe("0 ferramentas");
		expect(i18n.t("openapi.preview.toolCount", { ns: "mcp", count: 1 })).toBe("1 ferramenta");
		expect(i18n.t("relays.openapiImport.routeCount", { ns: "config", count: 0 })).toBe("0 rotas");
		expect(i18n.t("relays.openapiImport.routeCount", { ns: "config", count: 1 })).toBe("1 rota");
		expect(i18n.t("relays.openapiImport.importCount", { ns: "config", count: 0 })).toBe("Importar 0 rotas");
		expect(i18n.t("relays.openapiImport.importCount", { ns: "config", count: 1 })).toBe("Importar 1 rota");
		expect(i18n.t("skillsRepo.fileCount", { ns: "config", count: 0 })).toBe("<count>0</count> arquivos");
		expect(i18n.t("skillsRepo.fileCount", { ns: "config", count: 1 })).toBe("<count>1</count> arquivo");
		expect(i18n.t("registry.toast.toolsRefreshedDesc", { ns: "mcp", name: "x", count: 0 })).toBe("O cliente x agora expõe 0 ferramentas.");
		expect(i18n.t("routing.complexityUi.phraseCount", { ns: "models", count: 0 })).toBe("0 frases");
		expect(i18n.t("warp.history.messages", { ns: "shell", count: 0 })).toBe("0 mensagens");
	});

	it("leaves zero in the singular for a language that reads it that way", async () => {
		const { changeLocale, ensureNamespaces, i18nReady, default: i18n } = await loadI18n();
		await i18nReady;
		await changeLocale("fr");
		await ensureNamespaces(["mcp"]);
		expect(i18n.t("openapi.preview.toolCount", { ns: "mcp", count: 0 })).toBe("0 outil");
	});

	// Deleting a team or a customer keeps its virtual keys, so the warning must not say the keys are removed.
	it.each(["teams.deleteDescription", "customers.deleteDescription"] as const)(
		"says in pt-BR that %s unassigns the virtual keys",
		async (key) => {
			const { changeLocale, ensureNamespaces, i18nReady, default: i18n } = await loadI18n();
			await i18nReady;
			await changeLocale("pt-BR");
			await ensureNamespaces(["governance"]);
			const warning = i18n.t(key, { ns: "governance", name: "Plataforma" });
			expect(warning).toContain('excluir "Plataforma"');
			expect(warning).toContain("removerá a atribuição de todas as chaves virtuais");
		},
	);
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
		expect(resolveDateLocaleKey("pt-BR")).toBe("pt-BR");
		expect(resolveDateLocaleKey("pt")).toBe("pt");
		expect(resolveDateLocaleKey("pt-PT")).toBe("pt");
	});

	it("loads the Brazilian locale for pt-BR, not the European one", async () => {
		await loadI18n();
		const { loadDateFnsLocale } = await import("./dateLocale");

		expect((await loadDateFnsLocale("pt-BR"))?.code).toBe("pt-BR");
		expect((await loadDateFnsLocale("pt"))?.code).toBe("pt");
		expect((await loadDateFnsLocale("pt-PT"))?.code).toBe("pt");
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