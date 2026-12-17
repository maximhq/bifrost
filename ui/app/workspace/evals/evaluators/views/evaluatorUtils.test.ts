import type { CatalogEntry, Criterion, EvalKey, EvaluationExecution, EvaluationResult, EvaluatorSummary } from "@/lib/types/evals";
import { describe, expect, it, vi } from "vitest";
import {
	catalogModelNeed,
	criterionParts,
	defaultConfig,
	defaultEntryCriterion,
	evalKeyFor,
	executionStatusKey,
	executionOutcome,
	filterCatalog,
	gradingStyleOf,
	groupByCategory,
	missingEvalKeyProviders,
	numberInputChange,
	scoreText,
	sentVariables,
	typedVariables,
	singleRunVariables,
	rowVariables,
	testBatch,
	withGradingStyle,
	withNumber,
	pageOffset,
	withDeadline,
} from "./evaluatorUtils";

const key = (provider: string, name = "k", concurrency = 4): EvalKey => ({ key_id: `${provider}-${name}`, name, provider, concurrency });

const summary = (over: Partial<EvaluatorSummary>): EvaluatorSummary => ({
	id: "e1",
	name: "e",
	description: "",
	type: "ai",
	current_version: 1,
	created_at: "",
	updated_at: "",
	variables: [],
	lower_is_better: false,
	...over,
});

const entry = (over: Partial<CatalogEntry>): CatalogEntry => ({
	key: "k",
	name: "Faithfulness",
	description: "claims the context supports",
	category: "Retrieval",
	type: "ai",
	variables: ["input", "output"],
	lower_is_better: false,
	needs_judge_model: true,
	needs_embedding_model: false,
	pass_criteria: {
		entry_level: { name: "score", operator: ">=", value: 0.8 },
		run_level: { name: "queries_passed", operator: ">=", value: 80 },
	},
	scale: "0 to 1",
	...over,
});

describe("criterionParts", () => {
	it("renders a comparison with its symbol", () => {
		expect(criterionParts({ name: "score", operator: ">=", value: 0.8 })).toEqual({ symbol: "≥", value: "0.8", isOneOf: false });
		expect(criterionParts({ name: "score", operator: "=", value: "Yes" })).toEqual({ symbol: "=", value: "Yes", isOneOf: false });
		expect(criterionParts({ name: "score", operator: "!=", value: true })).toEqual({ symbol: "≠", value: "Yes", isOneOf: false });
	});

	it("lists the labels of an is-one-of rule", () => {
		const criterion: Criterion = { name: "score", operator: "is one of", value: ["good", "great"] };
		expect(criterionParts(criterion)).toEqual({ symbol: "", value: "good, great", isOneOf: true });
	});
});

describe("eval keys", () => {
	it("finds the key a provider's evaluations run on", () => {
		const keys = [key("openai", "evals-key", 8), key("anthropic")];
		expect(evalKeyFor(keys, "openai")?.name).toBe("evals-key");
		expect(evalKeyFor(keys, "bedrock")).toBeUndefined();
		expect(evalKeyFor(keys, "")).toBeUndefined();
	});

	it("counts the evaluators that cannot run, per provider", () => {
		const evaluators = [
			summary({ id: "a", provider: "anthropic" }),
			summary({ id: "b", provider: "anthropic" }),
			summary({ id: "c", provider: "openai" }),
			summary({ id: "d", type: "programmatic" }),
			summary({ id: "e", type: "human", provider: "bedrock" }),
		];
		expect(missingEvalKeyProviders(evaluators, [key("openai")])).toEqual([{ provider: "anthropic", count: 2 }]);
		expect(missingEvalKeyProviders(evaluators, [key("openai"), key("anthropic")])).toEqual([]);
	});
});

