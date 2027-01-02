import type { EntityRecord } from "@/lib/types/entities";

export type ParentIdsByType = Record<string, string[]>;

export interface ParentLinkChanges {
	link: { type: string; id: string; primary: boolean }[];
	unlink: { type: string; id: string }[];
}

/** The records a record sits under, by type, primary first. */
export function parentIdsByType(record: Pick<EntityRecord, "parents">): ParentIdsByType {
	const byType: ParentIdsByType = {};
	const parents = [...(record.parents ?? [])].sort((a, b) => Number(b.is_primary) - Number(a.is_primary));
	for (const parent of parents) (byType[parent.entity_type] ??= []).push(parent.id);
	return byType;
}

/** The link writes that take a record from its current parents to the wanted ones. A type the user
 * did not touch is left alone; one they did always ends with a primary, which fills `customer_id`. */
export function parentChanges(record: Pick<EntityRecord, "parents">, initial: ParentIdsByType, wanted: ParentIdsByType): ParentLinkChanges {
	const changes: ParentLinkChanges = { link: [], unlink: [] };
	for (const [type, ids] of Object.entries(wanted)) {
		const before = initial[type] ?? [];
		if (before.length === ids.length && before.every((id) => ids.includes(id))) continue;
		const current = (record.parents ?? []).filter((parent) => parent.entity_type === type);
		for (const parent of current) if (!ids.includes(parent.id)) changes.unlink.push({ type, id: parent.id });
		const primary = current.find((parent) => parent.is_primary && ids.includes(parent.id))?.id ?? ids[0];
		for (const id of ids) {
			const link = current.find((parent) => parent.id === id);
			if (!link || (id === primary && !link.is_primary)) changes.link.push({ type, id, primary: id === primary });
		}
	}
	return changes;
}