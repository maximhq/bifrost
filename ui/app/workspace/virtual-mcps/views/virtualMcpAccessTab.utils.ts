import type { VirtualKey } from "@/lib/types/governance";
import { OWNER_TYPE_USER } from "@/lib/types/entities";

/** The record or user a virtual key belongs to, as the access tab names it. type is an entity type slug or "user". */
export interface VirtualKeyOwner {
	type: string;
	name: string;
}

type OwnerFields = Pick<VirtualKey, "owner_type" | "owner_id" | "owner" | "assigned_user">;

/**
 * Who a virtual key belongs to, so granting it access to a Virtual MCP can say whose key it is first:
 * the record that owns it, or the user it is assigned to. A key has at most one owner; a name falls
 * back to the id (or a user's email) when it was not loaded with the key.
 */
export function virtualKeyOwner(vk: OwnerFields | null | undefined): VirtualKeyOwner | undefined {
	if (vk?.owner_type && vk.owner_type !== OWNER_TYPE_USER) return { type: vk.owner_type, name: vk.owner?.name || vk.owner_id || "" };
	if (vk?.assigned_user) return { type: OWNER_TYPE_USER, name: vk.assigned_user.name || vk.assigned_user.email || vk.assigned_user.id };
	if (vk?.owner_type === OWNER_TYPE_USER) return { type: OWNER_TYPE_USER, name: vk.owner?.name || vk.owner_id || "" };
	return undefined;
}
/** What picking a key for a Virtual MCP leads to: confirm whose key it is, assign it, or retry. */
export type PickedVirtualKey = { outcome: "owned"; owner: VirtualKeyOwner } | { outcome: "unowned" } | { outcome: "lookupFailed" };

/**
 * Whether a key says who it belongs to: any owner settles it, and otherwise only an assignee the
 * server resolved does - a user, or null for a key nobody holds. The server omits assigned_user when
 * its assignee lookup failed, and an omitted field is not "unassigned".
 */
function ownershipSettled(vk: OwnerFields | null | undefined): boolean {
	if (!vk) return false;
	if (vk.owner_type) return true;
	return vk.assigned_user !== undefined;
}

/**
 * Decides what picking a key leads to. The key is read with fetchKey, since the picker's own row can
 * name an owner it no longer has. A failed read, or one that still leaves the owner unknown, is
 * reported as such rather than read as an unowned key, since that would assign another entity's key
 * without the confirmation.
 */
export async function resolvePickedVirtualKey(fetchKey: () => Promise<OwnerFields | null | undefined>): Promise<PickedVirtualKey> {
	let vk: OwnerFields | null | undefined;
	try {
		vk = await fetchKey();
	} catch {
		return { outcome: "lookupFailed" };
	}
	if (!ownershipSettled(vk)) return { outcome: "lookupFailed" };
	const owner = virtualKeyOwner(vk);
	return owner ? { outcome: "owned", owner } : { outcome: "unowned" };
}