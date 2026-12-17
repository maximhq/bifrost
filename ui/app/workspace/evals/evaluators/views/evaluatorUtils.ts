import type {
	CatalogEntry,
	Criterion,
	CriterionOperator,
	EvalKey,
	EvaluationExecution,
	EvaluationResult,
	EvaluationScore,
	EvaluatorConfig,
	EvaluatorSummary,
	EvaluatorType,
	GradingStyle,
	PassCriteria,
} from "@/lib/types/evals";

/** Evaluator types in the order every list and filter shows them. */
export const EVALUATOR_TYPES: EvaluatorType[] = ["ai", "programmatic", "statistical", "api", "human"];

/** Types a user can write from scratch. A statistical evaluator only comes from the catalog. */
export const CREATABLE_EVALUATOR_TYPES: EvaluatorType[] = ["ai", "programmatic", "api", "human"];

export const GRADING_STYLES: GradingStyle[] = ["yes_no", "scale", "multiselect", "number"];

export const NUMERIC_OPERATORS: CriterionOperator[] = [">=", ">", "<=", "<", "=", "!="];

export const RUN_CRITERION_NAMES = ["queries_passed", "mean_score", "median_score", "minimum_score", "maximum_score"] as const;

export const API_METHODS = ["GET", "POST", "PUT", "PATCH", "DELETE"];

export const SCORE_YES = "Yes";
export const SCORE_NO = "No";

export const DEFAULT_SCALE = { min: 1, max: 5 };

const OPERATOR_SYMBOLS: Record<CriterionOperator, string> = {
	"=": "=",
	"!=": "≠",
	">": ">",
	"<": "<",
	">=": "≥",
	"<=": "≤",
	"is one of": "",
};

export function operatorSymbol(operator: CriterionOperator): string {
	return OPERATOR_SYMBOLS[operator] ?? operator;
}

function criterionValueText(value: Criterion["value"]): string {
	if (Array.isArray(value)) return value.join(", ");
	if (typeof value === "boolean") return value ? SCORE_YES : SCORE_NO;
	return String(value ?? "");
}

/**
 * The pieces of a pass rule, for a caller to lay out. An "is one of" rule has no symbol:
 * the caller words it.
 */
export function criterionParts(criterion: Criterion): { symbol: string; value: string; isOneOf: boolean } {
	return {
		symbol: operatorSymbol(criterion.operator),
		value: criterionValueText(criterion.value),
		isOneOf: criterion.operator === "is one of",
	};
}

/** The key a provider's evaluations run on, or undefined when the provider has none. */
export function evalKeyFor(keys: EvalKey[], provider: string | undefined): EvalKey | undefined {
	if (!provider) return undefined;
	return keys.find((key) => key.provider === provider);
}

/** Whether an evaluator of this type calls a model when it runs. */
function callsModel(evaluator: EvaluatorSummary): boolean {
	return (evaluator.type === "ai" || evaluator.type === "statistical") && Boolean(evaluator.provider);
}

/** Whether an evaluator needs a model and its provider has no key marked for evaluations. */
export function lacksEvalKey(evaluator: EvaluatorSummary, keys: EvalKey[]): boolean {
	return callsModel(evaluator) && !evalKeyFor(keys, evaluator.provider);
}

/** Providers that evaluators need and that have no eval key, with how many evaluators each blocks. */
export function missingEvalKeyProviders(evaluators: EvaluatorSummary[], keys: EvalKey[]): { provider: string; count: number }[] {
	const counts = new Map<string, number>();
	for (const evaluator of evaluators) {
		if (!lacksEvalKey(evaluator, keys)) continue;
		const provider = evaluator.provider as string;
		counts.set(provider, (counts.get(provider) ?? 0) + 1);
	}
	return [...counts.entries()].map(([provider, count]) => ({ provider, count })).sort((a, b) => a.provider.localeCompare(b.provider));
}

/** The pass mark for a scale: 0.8 of the top when that lies inside the scale, else the top fifth of the range. */
function scaleThreshold(range: { min: number; max: number }): number {
	let value = range.max * 0.8;
	if (value < range.min || value > range.max) value = range.min + (range.max - range.min) * 0.8;
	// Rounding can step past the end of a very narrow scale, so keep the mark inside it.
	return Math.min(Math.max(Number(value.toFixed(4)), range.min), range.max);
}

/** The entry rule a score type starts with. A scale passes in its top fifth. */
export function defaultEntryCriterion(style: GradingStyle, scale?: { min: number; max: number }): Criterion {
	switch (style) {
		case "yes_no":
			return { name: "score", operator: "=", value: SCORE_YES };
		case "multiselect":
			return { name: "score", operator: "is one of", value: [], options: [] };
		case "scale": {
			const range = scale ?? DEFAULT_SCALE;
			return { name: "score", operator: ">=", value: scaleThreshold(range) };
		}
		default:
			return { name: "score", operator: ">=", value: 0.8 };
	}
}

export function defaultRunCriterion(): Criterion {
	return { name: "queries_passed", operator: ">=", value: 80 };
}

function defaultPassCriteria(style: GradingStyle): PassCriteria {
	return { entry_level: defaultEntryCriterion(style), run_level: defaultRunCriterion() };
}

