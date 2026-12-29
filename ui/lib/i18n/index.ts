import { createInstance, type BackendModule } from "i18next";
import LanguageDetector from "i18next-browser-languagedetector";
import { initReactI18next } from "react-i18next";

import { boundedWait } from "./boundedWait";
import { type CatalogChunkTarget, getAllChunks, resolveSpecsToChunks } from "./catalogChunks";
import { type CatalogSpec, EAGER_NAMESPACES, type I18nNamespace, NAMESPACES, loadCatalogChunk, resources } from "./resources";

const i18n = createInstance();

export const LOCALE_STORAGE_KEY = "bifrost.locale";

export const SUPPORTED_LOCALES = [
	{ code: "en", label: "English" },
	{ code: "zh-CN", label: "简体中文" },
	{ code: "zh-TW", label: "繁體中文" },
	{ code: "ja", label: "日本語" },
	{ code: "ko", label: "한국어" },
	{ code: "es", label: "Español" },
	{ code: "pt", label: "Português" },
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

// Track chunk-level completion ourselves: i18next's hasLoadedNamespace returns true as soon as
// any single section is added to a namespace's bundle, so it cannot distinguish partial vs full.
const loadedChunks = new Set<string>();
const inflightChunks = new Map<string, Promise<boolean>>();
// Chunks requested so far per namespace, so language switches load only the sections in use.
const requestedChunksByNs = new Map<string, Set<string>>();

for (const ns of EAGER_NAMESPACES) {
	for (const chunk of getAllChunks(ns)) {
		loadedChunks.add(`${DEFAULT_LOCALE}/${ns}/${chunk}`);
	}
}

function chunkKey(language: string, namespace: string, chunk: string): string {
	return `${language}/${namespace}/${chunk}`;
}

function recordRequestedChunk(namespace: string, chunk: string): void {
	let set = requestedChunksByNs.get(namespace);
	if (!set) {
		set = new Set();
		requestedChunksByNs.set(namespace, set);
	}
	set.add(chunk);
}

function loadChunkIntoStore(language: string, namespace: string, chunk: string): Promise<boolean> {
	const key = chunkKey(language, namespace, chunk);
	if (loadedChunks.has(key)) return Promise.resolve(true);
	const existing = inflightChunks.get(key);
	if (existing) return existing;

	const promise = loadCatalogChunk(language, namespace, chunk)
		.then((data) => {
			// Deep-merge so sections loaded later combine with sections already loaded into this namespace.
			// Silent, because loadChunks tells mounted components about several chunks at once.
			i18n.addResourceBundle(language, namespace, data, true, true, { silent: true });
			loadedChunks.add(key);
			return true;
		})
		.catch(() => false)
		.finally(() => {
			inflightChunks.delete(key);
		});
	inflightChunks.set(key, promise);
	return promise;
}

interface ChunkRef {
	language: string;
	namespace: string;
	chunk: string;
}

// How long sections that arrived may wait for the rest of their batch before mounted components show them.
const ANNOUNCE_DELAY_MS = 500;

/**
 * Loads chunks into the store and re-renders the mounted components that translate: once when the batch
 * finishes, and before that at most once per ANNOUNCE_DELAY_MS, so one slow chunk does not hold back the others.
 */
async function loadChunks(chunks: readonly ChunkRef[]): Promise<void> {
	let unannounced: ChunkRef | undefined;
	let timer: ReturnType<typeof setTimeout> | undefined;
	const announce = () => {
		clearTimeout(timer);
		timer = undefined;
		// Merging nothing changes no text. It only raises the store's "added" event.
		if (unannounced) i18n.addResourceBundle(unannounced.language, unannounced.namespace, {}, true, true);
		unannounced = undefined;
	};
	await Promise.all(
		chunks.map(async (ref) => {
			if (!(await loadChunkIntoStore(ref.language, ref.namespace, ref.chunk))) return;
			unannounced = ref;
			timer ??= setTimeout(announce, ANNOUNCE_DELAY_MS);
		}),
	);
	announce();
}

function languagesToEnsure(active: SupportedLocale): readonly string[] {
	return active === DEFAULT_LOCALE ? [DEFAULT_LOCALE] : [active, DEFAULT_LOCALE];
}

function collectMissingChunks(languages: readonly string[], targets: readonly CatalogChunkTarget[]): ChunkRef[] {
	const missing: ChunkRef[] = [];
	for (const language of languages) {
		for (const { namespace, chunk } of targets) {
			if (!loadedChunks.has(chunkKey(language, namespace, chunk))) {
				missing.push({ language, namespace, chunk });
			}
		}
	}
	return missing;
}

// Backfills chunks requested since `language` was last active: i18next skips its backend for
// namespaces that already hold a partial resource bundle for that language.
async function syncRequestedChunksForExistingBundles(language: string): Promise<void> {
	const pending: ChunkRef[] = [];
	for (const [namespace, chunks] of requestedChunksByNs) {
		if (!i18n.hasResourceBundle(language, namespace)) continue;
		for (const chunk of chunks) {
			if (!loadedChunks.has(chunkKey(language, namespace, chunk))) {
				pending.push({ language, namespace, chunk });
			}
		}
	}
	if (pending.length > 0) await loadChunks(pending);
}

// The language detector persists the choice to localStorage on every change.
// A selection made while an earlier one still loads its sections replaces it.
let latestSelection = 0;
export async function changeLocale(locale: SupportedLocale): Promise<SupportedLocale> {
	const selection = ++latestSelection;
	await syncRequestedChunksForExistingBundles(locale);
	if (selection === latestSelection) await i18n.changeLanguage(locale);
	return getLocale();
}

const lazyCatalogBackend: BackendModule = {
	type: "backend",
	init: () => {},
	read: (language, namespace, callback) => {
		const requested = requestedChunksByNs.get(namespace);
		const chunks = requested && requested.size > 0 ? [...requested] : [...getAllChunks(namespace)];
		Promise.all(chunks.map((chunk) => loadCatalogChunk(language, namespace, chunk))).then(
			(parts) => {
				for (const chunk of chunks) {
					loadedChunks.add(chunkKey(language, namespace, chunk));
					recordRequestedChunk(namespace, chunk);
				}
				callback(null, Object.assign({}, ...parts));
			},
			(error: Error) => callback(error, false),
		);
	},
};

// Uses the resolved language, so a failed catalog load does not label English text with the requested language.
function syncDocumentLanguage() {
	const resolved = getLocale();
	if (typeof document !== "undefined") document.documentElement.lang = resolved;
	void syncRequestedChunksForExistingBundles(resolved);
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
				// Re-render mounted components when loadChunks adds sections to a namespace they already use.
				bindI18nStore: "added",
			},
		});
}

