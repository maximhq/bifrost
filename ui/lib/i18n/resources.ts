import { ENTERPRISE_NAMESPACES, enterpriseResources } from "@enterprise/lib/i18n/resources";
import commonEn from "@/locales/en/common.json";
import shellEn from "@/locales/en/shell.json";
import type loginEn from "@/locales/en/login.json";
import type observabilityEn from "@/locales/en/observability.json";
import type modelsEn from "@/locales/en/models.json";
import type mcpEn from "@/locales/en/mcp.json";
import type governanceEn from "@/locales/en/governance.json";
import type configEn from "@/locales/en/config.json";
import type liveEn from "@/locales/en/live.json";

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
	"live",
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
	live: typeof liveEn;
};

// Only common and shell English catalogs ship in the entry bundle; other namespaces load on demand.
export const resources = {
	en: {
		...enterpriseResources.en,
		common: commonEn,
		shell: shellEn,
	},
} as const;

type Catalog = Record<string, unknown>;

// Non-eager English catalogs and every other language are separate chunks fetched on first use.
const catalogLoaders = import.meta.glob<Catalog>(
	[
		"/locales/*/*.json",
		"@enterprise/locales/*/*.json",
		"!/locales/en/common.json",
		"!/locales/en/shell.json",
		"!**/enterprise/locales/en/*.json",
	],
	{
		import: "default",
	},
);

const loaderByLocale = new Map<string, () => Promise<Catalog>>();
for (const [file, load] of Object.entries(catalogLoaders)) {
	const match = /\/([^/]+)\/([^/]+)\.json$/.exec(file);
	if (match) loaderByLocale.set(`${match[1]}/${match[2]}`, load);
}

export async function loadCatalog(language: string, namespace: string): Promise<Catalog> {
	const load = loaderByLocale.get(`${language}/${namespace}`);
	if (!load) throw new Error(`no ${namespace} catalog for ${language}`);
	return load();
}