const STARTER_CODE = `def validate(output):
    # Return True when the output passes.
    return len(output) > 0
`;

/** A blank config for a new evaluator of the given type. */
export function defaultConfig(type: EvaluatorType): EvaluatorConfig {
	switch (type) {
		case "ai":
			return { instructions: "", grading_style: "yes_no", provider: "", model: "", pass_criteria: defaultPassCriteria("yes_no") };
		case "programmatic":
			return { code: STARTER_CODE, response_type: "yes_no", pass_criteria: defaultPassCriteria("yes_no") };
		case "api":
			return {
				method: "POST",
				url: "",
				headers: [],
				payload: '{\n  "output": "{{output}}"\n}',
				output_mapping: { score: "score", reasoning: "" },
				pass_criteria: defaultPassCriteria("number"),
			};
		case "human":
			return { instructions: "", evaluation_type: "yes_no", pass_criteria: defaultPassCriteria("yes_no") };
		default:
			return { pass_criteria: defaultPassCriteria("number") };
	}
}

/** The config field that holds the score type, for the types that let a user choose it. */
function gradingStyleField(type: EvaluatorType): "grading_style" | "response_type" | "evaluation_type" | undefined {
	if (type === "ai") return "grading_style";
	if (type === "programmatic") return "response_type";
	if (type === "human") return "evaluation_type";
	return undefined;
}

/** The score type of a config. API and statistical evaluators always score a number. */
export function gradingStyleOf(type: EvaluatorType, config: object): GradingStyle {
	const field = gradingStyleField(type);
	const style = field ? (config as Record<string, unknown>)[field] : undefined;
	return GRADING_STYLES.includes(style as GradingStyle) ? (style as GradingStyle) : "number";
}

/**
 * Returns the config with a new score type. The entry rule is reset, because a rule
 * written for one score type does not fit another. The run rule is kept.
 */
export function withGradingStyle(type: EvaluatorType, config: object, style: GradingStyle): EvaluatorConfig {
	const field = gradingStyleField(type);
	if (!field) return config as EvaluatorConfig;
	const current = config as Record<string, unknown>;
	const next: Record<string, unknown> = { ...current, [field]: style };
	if (style === "scale" && type !== "programmatic") {
		next.scale = (current.scale as { min: number; max: number } | undefined) ?? DEFAULT_SCALE;
	} else {
		delete next.scale;
	}
	const criteria = current.pass_criteria as PassCriteria | undefined;
	next.pass_criteria = {
		entry_level: defaultEntryCriterion(style, next.scale as { min: number; max: number } | undefined),
		run_level: criteria?.run_level ?? defaultRunCriterion(),
	};
	return next as unknown as EvaluatorConfig;
}

export type ExecutionOutcome = "passed" | "failed" | "scored" | "na" | "error";

/** What a finished run amounts to. "scored" is a score with no pass rule applied. */
export function executionOutcome(result: EvaluationResult): ExecutionOutcome {
	if (result.score.status === "error") return "error";
	if (result.score.status === "na") return "na";
	if (result.pass === undefined || result.pass === null) return "scored";
	return result.pass ? "passed" : "failed";
}

/** Whether the evaluator reads any variable, which is when a test can load from a dataset. */
export function readsVariables(variables: string[], optionalVariables: string[]): boolean {
	return variables.length > 0 || optionalVariables.length > 0;
}

/**
 * The dataset batch a test runs on. The dataset control is shown only while the
 * evaluator reads a variable, so a batch chosen before the variables went away is
 * not used: Run then makes a single call.
 */
export function testBatch<T>(batch: T | null, variables: string[], optionalVariables: string[]): T | null {
	return readsVariables(variables, optionalVariables) ? batch : null;
}

/**
 * The variables a test sends: every required variable, empty or not, since an empty
 * value is still a value the evaluator can check, and every other variable that holds
 * a value, so an empty optional one reads as not given. Variables the evaluator does
 * not declare are kept too, since a template in its config can name them (a
 * placeholder in a tool call evaluator's expected calls).
 */
export function sentVariables(source: Record<string, string>, required: string[] = []): Record<string, string> {
	// No prototype, so a variable named __proto__ is an ordinary key and a required name such
	// as constructor reads as absent from the row instead of picking up Object's own.
	const sent: Record<string, string> = Object.create(null);
	for (const name of required) sent[name] = Object.prototype.hasOwnProperty.call(source, name) ? (source[name] ?? "") : "";
	for (const [name, value] of Object.entries(source)) {
		if (value) sent[name] = value;
	}
	return sent;
}

/** The typed values for the names the evaluator declares now; an input the config dropped is not sent. */
export function typedVariables(values: Record<string, string>, required: string[], optional: string[]): Record<string, string> {
	const declared = new Set([...required, ...optional]);
	return Object.fromEntries(Object.entries(values).filter(([name]) => declared.has(name)));
}

/**
 * The variables a single test run sends: the typed values for the names the evaluator
 * declares, and the loaded dataset row's other variables, which a template in its config
 * can name, as a batch run over the same row sends them. Undeclared names come only from
 * the loaded row, so a value typed for an input the config dropped is still left out.
 */