// Resolves once the detected language's eager catalogs are loaded, so the first render is not English.
export const i18nReady = ready.catch(() => undefined);

const NAMESPACE_LOAD_TIMEOUT_MS = 3000;

/** Reports whether every chunk of `namespace` has been loaded for `language` (defaults to the active locale). */
export function isNamespaceFullyLoaded(namespace: I18nNamespace, language: string = getLocale()): boolean {
	return getAllChunks(namespace).every((chunk) => loadedChunks.has(chunkKey(language, namespace, chunk)));
}

// Loads any catalog sections or namespaces not already available for the active language,
// bounded so a stalled chunk cannot hang navigation.
export function ensureNamespaces(specs: readonly CatalogSpec[]): Promise<void> | void {
	if (specs.length === 0) return;
	const targets = resolveSpecsToChunks(specs);
	for (const { namespace, chunk } of targets) recordRequestedChunk(namespace, chunk);

	const loadMissing = () => {
		const missing = collectMissingChunks(languagesToEnsure(getLocale()), targets);
		if (missing.length === 0) return;
		return loadChunks(missing);
	};

	if (i18n.isInitialized) {
		const pending = loadMissing();
		if (!pending) return;
		return boundedWait(pending, NAMESPACE_LOAD_TIMEOUT_MS);
	}
	return boundedWait(
		i18nReady.then(() => loadMissing()),
		NAMESPACE_LOAD_TIMEOUT_MS,
	);
}

/** Loads a lazy component chunk alongside the translation sections it renders. */
export function loadWithNamespaces<T>(loader: () => Promise<T>, specs: readonly CatalogSpec[]): Promise<T> {
	return Promise.all([loader(), ensureNamespaces(specs)]).then(([mod]) => mod);
}

// Delay before warming the remaining catalogs, so the first page's own requests go first.
const PREFETCH_DELAY_MS = 3000;

/**
 * Loads every catalog section the first page did not need once the browser is idle, so a component
 * whose section no route rule lists still finds its catalog loaded instead of showing keys.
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
export type { CatalogSpec, I18nNamespace, NamespaceSection } from "./resources";
export default i18n;