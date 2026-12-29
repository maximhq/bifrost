// Groups top-level sections of large namespaces into separate lazy chunks so routes wait only
// for the sections they render, while keeping small sections together in a single "core" chunk
// to avoid a fan-out of tiny HTTP/1.1 requests.
export const SPLIT_NAMESPACE_CHUNKS = {
	governance: {
		webhooks: ["webhooks"],
	},
	models: {
		providers: ["providers"],
		routing: ["routing"],
		virtualKeys: ["virtualKeys"],
		customPricing: ["customPricing"],
	},
	config: {
		relays: ["relays"],
		warp: ["warp"],
		mcpSettings: ["mcpSettings"],
		skillsRepo: ["skillsRepo"],
		security: ["security"],
	},
	observability: {
		logs: ["logs"],
		agents: ["agentLogs", "agentGateway"],
		relayLogs: ["relayLogs"],
	},
	mcp: {
		registry: ["registry"],
		secondary: ["sessions", "library", "virtualMcps", "openapi", "oauthGrants"],
	},
} as const satisfies Record<string, Record<string, readonly string[]>>;

export type SplitNamespace = keyof typeof SPLIT_NAMESPACE_CHUNKS;

export const CORE_CHUNK = "core";
export const FULL_CHUNK = "full";

export function isSplitNamespace(namespace: string): namespace is SplitNamespace {
	return Object.prototype.hasOwnProperty.call(SPLIT_NAMESPACE_CHUNKS, namespace);
}

const sectionToChunkByNs = new Map<string, Map<string, string>>();
const chunksByNs = new Map<string, readonly string[]>();

for (const [ns, groups] of Object.entries(SPLIT_NAMESPACE_CHUNKS)) {
	const map = new Map<string, string>();
	const names: string[] = [CORE_CHUNK];
	for (const [chunkName, sections] of Object.entries(groups)) {
		names.push(chunkName);
		for (const section of sections) map.set(section, chunkName);
	}
	sectionToChunkByNs.set(ns, map);
	chunksByNs.set(ns, names);
}

/** Returns the chunk name that holds `section` inside `namespace`. */
export function getChunkName(namespace: string, section: string): string {
	if (!isSplitNamespace(namespace)) return FULL_CHUNK;
	return sectionToChunkByNs.get(namespace)?.get(section) ?? CORE_CHUNK;
}

/** Returns every chunk name emitted for `namespace`. */
export function getAllChunks(namespace: string): readonly string[] {
	return chunksByNs.get(namespace) ?? [FULL_CHUNK];
}

/** Extracts the top-level keys of `catalog` that belong to `chunk` of `namespace`. */
export function sliceCatalogForChunk(catalog: Record<string, unknown>, namespace: string, chunk: string): Record<string, unknown> {
	if (!isSplitNamespace(namespace) || chunk === FULL_CHUNK) return catalog;
	const sectionMap = sectionToChunkByNs.get(namespace);
	const out: Record<string, unknown> = {};
	for (const [key, value] of Object.entries(catalog)) {
		const target = sectionMap?.get(key) ?? CORE_CHUNK;
		if (target === chunk) out[key] = value;
	}
	return out;
}

export interface ParsedCatalogSpec {
	readonly namespace: string;
	readonly section: string | null;
}

/** Parses `"models"` (full namespace) or `"models/providers"` (single top-level section). */
export function parseCatalogSpec(spec: string): ParsedCatalogSpec {
	const slash = spec.indexOf("/");
	if (slash === -1) return { namespace: spec, section: null };
	return { namespace: spec.slice(0, slash), section: spec.slice(slash + 1) };
}

export interface CatalogChunkTarget {
	readonly namespace: string;
	readonly chunk: string;
}

/** Expands namespace and `namespace/section` specs into deduplicated `(namespace, chunk)` pairs. */
export function resolveSpecsToChunks(specs: readonly string[]): CatalogChunkTarget[] {
	const seen = new Set<string>();
	const targets: CatalogChunkTarget[] = [];
	const add = (namespace: string, chunk: string) => {
		const id = `${namespace}/${chunk}`;
		if (seen.has(id)) return;
		seen.add(id);
		targets.push({ namespace, chunk });
	};
	for (const spec of specs) {
		const { namespace, section } = parseCatalogSpec(spec);
		if (section === null) {
			for (const chunk of getAllChunks(namespace)) add(namespace, chunk);
		} else {
			add(namespace, getChunkName(namespace, section));
		}
	}
	return targets;
}