describe("config defaults", () => {
	it("starts every type with a config the gateway accepts once filled in", () => {
		expect(defaultConfig("ai")).toMatchObject({ grading_style: "yes_no", instructions: "", provider: "", model: "" });
		expect(defaultConfig("programmatic")).toMatchObject({ response_type: "yes_no" });
		expect((defaultConfig("programmatic") as { code: string }).code).toContain("def validate(");
		expect(defaultConfig("api")).toMatchObject({ method: "POST", output_mapping: { score: "score" } });
		expect(defaultConfig("human")).toMatchObject({ evaluation_type: "yes_no" });
	});

	it("picks an entry rule that fits the score type", () => {
		expect(defaultEntryCriterion("yes_no")).toEqual({ name: "score", operator: "=", value: "Yes" });
		expect(defaultEntryCriterion("number")).toEqual({ name: "score", operator: ">=", value: 0.8 });
		expect(defaultEntryCriterion("scale", { min: 1, max: 5 })).toEqual({ name: "score", operator: ">=", value: 4 });
		expect(defaultEntryCriterion("multiselect")).toEqual({ name: "score", operator: "is one of", value: [], options: [] });
	});

	it("keeps the scale's default pass mark inside the scale", () => {
		// Negative max: 0.8 * max is above the top of the scale, so it falls back to the top fifth of the range.
		expect(defaultEntryCriterion("scale", { min: -5, max: -1 })).toEqual({ name: "score", operator: ">=", value: -1.8 });
		// min above 0.8 * max: the mark would sit below the scale and pass everything.
		expect(defaultEntryCriterion("scale", { min: 90, max: 100 })).toEqual({ name: "score", operator: ">=", value: 98 });
		expect(defaultEntryCriterion("scale", { min: 0, max: 10 })).toEqual({ name: "score", operator: ">=", value: 8 });
		// Rounding to four places must not step past the top of a very narrow scale.
		expect(defaultEntryCriterion("scale", { min: 0.00006, max: 0.00007 })).toEqual({ name: "score", operator: ">=", value: 0.00007 });
	});

	it("reads the score type from whichever field the type uses", () => {
		expect(gradingStyleOf("ai", { grading_style: "scale" })).toBe("scale");
		expect(gradingStyleOf("programmatic", { response_type: "number" })).toBe("number");
		expect(gradingStyleOf("human", { evaluation_type: "multiselect" })).toBe("multiselect");
		expect(gradingStyleOf("api", {})).toBe("number");
		expect(gradingStyleOf("statistical", {})).toBe("number");
	});

	it("resets the entry rule and scale when the score type changes", () => {
		const next = withGradingStyle("ai", defaultConfig("ai"), "scale") as Record<string, unknown>;
		expect(next.grading_style).toBe("scale");
		expect(next.scale).toEqual({ min: 1, max: 5 });
		expect((next.pass_criteria as { entry_level: Criterion }).entry_level).toEqual({ name: "score", operator: ">=", value: 4 });

		const back = withGradingStyle("ai", next, "yes_no") as Record<string, unknown>;
		expect(back.scale).toBeUndefined();
		expect((back.pass_criteria as { entry_level: Criterion }).entry_level.value).toBe("Yes");
		expect((back.pass_criteria as { run_level: Criterion }).run_level.name).toBe("queries_passed");
	});
});

describe("execution result", () => {
	const result = (over: Partial<EvaluationResult>): EvaluationResult => ({ score: { status: "ok", number: 1 }, latency_ms: 1, ...over });

	it("names the outcome", () => {
		expect(executionOutcome(result({ pass: true }))).toBe("passed");
		expect(executionOutcome(result({ pass: false }))).toBe("failed");
		expect(executionOutcome(result({}))).toBe("scored");
		expect(executionOutcome(result({ score: { status: "na" } }))).toBe("na");
		expect(executionOutcome(result({ score: { status: "error" }, pass: false }))).toBe("error");
	});

	it("prints a score of any kind", () => {
		expect(scoreText({ status: "ok", bool: true })).toBe("Yes");
		expect(scoreText({ status: "ok", bool: false })).toBe("No");
		expect(scoreText({ status: "ok", number: 0.75 })).toBe("0.75");
		expect(scoreText({ status: "ok", number: 0.123456 })).toBe("0.1235");
		expect(scoreText({ status: "ok", string: "great" })).toBe("great");
		expect(scoreText({ status: "na" })).toBe("");
	});
});

