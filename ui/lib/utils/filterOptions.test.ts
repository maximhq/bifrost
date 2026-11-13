import { describe, expect, it } from "vitest";
import { withSelectedOptions } from "./filterOptions";

describe("withSelectedOptions", () => {
	it("keeps the available options in order", () => {
		expect(withSelectedOptions(["beta", "gamma"], [])).toEqual(["beta", "gamma"]);
	});

	it("keeps a selected value the new project no longer offers", () => {
		expect(withSelectedOptions(["beta"], ["alpha"])).toEqual(["beta", "alpha"]);
	});

	it("does not repeat a value that is both selected and available", () => {
		expect(withSelectedOptions(["alpha", "beta"], ["alpha"])).toEqual(["alpha", "beta"]);
	});

	it("shows the selection when the options are empty or not loaded", () => {
		expect(withSelectedOptions([], ["prod"])).toEqual(["prod"]);
		expect(withSelectedOptions(undefined, ["prod"])).toEqual(["prod"]);
		expect(withSelectedOptions(null, ["prod"])).toEqual(["prod"]);
	});
});