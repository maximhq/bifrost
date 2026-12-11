import { describe, expect, it } from "vitest";
import { entityRbacResource, entityTypeFromRbacResource } from "./entityRbac";

// Every entity type, built-in or custom, is gated by its own resource.
describe("entityRbacResource", () => {
	it("names one resource per type", () => {
		expect(entityRbacResource("team")).toBe("Entities:team");
		expect(entityRbacResource("business_unit")).toBe("Entities:business_unit");
		expect(entityRbacResource("region")).toBe("Entities:region");
	});

	it("reads the type back and ignores other resources", () => {
		expect(entityTypeFromRbacResource("Entities:customer")).toBe("customer");
		expect(entityTypeFromRbacResource("EntityTypes")).toBeUndefined();
		expect(entityTypeFromRbacResource("OrgUnits")).toBeUndefined();
	});
});