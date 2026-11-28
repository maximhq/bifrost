import type { TreeRoute } from "./constants";

export const POSITIONS_COOKIE = "bf-routing-tree-positions";

export interface PositionCookie {
	fingerprint: string;
	positions: Record<string, { x: number; y: number }>;
	viewport?: { x: number; y: number; zoom: number };
}

/**
 * Changes whenever a router is added, deleted, or edited in anything the tree draws. It hashes
 * that content into a few characters, as it is stored in the layout cookie, which browsers refuse
 * past about 4 KB. A router's targets are read, not its updated_at: saving targets leaves that as is.
 */
export function computeFingerprint(rules: TreeRoute[]): string {
	return hashText(
		rules
			.map((r) => JSON.stringify([r.id, r.cel_expression, r.scope, r.scope_id, r.priority, r.enabled, r.chain, r.targets]))
			.sort()
			.join("|"),
	);
}

/**
 * hashText is cyrb53, a 53-bit non-cryptographic string hash, written in base 36. Two router sets
 * that hash alike would only keep a saved layout for routers that changed.
 */
function hashText(text: string): string {
	let h1 = 0xdeadbeef;
	let h2 = 0x41c6ce57;
	for (let i = 0; i < text.length; i++) {
		const ch = text.charCodeAt(i);
		h1 = Math.imul(h1 ^ ch, 2654435761);
		h2 = Math.imul(h2 ^ ch, 1597334677);
	}
	h1 = Math.imul(h1 ^ (h1 >>> 16), 2246822507) ^ Math.imul(h2 ^ (h2 >>> 13), 3266489909);
	h2 = Math.imul(h2 ^ (h2 >>> 16), 2246822507) ^ Math.imul(h1 ^ (h1 >>> 13), 3266489909);
	return (4294967296 * (2097151 & h2) + (h1 >>> 0)).toString(36);
}