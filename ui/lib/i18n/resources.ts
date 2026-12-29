import { ENTERPRISE_NAMESPACES, enterpriseResources } from "@enterprise/lib/i18n/resources";
import commonEn from "@/locales/en/common.json";
import shellEn from "@/locales/en/shell.json";
import type loginEn from "@/locales/en/login.json";
import type observabilityEn from "@/locales/en/observability.json";
import type modelsEn from "@/locales/en/models.json";
import type mcpEn from "@/locales/en/mcp.json";
import type governanceEn from "@/locales/en/governance.json";
import type configEn from "@/locales/en/config.json";
import { catalogChunkLoaders } from "virtual:i18n-catalog-loaders";
import { getAllChunks } from "./catalogChunks";

// Namespaces needed before any route renders (shell chrome, error screens, common verbs/errors).
export const EAGER_NAMESPACES = ["common", "shell", ...ENTERPRISE_NAMESPACES] as const;

export const NAMESPACES = [
	"common",
	"shell",
	"login",
	"observability",
	"models",
	"mcp",
	"governance",
	"config",
	...ENTERPRISE_NAMESPACES,
] as const;

export type I18nNamespace = (typeof NAMESPACES)[number];

// Full English resource shape for TypeScript key checking without bundling every catalog up front.
export type EnglishResources = (typeof enterpriseResources)["en"] & {
	common: typeof commonEn;
	shell: typeof shellEn;
	login: typeof loginEn;
	observability: typeof observabilityEn;
	models: typeof modelsEn;
	mcp: typeof mcpEn;
	governance: typeof governanceEn;
	config: typeof configEn;
};

// A top-level section within a namespace, typed against the English catalogs.
export type NamespaceSection<N extends I18nNamespace = I18nNamespace> = N extends keyof EnglishResources
	? `${N}/${Extract<keyof EnglishResources[N], string>}`
	: never;

// Either a full namespace ("models") or a single top-level section ("models/providers").
export type CatalogSpec = I18nNamespace | NamespaceSection;

// Only common and shell English catalogs ship in the entry bundle; other namespaces load on demand.
export const resources = {
	en: {
		...enterpriseResources.en,
		common: commonEn,
		shell: shellEn,
	},
} as const;

export type Catalog = Record<string, unknown>;

export function hasCatalogChunk(language: string, namespace: string, chunk: string): boolean {
	return Object.prototype.hasOwnProperty.call(catalogChunkLoaders, `${language}/${namespace}/${chunk}`);
}

export async function loadCatalogChunk(language: string, namespace: string, chunk: string): Promise<Catalog> {
	const load = catalogChunkLoaders[`${language}/${namespace}/${chunk}`];
	if (!load) throw new Error(`no ${namespace}/${chunk} catalog for ${language}`);
	return load();
}

export async function loadCatalog(language: string, namespace: string): Promise<Catalog> {
	const chunks = getAllChunks(namespace);
	const parts = await Promise.all(chunks.map((chunk) => loadCatalogChunk(language, namespace, chunk)));
	return Object.assign({}, ...parts) as Catalog;
}