import { createInstance, type BackendModule } from "i18next";
import LanguageDetector from "i18next-browser-languagedetector";
import { initReactI18next } from "react-i18next";

import { boundedWait } from "./boundedWait";
import { withPluralZero } from "./pluralZero";
import { EAGER_NAMESPACES, type I18nNamespace, NAMESPACES, loadCatalog, resources } from "./resources";

const i18n = createInstance();

export const LOCALE_STORAGE_KEY = "bifrost.locale";

export const SUPPORTED_LOCALES = [
	{ code: "en", label: "English" },
	{ code: "zh-CN", label: "简体中文" },
	{ code: "zh-TW", label: "繁體中文" },
	{ code: "ja", label: "日本語" },
	{ code: "ko", label: "한국어" },
	{ code: "es", label: "Español" },
	{ code: "pt-BR", label: "Português (Brasil)" },
	{ code: "pt", label: "Português (Portugal)" },
	{ code: "fr", label: "Français" },
	{ code: "de", label: "Deutsch" },
	{ code: "it", label: "Italiano" },
	{ code: "ru", label: "Русский" },
] as const;

export type SupportedLocale = (typeof SUPPORTED_LOCALES)[number]["code"];

export const DEFAULT_LOCALE: SupportedLocale = "en";

const supportedLocaleCodes: readonly string[] = SUPPORTED_LOCALES.map((locale) => locale.code);

export function isSupportedLocale(value: string | null | undefined): value is SupportedLocale {
	return !!value && supportedLocaleCodes.includes(value);
}

export function getLocale(): SupportedLocale {
	const current = i18n.resolvedLanguage ?? i18n.language;
	return isSupportedLocale(current) ? current : DEFAULT_LOCALE;
}

// The language detector persists the choice to localStorage on every change.
export async function changeLocale(locale: SupportedLocale): Promise<SupportedLocale> {
	await i18n.changeLanguage(locale);
	return getLocale();
}

const lazyCatalogBackend: BackendModule = {
	type: "backend",
	init: () => {},
	read: (language, namespace, callback) => {
		loadCatalog(language, namespace).then(
			// Brazilian Portuguese counts zero in the plural, but its CLDR rules do not.
			(catalog) => callback(null, language === "pt-BR" ? withPluralZero(catalog) : catalog),
			(error: Error) => callback(error, false),
		);
	},
};

// Uses the resolved language, so a failed catalog load does not label English text with the requested language.
function syncDocumentLanguage() {
	if (typeof document !== "undefined") document.documentElement.lang = getLocale();
}

let ready: Promise<unknown> = Promise.resolve();

if (!i18n.isInitialized) {
	i18n.on("languageChanged", syncDocumentLanguage);
	ready = i18n
		.use(lazyCatalogBackend)
		.use(LanguageDetector)
		.use(initReactI18next)
		.init({
			resources,
			// Common and shell English catalogs are bundled; remaining English namespaces and all other languages come from lazyCatalogBackend.
			partialBundledLanguages: true,
			ns: [...EAGER_NAMESPACES],
			defaultNS: "common",
			// Namespaces are chosen via useTranslation(ns) or { ns }, never a "ns:key" prefix.
			// Keep in sync with CustomTypeOptions in i18next.d.ts.
			nsSeparator: false,
			fallbackLng: DEFAULT_LOCALE,
			supportedLngs: [...supportedLocaleCodes],
			nonExplicitSupportedLngs: false,
			load: "currentOnly",
			interpolation: {
				escapeValue: false,
			},
			detection: {
				order: ["localStorage", "navigator"],
				lookupLocalStorage: LOCALE_STORAGE_KEY,
				caches: ["localStorage"],
			},
			react: {
				useSuspense: false,
			},
		});
}

// Resolves once the detected language's eager catalogs are loaded, so the first render is not English.
export const i18nReady = ready.catch(() => undefined);

const NAMESPACE_LOAD_TIMEOUT_MS = 3000;

// Loads any namespaces not already available for the active language, bounded so a stalled chunk cannot hang navigation.
export function ensureNamespaces(namespaces: readonly I18nNamespace[]): Promise<void> | void {
	if (namespaces.length === 0) return;
	if (i18n.isInitialized) {
		const missing = namespaces.filter((ns) => !i18n.hasLoadedNamespace(ns));
		if (missing.length === 0) return;
		return boundedWait(i18n.loadNamespaces(missing), NAMESPACE_LOAD_TIMEOUT_MS);
	}
	return boundedWait(
		i18nReady.then(() => {
			const missing = namespaces.filter((ns) => !i18n.hasLoadedNamespace(ns));
			if (missing.length === 0) return;
			return i18n.loadNamespaces(missing);
		}),
		NAMESPACE_LOAD_TIMEOUT_MS,
	);
}

// Delay before warming the remaining catalogs, so the first page's own requests go first.
const PREFETCH_DELAY_MS = 3000;

/**
 * Loads every namespace the first page did not need once the browser is idle, so a component
 * whose namespace no route rule lists still finds its catalog loaded instead of showing keys.
 */
export function prefetchRemainingNamespaces(): void {
	if (typeof window === "undefined") return;
	const load = () => void ensureNamespaces(NAMESPACES);
	window.setTimeout(() => {
		if (typeof window.requestIdleCallback === "function") window.requestIdleCallback(load, { timeout: PREFETCH_DELAY_MS });
		else load();
	}, PREFETCH_DELAY_MS);
}

export { EAGER_NAMESPACES, NAMESPACES };
export type { I18nNamespace } from "./resources";
export default i18n;