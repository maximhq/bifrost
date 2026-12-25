import type { Locale } from "date-fns/locale";
import i18n from "./index";

type DateLocaleLoader = () => Promise<Locale>;

const DATE_LOCALE_LOADERS: Record<string, DateLocaleLoader> = {
	"zh-CN": () => import("date-fns/locale/zh-CN").then((m) => m.zhCN),
	"zh-TW": () => import("date-fns/locale/zh-TW").then((m) => m.zhTW),
	ja: () => import("date-fns/locale/ja").then((m) => m.ja),
	ko: () => import("date-fns/locale/ko").then((m) => m.ko),
	es: () => import("date-fns/locale/es").then((m) => m.es),
	"pt-BR": () => import("date-fns/locale/pt-BR").then((m) => m.ptBR),
	pt: () => import("date-fns/locale/pt").then((m) => m.pt),
	fr: () => import("date-fns/locale/fr").then((m) => m.fr),
	de: () => import("date-fns/locale/de").then((m) => m.de),
	it: () => import("date-fns/locale/it").then((m) => m.it),
	ru: () => import("date-fns/locale/ru").then((m) => m.ru),
};

const loadedLocales = new Map<string, Locale>();
const pendingLoads = new Map<string, Promise<Locale | undefined>>();

export function resolveDateLocaleKey(language: string | null | undefined): string | undefined {
	if (!language || language === "en" || language.startsWith("en-")) return undefined;
	if (Object.hasOwn(DATE_LOCALE_LOADERS, language)) return language;
	if (language.startsWith("zh-TW") || language.startsWith("zh-Hant")) return "zh-TW";
	if (language.startsWith("zh")) return "zh-CN";
	const base = language.split("-")[0];
	return Object.hasOwn(DATE_LOCALE_LOADERS, base) ? base : undefined;
}

/**
 * Dynamically loads and caches the date-fns locale for a language.
 * English and unsupported codes resolve to undefined without importing any chunk.
 */
export function loadDateFnsLocale(language: string | null | undefined): Promise<Locale | undefined> {
	const key = resolveDateLocaleKey(language);
	if (!key) return Promise.resolve(undefined);

	const cached = loadedLocales.get(key);
	if (cached) return Promise.resolve(cached);

	const inFlight = pendingLoads.get(key);
	if (inFlight) return inFlight;

	const request = DATE_LOCALE_LOADERS[key]()
		.then((locale) => {
			loadedLocales.set(key, locale);
			pendingLoads.delete(key);
			const active = i18n.resolvedLanguage ?? i18n.language;
			if (active && resolveDateLocaleKey(active) === key) {
				i18n.emit("languageChanged", active);
			}
			return locale;
		})
		.catch(() => {
			pendingLoads.delete(key);
			return undefined;
		});

	pendingLoads.set(key, request);
	return request;
}

// Preload the active language's date-fns locale on init and language switches.
void loadDateFnsLocale(i18n.resolvedLanguage ?? i18n.language);
i18n.on("initialized", () => {
	void loadDateFnsLocale(i18n.resolvedLanguage ?? i18n.language);
});
i18n.on("languageChanged", (language) => {
	void loadDateFnsLocale(language);
});

/**
 * Synchronous date-fns locale for the active UI language.
 * English stays the library default. Non-English locales load dynamically and
 * fall back to English (undefined) until the chunk finishes loading.
 */
export function dateFnsLocale(language: string | null | undefined): Locale | undefined {
	const key = resolveDateLocaleKey(language);
	if (!key) return undefined;
	const cached = loadedLocales.get(key);
	if (cached) return cached;
	void loadDateFnsLocale(key);
	return undefined;
}