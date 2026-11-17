import i18n from "@/lib/i18n";
import { OWNER_TYPE_USER } from "@/lib/types/entities";

// Bulk rotation returns one previous_value_expires_at per key, each computed from
// its own time.Now() on the server, so the deadlines in one response can differ.

/**
 * Picks the single grace deadline to show for a bulk rotation: the latest
 * deadline across the returned keys, i.e. the time after which no retired
 * value authenticates anymore. Returns null when no key has a grace window.
 */
export function latestGraceDeadline(virtualKeys: { previous_value_expires_at?: string | null }[]): string | null {
	let latest: string | null = null;
	for (const vk of virtualKeys) {
		const deadline = vk.previous_value_expires_at;
		if (deadline && (latest === null || new Date(deadline).getTime() > new Date(latest).getTime())) {
			latest = deadline;
		}
	}
	return latest;
}

type OwnerFields = {
	owner_type?: string;
	owner_id?: string;
	owner?: { type: string; id: string; name: string } | null;
	assigned_user?: { name: string; email: string } | null;
};

/**
 * Renders the "Assigned To" label for a virtual key, or null when it is assigned to nothing. A key
 * has at most one owner: a record of any entity type, or a user.
 *
 * typeName turns a type slug into its display name; without one the slug is shown. Shared by the
 * table cell and the CSV export so the two cannot drift.
 */
export function assignedToLabel(vk: OwnerFields, typeName: (slug: string) => string = (slug) => slug): string | null {
	const ownerType = vk.owner?.type ?? vk.owner_type;
	if (ownerType && ownerType !== OWNER_TYPE_USER) {
		return i18n.t("virtualKeys.ownerNamed", { ns: "models", type: typeName(ownerType), name: vk.owner?.name || vk.owner_id || "" });
	}
	if (vk.assigned_user) return i18n.t("virtualKeys.userNamed", { ns: "models", name: vk.assigned_user.name || vk.assigned_user.email });
	if (ownerType === OWNER_TYPE_USER && vk.owner?.name) return i18n.t("virtualKeys.userNamed", { ns: "models", name: vk.owner.name });
	return null;
}

/**
 * Renders the "Assigned To" cell for the CSV export.
 *
 * A blank cell in a spreadsheet reads as "assigned to nobody", so an assignee the server could not
 * resolve says so. `assigned_user` is absent (not null) exactly in that case; null is a resolved
 * "no user". A record owner rides on the row itself, so it is never the unresolved case.
 */
export function csvAssignedToCell(vk: OwnerFields, typeName?: (slug: string) => string): string {
	const label = assignedToLabel(vk, typeName);
	if (label) return label;
	if (!vk.owner_type && vk.assigned_user === undefined) return i18n.t("virtualKeys.unknownNotResolved", { ns: "models" });
	return "";
}