export function singleRunVariables(
	values: Record<string, string>,
	loadedRow: Record<string, string>,
	required: string[],
	optional: string[],
): Record<string, string> {
	const declared = new Set([...required, ...optional]);
	// An evaluator that reads no variables has no dataset loader, so a row loaded before it
	// changed is not sent.
	const extra = readsVariables(required, optional)
		? Object.fromEntries(Object.entries(loadedRow).filter(([name]) => !declared.has(name)))
		: {};
	return sentVariables({ ...extra, ...typedVariables(values, required, optional) }, required);
}

/**
 * The variables a batch run sends for one dataset row: the row as read, with no required
 * variable filled in, so a row that lacks one is answered as not applicable instead of
 * scored on an empty value.
 */
export function rowVariables(row: Record<string, string>): Record<string, string> {
	return sentVariables(row);
}

/** A score as text. Empty when the evaluator produced none. */
export function scoreText(score: EvaluationScore): string {
	if (score.status !== "ok") return "";
	if (score.bool !== undefined && score.bool !== null) return score.bool ? SCORE_YES : SCORE_NO;
	if (score.number !== undefined && score.number !== null) return String(Number(score.number.toFixed(4)));
	return score.string ?? "";
}

export type CatalogModelNeed = "judge" | "embedding" | "none";

export const CATALOG_MODEL_NEEDS: CatalogModelNeed[] = ["judge", "embedding", "none"];

export function catalogModelNeed(entry: CatalogEntry): CatalogModelNeed {
	if (entry.needs_judge_model) return "judge";
	if (entry.needs_embedding_model) return "embedding";
	return "none";
}

export interface CatalogFilters {
	search: string;
	categories: string[];
	types: string[];
	models: string[];
}

/** Filters the catalog in the browser. Each facet is a union; the facets intersect. */
export function filterCatalog(entries: CatalogEntry[], filters: CatalogFilters): CatalogEntry[] {
	const term = filters.search.trim().toLowerCase();
	return entries.filter((entry) => {
		if (term && !entry.name.toLowerCase().includes(term) && !entry.description.toLowerCase().includes(term)) return false;
		if (filters.categories.length > 0 && !filters.categories.includes(entry.category)) return false;
		if (filters.types.length > 0 && !filters.types.includes(entry.type)) return false;
		if (filters.models.length > 0 && !filters.models.includes(catalogModelNeed(entry))) return false;
		return true;
	});
}

/** Groups entries by category, keeping the order in which categories first appear. */
export function groupByCategory(entries: CatalogEntry[]): [string, CatalogEntry[]][] {
	const groups = new Map<string, CatalogEntry[]>();
	for (const entry of entries) {
		const group = groups.get(entry.category);
		if (group) group.push(entry);
		else groups.set(entry.category, [entry]);
	}
	return [...groups.entries()];
}

// pageOffset reads the offset a list's URL carries. The URL is typed by hand as well
// as written by the pager: a negative or broken value is the first page, not a request
// the API refuses.
export function pageOffset(value: number): number {
	return Number.isFinite(value) && value > 0 ? Math.floor(value) : 0;
}
// numberInputChange reads a number field's text. "keep" means the text is half typed (a
// lone "-" or "1e") and the held value stays; an empty field clears the value.
export function numberInputChange(text: string): { value: number | undefined } | "keep" {
	if (text.trim() === "") return { value: undefined };
	const parsed = Number(text);
	return Number.isFinite(parsed) ? { value: parsed } : "keep";
}

// withNumber sets a numeric field, or removes it when the value was cleared, so a cleared
// optional setting is not sent and a cleared required one fails validation before a save.
export function withNumber<T extends object, K extends keyof T>(target: T, key: K, value: number | undefined): T {
	const next = { ...target };
	if (value === undefined) delete next[key];
	else next[key] = value as T[K];
	return next;
}
// executionStatusKey picks the status line for a run that has not finished. A queued run
// waits on a key's slot only when it was placed on that key's queue (key_id is set); an
// evaluator that needs no model key, such as an API one, is queued without one.
export function executionStatusKey(
	execution: Pick<EvaluationExecution, "status" | "key_id">,
): "evals.test.queued" | "evals.test.stillRunning" {
	return execution.status === "queued" && execution.key_id ? "evals.test.queued" : "evals.test.stillRunning";
}
// withDeadline waits for a request, or for `ms` milliseconds to pass, whichever comes
// first. On the deadline it aborts the request and rejects with `timeout()`, so a status
// call that never settles cannot hold a poll loop past its limit.
export async function withDeadline<T>(
	request: { unwrap: () => Promise<T>; abort: () => void },
	ms: number,
	timeout: () => Error,
): Promise<T> {
	let timer: ReturnType<typeof setTimeout> | undefined;
	const expired = new Promise<never>((_, reject) => {
		timer = setTimeout(
			() => {
				request.abort();
				reject(timeout());
			},
			Math.max(ms, 0),
		);
	});
	try {
		return await Promise.race([request.unwrap(), expired]);
	} finally {
		clearTimeout(timer);
	}
}