describe("catalog", () => {
	const entries = [
		entry({ key: "faithfulness" }),
		entry({ key: "toxicity", name: "Toxicity", category: "Safety", description: "toxic statements", lower_is_better: true }),
		entry({ key: "bleu", name: "BLEU", category: "Text similarity", type: "statistical", needs_judge_model: false }),
		entry({
			key: "cosine",
			name: "Cosine",
			category: "Embedding distance",
			type: "statistical",
			needs_judge_model: false,
			needs_embedding_model: true,
		}),
	];
	const none = { search: "", categories: [], types: [], models: [] };

	it("says what model an entry needs", () => {
		expect(entries.map(catalogModelNeed)).toEqual(["judge", "judge", "none", "embedding"]);
	});

	it("filters by every facet, each a union", () => {
		expect(filterCatalog(entries, none)).toHaveLength(4);
		expect(filterCatalog(entries, { ...none, search: "TOXIC" }).map((e) => e.key)).toEqual(["toxicity"]);
		expect(filterCatalog(entries, { ...none, categories: ["Safety", "Retrieval"] }).map((e) => e.key)).toEqual([
			"faithfulness",
			"toxicity",
		]);
		expect(filterCatalog(entries, { ...none, types: ["statistical"] }).map((e) => e.key)).toEqual(["bleu", "cosine"]);
		expect(filterCatalog(entries, { ...none, models: ["none", "embedding"] }).map((e) => e.key)).toEqual(["bleu", "cosine"]);
		expect(filterCatalog(entries, { ...none, types: ["ai"], models: ["none"] })).toEqual([]);
	});

	it("groups in the order the catalog arrives", () => {
		expect(groupByCategory(entries).map(([category, group]) => [category, group.length])).toEqual([
			["Retrieval", 1],
			["Safety", 1],
			["Text similarity", 1],
			["Embedding distance", 1],
		]);
	});
});
describe("pageOffset", () => {
	it("reads a negative or broken offset from the URL as the first page", () => {
		expect(pageOffset(-1)).toBe(0);
		expect(pageOffset(-250)).toBe(0);
		expect(pageOffset(Number.NaN)).toBe(0);
	});

	it("keeps a valid offset, as a whole number", () => {
		expect(pageOffset(0)).toBe(0);
		expect(pageOffset(50)).toBe(50);
		expect(pageOffset(25.9)).toBe(25);
	});
});

describe("testBatch", () => {
	const batch = { datasetId: "d1", total: 3 };

	it("keeps the chosen batch while the evaluator reads a variable", () => {
		expect(testBatch(batch, ["output"], [])).toBe(batch);
		expect(testBatch(batch, [], ["expected_output"])).toBe(batch);
	});

	it("drops the batch once the evaluator reads no variable, since the dataset control is gone", () => {
		expect(testBatch(batch, [], [])).toBeNull();
	});

	it("stays null when nothing is chosen", () => {
		expect(testBatch(null, ["output"], [])).toBeNull();
	});
});
describe("sentVariables", () => {
	it("keeps a row's variables the evaluator does not declare, for templates in its config", () => {
		const row = { expected_tool_calls: '[{"name":"weather","arguments":"{\\"city\\":\\"{{city}}\\"}"}]', tool_calls: "[]", city: "Paris" };
		expect(sentVariables(row)).toEqual(row);
	});

	it("leaves out empty values", () => {
		expect(sentVariables({ output: "yes", expected_output: "" })).toEqual({ output: "yes" });
	});

	it("sends a required variable left empty, so the evaluator runs on the empty value", () => {
		expect(sentVariables({}, ["output"])).toEqual({ output: "" });
		expect(sentVariables({ output: "" }, ["output"])).toEqual({ output: "" });
	});

	it("leaves out an optional variable left empty, so the evaluator sees it as not given", () => {
		expect(sentVariables({ context: "" }, ["output"])).toEqual({ output: "" });
		expect(sentVariables({ output: "a", context: "b" }, ["output"])).toEqual({ output: "a", context: "b" });
	});
});

describe("sentVariables with names that exist on Object.prototype", () => {
	it("forwards a column named __proto__ as a value", () => {
		const source = JSON.parse('{"__proto__":"x","output":"y"}') as Record<string, string>;
		const sent = sentVariables(source, ["output"]);
		expect(Object.keys(sent).sort()).toEqual(["__proto__", "output"]);
		expect(Object.getOwnPropertyDescriptor(sent, "__proto__")?.value).toBe("x");
	});

	it("sends an empty value for a required name the row lacks, even when Object.prototype has it", () => {
		expect(sentVariables({ output: "a" }, ["constructor"]).constructor).toBe("");
	});
});

