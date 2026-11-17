import { beforeAll, describe, expect, it } from "vitest";
import i18n from "@/lib/i18n";
import { assignedToLabel, csvAssignedToCell, latestGraceDeadline } from "./virtualKeysTable.utils";

beforeAll(async () => {
	await i18n.changeLanguage("en");
});

describe("latestGraceDeadline", () => {
	it("returns null when no rotated key has a grace window", () => {
		expect(latestGraceDeadline([])).toBeNull();
		expect(latestGraceDeadline([{ previous_value_expires_at: null }, {}])).toBeNull();
	});

	it("returns the sole deadline when only one key carries one", () => {
		expect(latestGraceDeadline([{ previous_value_expires_at: null }, { previous_value_expires_at: "2026-08-28T10:00:00Z" }])).toBe(
			"2026-08-28T10:00:00Z",
		);
	});

	// The regression: the server stamps each key from its own time.Now(), so a bulk
	// response carries slightly different deadlines. "Previous keys remain valid
	// until X" must name a time after which NO retired value works, so X has to be
	// the latest deadline - not whichever key happened to come back first.
	it("returns the latest deadline when keys differ, regardless of response order", () => {
		const keys = [
			{ previous_value_expires_at: "2026-08-28T10:00:00.100Z" },
			{ previous_value_expires_at: "2026-08-28T10:00:00.350Z" },
			{ previous_value_expires_at: "2026-08-28T10:00:00.225Z" },
		];
		expect(latestGraceDeadline(keys)).toBe("2026-08-28T10:00:00.350Z");
		expect(latestGraceDeadline([...keys].reverse())).toBe("2026-08-28T10:00:00.350Z");
	});

	it("ignores keys without a grace window when picking the latest", () => {
		expect(latestGraceDeadline([{}, { previous_value_expires_at: "2026-08-28T10:00:00.500Z" }, { previous_value_expires_at: null }])).toBe(
			"2026-08-28T10:00:00.500Z",
		);
	});
});

describe("assignedToLabel", () => {
	it("returns null when nothing owns the key", () => {
		expect(assignedToLabel({})).toBeNull();
		expect(assignedToLabel({ assigned_user: null })).toBeNull();
	});

	it("labels a record owner with its type name", () => {
		const typeName = (slug: string) => ({ team: "Team", customer: "Customer" })[slug] ?? slug;
		expect(assignedToLabel({ owner_type: "team", owner_id: "t1", owner: { type: "team", id: "t1", name: "Platform" } }, typeName)).toBe(
			"Team: Platform",
		);
		expect(assignedToLabel({ owner_type: "customer", owner_id: "c1", owner: { type: "customer", id: "c1", name: "Acme" } }, typeName)).toBe(
			"Customer: Acme",
		);
	});

	it("falls back to the slug and id when the owner is not named", () => {
		expect(assignedToLabel({ owner_type: "department", owner_id: "d1" })).toBe("department: d1");
	});

	it("labels user assignments", () => {
		expect(assignedToLabel({ assigned_user: { name: "Ada", email: "ada@acme.com" } })).toBe("User: Ada");
		expect(assignedToLabel({ assigned_user: { name: "", email: "ada@acme.com" } })).toBe("User: ada@acme.com");
	});

	it("prefers a record owner over a user", () => {
		expect(
			assignedToLabel({
				owner_type: "customer",
				owner_id: "c1",
				owner: { type: "customer", id: "c1", name: "Acme" },
				assigned_user: { name: "Ada", email: "ada@acme.com" },
			}),
		).toBe("customer: Acme");
	});
});

describe("csvAssignedToCell", () => {
	it("is blank for a resolved key with no owner", () => {
		expect(csvAssignedToCell({ assigned_user: null })).toBe("");
	});

	it("says so when the assignee was not resolved", () => {
		expect(csvAssignedToCell({})).toBe("Unknown (not resolved)");
	});

	it("names a record owner, which is on the row either way", () => {
		expect(csvAssignedToCell({ owner_type: "team", owner_id: "t1", owner: { type: "team", id: "t1", name: "Platform" } })).toBe(
			"team: Platform",
		);
		expect(csvAssignedToCell({ assigned_user: { name: "Ada", email: "ada@acme.com" } })).toBe("User: Ada");
	});
});