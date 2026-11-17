import { describe, expect, it } from "vitest";
import { groupEntityRefs, parseEntityRef, withEntityParams } from "./entityRefs";

describe("entityRefs", () => {
	it("splits at the first colon so ids may contain colons", () => {
		expect(parseEntityRef("region:emea:west")).toEqual({ entityType: "region", id: "emea:west" });
		expect(parseEntityRef("team")).toBeNull();
		expect(parseEntityRef(":abc")).toBeNull();
	});

	it("groups by type in first-seen order and drops duplicates", () => {
		expect([...groupEntityRefs(["team:a", "region:emea", "team:b", "team:a", "bad"])]).toEqual([
			["team", ["a", "b"]],
			["region", ["emea"]],
		]);
	});

	it("sends one repeated entity param per ref rather than a comma list", () => {
		expect(withEntityParams("/logs", ["team:a", "region:emea"])).toBe("/logs?entity=team%3Aa&entity=region%3Aemea");
		expect(withEntityParams("/logs?x=1", ["team:a"])).toBe("/logs?x=1&entity=team%3Aa");
		expect(withEntityParams("/logs", [])).toBe("/logs");
	});
});