describe("typedVariables", () => {
	it("keeps only the names the evaluator declares, so a removed input is not sent", () => {
		expect(typedVariables({ output: "a", reference: "old" }, ["output"], ["context"])).toEqual({ output: "a" });
		expect(typedVariables({ output: "a", context: "b", reference: "old" }, ["output"], ["context"])).toEqual({ output: "a", context: "b" });
	});
});

describe("singleRunVariables", () => {
	it("a single run on a loaded row sends the row's undeclared variables, as the batch run does", () => {
		const sent = singleRunVariables({ input: "q", city: "Paris", old: "x" }, { input: "q", city: "Paris" }, ["input"], []);
		expect({ ...sent }).toEqual({ input: "q", city: "Paris" });
	});

	it("sends no loaded-row variables once the evaluator reads none", () => {
		expect({ ...singleRunVariables({}, { input: "q", city: "Paris" }, [], []) }).toEqual({});
	});

	it("lets a declared value the user changed win over the loaded row", () => {
		expect({ ...singleRunVariables({ input: "edited" }, { input: "q" }, ["input"], []) }).toEqual({ input: "edited" });
		expect({ ...singleRunVariables({ input: "" }, { input: "q" }, ["input"], []) }).toEqual({ input: "" });
	});
});

describe("rowVariables", () => {
	it("sends a dataset row as read, so a required variable the row lacks stays absent", () => {
		expect({ ...rowVariables({ context: "c" }) }).toEqual({ context: "c" });
		expect(Object.keys(sentVariables({ context: "c" }, ["input"])).sort()).toEqual(["context", "input"]);
	});
});

describe("numberInputChange", () => {
	it("reads a number", () => {
		expect(numberInputChange("12.5")).toEqual({ value: 12.5 });
	});

	it("clears the value when the field is emptied, so an erased number is not saved", () => {
		expect(numberInputChange("")).toEqual({ value: undefined });
		expect(numberInputChange("  ")).toEqual({ value: undefined });
	});

	it("keeps the held value while the text is half typed", () => {
		expect(numberInputChange("-")).toBe("keep");
		expect(numberInputChange("1e")).toBe("keep");
	});
});

describe("withNumber", () => {
	it("removes a cleared field and sets a typed one", () => {
		expect(withNumber({ url: "u", timeout_ms: 500 } as { url: string; timeout_ms?: number }, "timeout_ms", undefined)).toEqual({
			url: "u",
		});
		expect(withNumber({ url: "u" } as { url: string; timeout_ms?: number }, "timeout_ms", 900)).toEqual({ url: "u", timeout_ms: 900 });
	});
});
describe("executionStatusKey", () => {
	const execution = (over: Partial<EvaluationExecution>): EvaluationExecution => ({ id: "x1", status: "queued", created_at: "", ...over });

	it("names the key slot only for a queued run that sits on a key's queue", () => {
		expect(executionStatusKey(execution({ status: "queued", key_id: "k1" }))).toBe("evals.test.queued");
	});

	it("says still running for a queued run with no key, such as an API evaluator", () => {
		expect(executionStatusKey(execution({ status: "queued" }))).toBe("evals.test.stillRunning");
	});

	it("says still running once the run has started", () => {
		expect(executionStatusKey(execution({ status: "running", key_id: "k1" }))).toBe("evals.test.stillRunning");
	});
});
describe("withDeadline", () => {
	it("rejects with the timeout error and aborts a request that never settles", async () => {
		vi.useFakeTimers();
		try {
			const abort = vi.fn();
			const outcome = withDeadline({ unwrap: () => new Promise<string>(() => {}), abort }, 1000, () => new Error("timed out"));
			const assertion = expect(outcome).rejects.toThrow("timed out");
			await vi.advanceTimersByTimeAsync(1000);
			await assertion;
			expect(abort).toHaveBeenCalledTimes(1);
		} finally {
			vi.useRealTimers();
		}
	});

	it("returns the answer of a request that settles in time without aborting it", async () => {
		const abort = vi.fn();
		await expect(withDeadline({ unwrap: async () => "done", abort }, 1000, () => new Error("timed out"))).resolves.toBe("done");
		expect(abort).not.toHaveBeenCalled();
	});
});