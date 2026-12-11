import type { ObjectStorageTagSpec, ObjectStorageTags, ObjectStorageTagTable } from "@/lib/types/config";

export const OBJECT_STORAGE_TAG_TABLES: ObjectStorageTagTable[] = ["logs", "mcp_logs", "agent_logs", "relay_logs"];
export const MAX_OBJECT_TAGS = 10;
const MAX_KEY_CHARS = 128;
const MAX_VALUE_CHARS = 256;
// Letters, decimal digits, spaces and + - = . _ : / @, the characters S3 accepts in tags.
const TAG_TEXT = /^[\p{L}\p{Nd} +\-=._:/@]*$/u;

export type TagRowError =
	| "keyRequired"
	| "keyTooLong"
	| "keyInvalid"
	| "keyReserved"
	| "keyDuplicate"
	| "keyCollides"
	| "valueRequired"
	| "valueTooLong"
	| "valueInvalid"
	| "valueVault";

// S3 stores tags as UTF-16, so lengths are UTF-16 positions, which is what a JS string's length counts.
const tagLength = (s: string) => s.length;

/** The metadata name an Azure store writes a key under, lowercased because Azure ignores case. */
export function azureMetadataName(key: string): string {
	if (!key) return "_";
	let name = "";
	let first = true;
	for (const ch of key) {
		if (/^[A-Za-z_]$/.test(ch)) name += ch;
		else if (/^[0-9]$/.test(ch)) name += (first ? "_" : "") + ch;
		else name += "_";
		first = false;
	}
	return name.toLowerCase();
}

const isEnvValue = (spec: ObjectStorageTagSpec) => spec.value?.type === "env" || !!spec.value?.ref?.startsWith("env.");

/** Per-row errors for one table's tags, mirroring the server's checks; an unset env var is only caught on save. */
export function tagRowErrors(rows: ObjectStorageTagSpec[]): (TagRowError | undefined)[] {
	const counts = new Map<string, number>();
	const azureNames = new Map<string, Set<string>>();
	for (const row of rows) {
		const key = row.key.trim();
		if (!key) continue;
		counts.set(key, (counts.get(key) ?? 0) + 1);
		const name = azureMetadataName(key);
		azureNames.set(name, (azureNames.get(name) ?? new Set()).add(key));
	}
	return rows.map((row) => {
		const key = row.key.trim();
		if (!key) return "keyRequired";
		if (tagLength(key) > MAX_KEY_CHARS) return "keyTooLong";
		if (!TAG_TEXT.test(key)) return "keyInvalid";
		if (key.toLowerCase().startsWith("aws:")) return "keyReserved";
		if ((counts.get(key) ?? 0) > 1) return "keyDuplicate";
		if ((azureNames.get(azureMetadataName(key))?.size ?? 0) > 1) return "keyCollides";
		if (row.field) return undefined;
		if (row.value?.type === "vault" || row.value?.ref?.startsWith("vault.")) return "valueVault";
		if (isEnvValue(row)) return row.value?.ref?.trim() ? undefined : "valueRequired";
		const value = row.value?.value ?? "";
		if (!value) return "valueRequired";
		if (tagLength(value) > MAX_VALUE_CHARS) return "valueTooLong";
		if (!TAG_TEXT.test(value)) return "valueInvalid";
		return undefined;
	});
}

/** The configured tables with a row error or more than the tag limit, in tab order. */
export function tablesWithErrors(tags: ObjectStorageTags | undefined): ObjectStorageTagTable[] {
	return OBJECT_STORAGE_TAG_TABLES.filter((table) => {
		const rows = tags?.[table];
		return !!rows && (rows.length > MAX_OBJECT_TAGS || tagRowErrors(rows).some(Boolean));
	});
}

/** True when any configured table has a row error or more than the tag limit. */
export function hasTagErrors(tags: ObjectStorageTags | undefined): boolean {
	return tablesWithErrors(tags).length > 0;
}

/** A stable form for comparing tag configs: tables in a fixed order, and none at all treated like an empty object. */
export function normalizeTags(tags: ObjectStorageTags | undefined): string {
	const out: [string, { key: string; field?: string; value?: string; env?: boolean }[]][] = [];
	for (const table of OBJECT_STORAGE_TAG_TABLES) {
		const rows = tags?.[table];
		if (!rows) continue;
		out.push([
			table,
			rows.map((r) => {
				if (r.field) return { key: r.key, field: r.field };
				// A reference compares by what it names, never by its resolved value.
				const env = !!r.value?.ref;
				return { key: r.key, value: env ? r.value?.ref : r.value?.value || "", env: env || undefined };
			}),
		]);
	}
	return JSON.stringify(out);
}

/** The tags with one table's rows replaced, or removed (back to defaults) when rows is undefined. Never returns undefined, so a reset is still sent on save. */
export function withTable(
	tags: ObjectStorageTags | undefined,
	table: ObjectStorageTagTable,
	rows: ObjectStorageTagSpec[] | undefined,
): ObjectStorageTags {
	const next: ObjectStorageTags = { ...(tags ?? {}) };
	if (rows === undefined) delete next[table];
	else next[table] = rows;
	return next;
}

/** The editor's row ids: kept while the row count holds, made anew when rows were replaced, such as by a reset. */
export function syncRowIds(ids: string[], length: number, makeId: () => string): string[] {
	return ids.length === length ? ids : Array.from({ length }, makeId);
}

/** The row ids after removing the row at index, so every later row keeps its own id. */
export function rowIdsAfterRemove(ids: string[], index: number): string[] {
	return ids.filter((_, i) => i !== index);
}

/**
 * The editor's row ids after a render. A reset back to the defaults replaces every row, so it gets new ids; the
 * first edit of the defaults keeps them, so the input being typed in stays mounted.
 */
export function rowIdsForTable(ids: string[], wasCustom: boolean, isCustom: boolean, length: number, makeId: () => string): string[] {
	return syncRowIds(wasCustom && !isCustom ? [] : ids, length, makeId);
}