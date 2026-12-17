import { describe, expect, it } from "vitest";
import i18n from "@/lib/i18n";
import { renameRunSchema, reviewScoreSchema } from "./schemas";

// The rename dialog and the review form refuse what the run endpoints would, so the error shows under
// the field instead of after a failed request.
const messages = (result: { success: boolean; error?: { issues: { message: string }[] } }) =>
	result.success ? [] : (result.error?.issues.map((issue) => issue.message) ?? []);

describe("renameRunSchema", () => {
	it("trims the name it accepts", () => {
		const result = renameRunSchema.safeParse({ name: "  nightly  " });
		expect(result.success && result.data.name).toBe("nightly");
	});

	it("refuses an empty or blank name", () => {
		expect(messages(renameRunSchema.safeParse({ name: "   " }))).toEqual([i18n.t("validation.nameIsRequired", { ns: "common" })]);
	});

	it("refuses a name longer than the server accepts", () => {
		expect(renameRunSchema.safeParse({ name: "a".repeat(255) }).success).toBe(true);
		expect(messages(renameRunSchema.safeParse({ name: "a".repeat(256) }))).toEqual([
			i18n.t("validation.nameMustBe255CharactersOrFewer", { ns: "common" }),
		]);
	});
});

describe("renameRunSchema length", () => {
	it("counts characters the way the server does, not UTF-16 units", () => {
		expect(renameRunSchema.safeParse({ name: "🚀".repeat(128) }).success).toBe(true);
		expect(renameRunSchema.safeParse({ name: "🚀".repeat(255) }).success).toBe(true);
		expect(renameRunSchema.safeParse({ name: "🚀".repeat(256) }).success).toBe(false);
	});
});

describe("reviewScoreSchema", () => {
	it("requires a score", () => {
		expect(messages(reviewScoreSchema().safeParse({ score: "  ", note: "" }))).toEqual([
			i18n.t("validation.scoreIsRequired", { ns: "common" }),
		]);
	});

	it("takes any text for a score without a numeric style", () => {
		expect(reviewScoreSchema().safeParse({ score: "good", note: "" }).success).toBe(true);
		expect(reviewScoreSchema("multiselect").safeParse({ score: "3", note: "" }).success).toBe(true);
	});

	it("refuses a typed score too large to send, except as a choice label", () => {
		expect(reviewScoreSchema().safeParse({ score: "1e400", note: "" }).success).toBe(false);
		expect(reviewScoreSchema("multiselect").safeParse({ score: "1e400", note: "" }).success).toBe(true);
	});

	it("takes only a finite number for a number or scale evaluator", () => {
		for (const style of ["number", "scale"] as const) {
			expect(reviewScoreSchema(style).safeParse({ score: " 4.5 ", note: "" }).success).toBe(true);
			expect(messages(reviewScoreSchema(style).safeParse({ score: "good", note: "" }))).toEqual([
				i18n.t("validation.scoreMustBeANumber", { ns: "common" }),
			]);
			expect(reviewScoreSchema(style).safeParse({ score: "1e999", note: "" }).success).toBe(false);
		}
	});

	it("takes the locale's decimal mark for a number or scale evaluator", () => {
		for (const style of ["number", "scale"] as const) {
			expect(reviewScoreSchema(style, "de").safeParse({ score: "1,5", note: "" }).success).toBe(true);
			expect(reviewScoreSchema(style, "en").safeParse({ score: "1.5", note: "" }).success).toBe(true);
			expect(reviewScoreSchema(style, "de").safeParse({ score: "1,5,5", note: "" }).success).toBe(false);
		}
	});
});