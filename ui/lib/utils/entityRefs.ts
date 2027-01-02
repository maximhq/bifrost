// Log rows and log filters name organization records as "<entity_type>:<id>" strings.

/** One organization record, as a log row or filter names it. */
export interface EntityRef {
	entityType: string;
	id: string;
}

/** Splits "<entity_type>:<id>" at the first colon; ids may themselves contain colons. */
export function parseEntityRef(value: string): EntityRef | null {
	const sep = value.indexOf(":");
	if (sep <= 0 || sep === value.length - 1) return null;
	return { entityType: value.slice(0, sep), id: value.slice(sep + 1) };
}

/** The "<entity_type>:<id>" form the log APIs read and write. */
export function formatEntityRef(entityType: string, id: string): string {
	return `${entityType}:${id}`;
}

/** Groups refs by type, keeping the order types first appear in. Malformed values are dropped. */
export function groupEntityRefs(values: readonly string[] | null | undefined): Map<string, string[]> {
	const groups = new Map<string, string[]>();
	for (const value of values ?? []) {
		const ref = parseEntityRef(value);
		if (!ref) continue;
		const ids = groups.get(ref.entityType) ?? [];
		if (!ids.includes(ref.id)) ids.push(ref.id);
		groups.set(ref.entityType, ids);
	}
	return groups;
}

/**
 * Appends one `entity=` param per ref to a request path. The log APIs AND repeated params, and the
 * object `params` RTK Query serializes would comma-join an array instead.
 */
export function withEntityParams(path: string, entity: readonly string[] | null | undefined): string {
	const query = new URLSearchParams();
	for (const value of entity ?? []) {
		if (value) query.append("entity", value);
	}
	const qs = query.toString();
	if (!qs) return path;
	return `${path}${path.includes("?") ? "&" : "?"}${qs}`;
}