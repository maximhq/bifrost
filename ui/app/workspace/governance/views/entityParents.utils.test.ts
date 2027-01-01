import type { EntityParent } from "@/lib/types/entities";
import { describe, expect, it } from "vitest";
import { parentChanges, parentIdsByType } from "./entityParents.utils";

const parent = (id: string, is_primary = false, entity_type = "customer"): EntityParent => ({ entity_type, id, name: id, is_primary });

describe("parentChanges", () => {
	const changes = (parents: EntityParent[], wanted: Record<string, string[]>) =>
		parentChanges({ parents }, parentIdsByType({ parents }), wanted);

	it("links the first parent as primary", () => {
		expect(changes([], { customer: ["a", "b"] })).toEqual({
			link: [
				{ type: "customer", id: "a", primary: true },
				{ type: "customer", id: "b", primary: false },
			],
			unlink: [],
		});
	});

	it("keeps the primary when another parent is added", () => {
		expect(changes([parent("a", true)], { customer: ["a", "b"] }).link).toEqual([{ type: "customer", id: "b", primary: false }]);
	});

	it("makes a remaining parent primary when the primary is removed", () => {
		expect(changes([parent("a", true), parent("b")], { customer: ["b"] })).toEqual({
			link: [{ type: "customer", id: "b", primary: true }],
			unlink: [{ type: "customer", id: "a" }],
		});
	});

	it("removes the last parent", () => {
		expect(changes([parent("a", true)], { customer: [] })).toEqual({ link: [], unlink: [{ type: "customer", id: "a" }] });
	});

	it("leaves a type the user did not touch alone", () => {
		const parents = [parent("a"), parent("d", true, "division")];
		expect(changes(parents, { customer: ["a"], division: [] })).toEqual({ link: [], unlink: [{ type: "division", id: "d" }] });
	});
});