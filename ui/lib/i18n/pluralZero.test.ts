import { describe, expect, it } from "vitest";

import { withPluralZero } from "./pluralZero";

describe("withPluralZero", () => {
	it("gives plural messages at any depth their _other text for zero", () => {
		expect(
			withPluralZero({ files_one: "{{count}} arquivo", files_other: "{{count}} arquivos", nested: { days_other: "{{count}} dias" } }),
		).toEqual({
			files_zero: "{{count}} arquivos",
			files_one: "{{count}} arquivo",
			files_other: "{{count}} arquivos",
			nested: { days_zero: "{{count}} dias", days_other: "{{count}} dias" },
		});
	});

	it("keeps the text a catalog has of its own for zero", () => {
		const catalog = { found_zero: "Nenhuma opção", found_one: "{{count}} opção", found_other: "{{count}} opções" };
		expect(withPluralZero(catalog)).toEqual(catalog);
	});

	it("leaves lists and messages without plural forms as they are", () => {
		const catalog = { save: "Salvar", tips: ["um", "dois"] };
		expect(withPluralZero(catalog)).toEqual(catalog);
	});

	it("does not change the catalog it is given", () => {
		const catalog = { nested: { days_other: "{{count}} dias" } };
		withPluralZero(catalog);
		expect(catalog).toEqual({ nested: { days_other: "{{count}} dias" } });
	});
});