import type { Run, RunCheck, RunEntry, RunEvaluatorSummary, RunInput, RunResult, RunScore, RunStatus } from "@/lib/types/evalRuns";
import type { EvaluatorVersion, GradingStyle, HumanEvaluatorConfig } from "@/lib/types/evals";
import { parseLocaleNumber } from "@/lib/utils/numbers";
import { getApiBaseUrl } from "@/lib/utils/port";

// The most runs a comparison takes, as the API allows.
export const MAX_COMPARED_RUNS = 5;

// A run that still has work to do. The screens refresh while one is on screen.
export function isRunActive(status: RunStatus): boolean {
	return status === "queued" || status === "running";
}

// runHasWork reports whether a run's report can still change: an active run, or a stopped
// one whose calls in flight have not settled yet (it has no end time until they do).
export function runHasWork(run: Pick<Run, "status" | "ended_at">): boolean {
	return isRunActive(run.status) || (run.status === "stopped" && !run.ended_at);
}

// entryHasWork reports whether a row can still change: it is queued, running or being evaluated.
export function entryHasWork(entry: Pick<RunEntry, "status"> | null | undefined): boolean {
	return entry?.status === "queued" || entry?.status === "running" || entry?.status === "evaluating";
}

// entryOrBaselineHasWork is entryHasWork for a row and for the baseline's row it is read against: the
// table shows both, so a baseline result still being scored keeps the page refreshing.
export function entryOrBaselineHasWork(entry: Pick<RunEntry, "status" | "baseline"> | null | undefined): boolean {
	return entryHasWork(entry) || entryHasWork(entry?.baseline);
}

// A server check of a run's settings, with the settings it was made for.
export interface CheckedRun {
	input: RunInput;
	result: RunCheck;
}

// canStartRun reports whether a run may be started from the form as it is now: the server
// approved these exact settings. An approval of earlier settings, or no answer yet, does not count.
export function canStartRun(checked: CheckedRun | null, input: RunInput): boolean {
	return checked !== null && checked.input === input && checked.result.valid;
}

// runProgress counts the entries that are finished, whatever way they ended.
export function runProgress(run: Pick<Run, "total" | "counts">): { done: number; total: number; percent: number } {
	const done = (run.counts.completed ?? 0) + (run.counts.failed ?? 0) + (run.counts.stopped ?? 0);
	return { done, total: run.total, percent: run.total > 0 ? Math.round((done / run.total) * 100) : 0 };
}

// EntriesFooter is what the entries figure says under it.
export type EntriesFooter =
	| { kind: "failed"; count: number }
	| { kind: "progress" }
	| { kind: "unfinished"; count: number }
	| { kind: "pending"; count: number }
	| { kind: "empty" }
	| { kind: "allRan" };

// entriesFooter picks the line under the entries figure: failed entries first, then progress while
// the run has work left (a stop whose calls in flight are still settling included), then entries that did not finish (a stopped run: the totals cannot tell the
// ones that never started from those cut short), then results still pending. It says every row ran
// only when every entry completed, and nothing at all for a run that has no entries (planning failed
// before it made any). pending counts the run's pending results.
export function entriesFooter(run: Pick<Run, "status" | "ended_at" | "total" | "counts">, pending: number): EntriesFooter {
	const completed = run.counts.completed ?? 0;
	const failed = run.counts.failed ?? 0;
	if (failed > 0) return { kind: "failed", count: failed };
	if (runHasWork(run)) return { kind: "progress" };
	const unfinished = run.total - completed - failed;
	if (unfinished > 0) return { kind: "unfinished", count: unfinished };
	if (pending > 0) return { kind: "pending", count: pending };
	if (run.total === 0) return { kind: "empty" };
	return { kind: "allRan" };
}

// scoredOutOf is an evaluator's scored results out of all of its results. The summary's total
// leaves out results still pending, which the denominator counts.
export function scoredOutOf(item: Pick<RunEvaluatorSummary, "scored" | "total" | "pending">): { scored: number; outOf: number } {
	return { scored: item.scored, outOf: item.total + item.pending };
}

// readsLinkedEntry reports whether the entry a link opens is read on its own: once the entries list
// came back without it, or failed (the entry route does not depend on the list's filters).
export function readsLinkedEntry(state: { openEntry: string; listLoaded: boolean; listFailed: boolean; inList: boolean }): boolean {
	if (!state.openEntry || state.inList) return false;
	return state.listLoaded || state.listFailed;
}

// runPassRate is the percent of completed entries that passed. Null until one completed.
export function runPassRate(run: Pick<Run, "passed" | "counts">): number | null {
	const completed = run.counts.completed ?? 0;
	return completed > 0 ? Math.round((run.passed / completed) * 100) : null;
}

// runDurationMs is how long a run has taken: up to its end, or up to now while it is active.
export function runDurationMs(run: Pick<Run, "started_at" | "ended_at">, now: number): number | null {
	if (!run.started_at) return null;
	const end = run.ended_at ? Date.parse(run.ended_at) : now;
	return Math.max(0, end - Date.parse(run.started_at));
}

// formatDuration writes a duration in ms, s or m s. With a locale the seconds follow the UI language
// (a decimal comma in German); the precision is the same without one.
export function formatDuration(ms: number | null, locale?: string): string {
	if (ms === null) return "";
	if (ms < 1000) return `${Math.round(ms)}ms`;
	if (ms < 60000) {
		const seconds = ms / 1000;
		const text = locale ? seconds.toLocaleString(locale, { minimumFractionDigits: 1, maximumFractionDigits: 1 }) : seconds.toFixed(1);
		return `${text}s`;
	}
	const seconds = Math.floor(ms / 1000);
	return `${Math.floor(seconds / 60)}m ${String(seconds % 60).padStart(2, "0")}s`;
}

// perRowMs is how long a run took per finished row. Null without a duration or a finished row, and
// for a stopped run: its stopped rows include ones that never started, so the rows that ran are unknown.
export function perRowMs(run: Pick<Run, "counts">, durationMs: number | null): number | null {
	if (durationMs === null || (run.counts.stopped ?? 0) > 0) return null;
	const finished = (run.counts.completed ?? 0) + (run.counts.failed ?? 0);
	return finished > 0 ? durationMs / finished : null;
}

// boolAnswerDiffers reports whether a yes or no result's answer is not what its verdict says: the
// pass rule can be "= No", so a "No" can pass.
export function boolAnswerDiffers(result: Pick<RunResult, "pass" | "score">): boolean {
	return result.score?.bool !== undefined && result.pass !== undefined && result.score.bool !== result.pass;
}

// roundsToZero reports whether a change is written as zero at the two places the report shows.
export function roundsToZero(value: number): boolean {
	return Math.round(value * 100) === 0;
}

// roundedFigure is a figure rounded to two decimals without a sign on zero. A value too large to
// scale by 100 is returned as it is, so a finite figure never becomes infinite.
function roundedFigure(value: number): number {
	const rounded = Number.isFinite(value * 100) ? Math.round(value * 100) / 100 : value;
	return rounded === 0 ? 0 : rounded;
}

// formatScore renders a score: numbers to two decimals at most (as the locale writes them, when
// one is given), booleans as the given words (true and false without them) and labels as they are.
export function formatScore(score: RunScore | undefined, locale?: string, words?: { yes: string; no: string }): string {
	if (!score) return "";
	if (score.number !== undefined) return locale ? formatFigure(score.number, locale) : String(roundedFigure(score.number));
	if (score.bool !== undefined) return words ? (score.bool ? words.yes : words.no) : String(score.bool);
	return score.string ?? "";
}

export type ResultTone = "pass" | "fail" | "warn" | "none";

// resultTone is the colour a result's cell takes: green for pass, red for fail, yellow
// for one that waits for a reviewer or could not apply, and none otherwise.
export function resultTone(result: RunResult | undefined): ResultTone {
	if (!result) return "none";
	if (result.status === "failed") return "fail";
	if (result.status === "awaiting_review" || result.status === "not_applicable") return "warn";
	if (result.status !== "completed" || result.pass === undefined) return "none";
	return result.pass ? "pass" : "fail";
}

export const toneClass: Record<ResultTone, string> = {
	pass: "bg-emerald-50 text-emerald-800 dark:bg-emerald-950/40 dark:text-emerald-300",
	fail: "bg-red-50 text-red-800 dark:bg-red-950/40 dark:text-red-300",
	warn: "bg-amber-50 text-amber-900 dark:bg-amber-950/40 dark:text-amber-300",
	none: "",
};

export function resultOf(entry: RunEntry | null | undefined, evaluatorId: string): RunResult | undefined {
	return entry?.results.find((result) => result.evaluator_id === evaluatorId);
}

// entryScore is an entry's score for an evaluator as a number: the number itself, or
// 1 and 0 for yes and no. Null when there is none.
export function entryScore(entry: RunEntry | null | undefined, evaluatorId: string): number | null {
	const score = resultOf(entry, evaluatorId)?.score;
	if (!score || score.status !== "ok") return null;
	if (score.number !== undefined) return score.number;
	if (score.bool !== undefined) return score.bool ? 1 : 0;
	return null;
}

// scoreRange is the range a column's bars are drawn in. It starts at zero unless a
// score is negative, so a bar's length reads as the score itself.
export function scoreRange(values: (number | null)[]): { min: number; max: number } {
	const numbers = values.filter((value): value is number => value !== null);
	if (numbers.length === 0) return { min: 0, max: 1 };
	const max = Math.max(...numbers);
	return { min: Math.min(0, ...numbers), max: max > 0 ? max : 1 };
}

// barShare is how much of the column's width a score's bar takes, in percent.
export function barShare(value: number | null, range: { min: number; max: number }): number {
	if (value === null || range.max === range.min) return 0;
	return Math.min(100, Math.max(0, ((value - range.min) / (range.max - range.min)) * 100));
}

// toggleSelected adds an ID to a selection or takes it out. A full selection stays as it is.
export function toggleSelected(selected: string[], id: string, limit: number): string[] {
	if (selected.includes(id)) return selected.filter((item) => item !== id);
	return selected.length >= limit ? selected : [...selected, id];
}

// toggleSelectedRun adds a run reference to a selection or takes it out. A full selection stays as it is.
export function toggleSelectedRun<T extends Pick<Run, "id">>(selected: T[], run: T, limit: number): T[] {
	if (selected.some((item) => item.id === run.id)) return selected.filter((item) => item.id !== run.id);
	return selected.length >= limit ? selected : [...selected, run];
}

export type CompareSelectionStatus = "ready" | "needMore" | "differentDatasets";

// compareSelectionStatus checks whether selected runs can be compared: at least two runs
// (up to MAX_COMPARED_RUNS) sharing the same dataset. Runs on different versions of the same
// dataset can be compared, since the API matches entries by dataset row ID.
export function compareSelectionStatus(selected: Pick<Run, "id" | "dataset_id">[]): CompareSelectionStatus {
	if (selected.length < 2) return "needMore";
	const datasetId = selected[0].dataset_id;
	if (selected.some((run) => run.dataset_id !== datasetId)) return "differentDatasets";
	return "ready";
}

// canCompareRuns reports whether the selected runs can be compared.
export function canCompareRuns(selected: Pick<Run, "id" | "dataset_id">[]): boolean {
	return selected.length <= MAX_COMPARED_RUNS && compareSelectionStatus(selected) === "ready";
}

// canRerunFailed reports whether a run has failed or stopped entries that can be rerun.
// An active run or one whose rows were never planned cannot be rerun.
export function canRerunFailed(run: Pick<Run, "status" | "started_at" | "counts">): boolean {
	if (isRunActive(run.status) || !run.started_at) return false;
	return (run.counts.failed ?? 0) + (run.counts.stopped ?? 0) > 0;
}

export function runExportUrl(id: string): string {
	return `${getApiBaseUrl()}/evals/runs/${id}/export`;
}

// The colour of each run in a comparison: the baseline is neutral, the others take the chart palette.
export const RUN_SERIES_COLORS = ["var(--chart-neutral)", "var(--chart-info)", "#8b5cf6", "#f97316", "#14b8a6"];
// One run on the trend chart: its share of rows passed, and each evaluator's pass
// rate under the evaluator's ID. An evaluator the run did not score has no value.
export interface RunTrendPoint {
	id: string;
	name: string;
	rows: number | null;
	[evaluatorId: string]: string | number | null | undefined;
}

export interface RunTrendSeries {
	id: string;
	name: string;
	// The evaluator's pass rate, averaged over the runs that scored with it.
	average: number;
}

// runTrend lines runs up oldest first, to show how pass rates moved from run to run.
// Pass rate is used because it means the same for every evaluator; raw scores do not
// share a scale. Runs with nothing scored are left out, and only the evaluators used
// by the most runs get a series.
export function runTrend(runs: Run[], maxSeries: number): { points: RunTrendPoint[]; series: RunTrendSeries[] } {
	const ordered = [...runs].sort((a, b) => Date.parse(a.created_at) - Date.parse(b.created_at));
	const points: RunTrendPoint[] = [];
	const seen = new Map<string, { name: string; rates: number[]; first: number }>();
	for (const run of ordered) {
		const scored = (run.summary?.evaluators ?? []).filter((evaluator) => evaluator.scored > 0);
		const rows = runPassRate(run);
		if (scored.length === 0 && rows === null) continue;
		const point: RunTrendPoint = { id: run.id, name: run.name, rows };
		for (const evaluator of scored) {
			point[evaluator.evaluator_id] = evaluator.pass_rate;
			const entry = seen.get(evaluator.evaluator_id) ?? { name: evaluator.name, rates: [], first: seen.size };
			entry.rates.push(evaluator.pass_rate);
			seen.set(evaluator.evaluator_id, entry);
		}
		points.push(point);
	}
	const series = [...seen.entries()]
		.sort((a, b) => b[1].rates.length - a[1].rates.length || a[1].first - b[1].first)
		.slice(0, maxSeries)
		.map(([id, entry]) => ({ id, name: entry.name, average: entry.rates.reduce((sum, rate) => sum + rate, 0) / entry.rates.length }));
	return { points, series };
}

// A place for an evaluator in the list: its columns and its trend line. It has no average
// when none of the runs shown was scored by it.
export type RunTrendSlot = Omit<RunTrendSeries, "average"> & { average?: number };

// stableSlots lays the evaluators of the runs shown over the places already taken, so a search
// or a filter never removes a column. An evaluator keeps its place; a new one takes the place of
// one that is no longer shown, or is added while there is room.
export function stableSlots(previous: RunTrendSlot[], series: RunTrendSeries[], max: number): RunTrendSlot[] {
	const shown = new Map(series.map((item) => [item.id, item]));
	const taken = new Set(previous.map((item) => item.id));
	const added = series.filter((item) => !taken.has(item.id));
	const kept = previous.map((item) => shown.get(item.id) ?? added.shift() ?? { id: item.id, name: item.name });
	return [...kept, ...added].slice(0, max);
}

// scoreDelta is how far an entry's score for an evaluator moved from the baseline
// entry's score: positive when it scored higher. Null when either has no numeric score.
export function scoreDelta(entry: RunEntry | null | undefined, baseline: RunEntry | null | undefined, evaluatorId: string): number | null {
	const now = entryScore(entry, evaluatorId);
	const before = entryScore(baseline, evaluatorId);
	return now === null || before === null ? null : now - before;
}

// signed writes a change with its sign, rounded to two places, as the UI language writes numbers.
export function signed(delta: number, locale: string): string {
	const rounded = roundedFigure(delta);
	const text = formatFigure(rounded, locale);
	return rounded > 0 ? `+${text}` : text;
}

// The variable a dataset's expected output arrives in.
export const EXPECTED = "expected_output";
// Variable names that usually hold the row's question, tried in order for the input column.
const INPUT_NAMES = ["input", "question", "query", "prompt", "user_input", "message"];

// pickInputColumn chooses the variable that best reads as the row's input.
export function pickInputColumn(names: string[]): string | undefined {
	const candidates = names.filter((name) => name !== "output" && name !== EXPECTED);
	return INPUT_NAMES.find((name) => candidates.includes(name)) ?? candidates[0];
}

// orderVariables puts the input first and the expected output last, the rest by name.
export function orderVariables(names: string[]): string[] {
	const input = pickInputColumn(names);
	const rest = names.filter((name) => name !== "output" && name !== input && name !== EXPECTED).sort();
	return [...(input ? [input] : []), ...rest, ...(names.includes(EXPECTED) ? [EXPECTED] : [])];
}

// formatFigure is a score or mean rounded to two decimals, written as the UI language writes numbers.
export function formatFigure(value: number, locale: string): string {
	return roundedFigure(value).toLocaleString(locale, { maximumFractionDigits: 2 });
}

// formatMoney is a cost in US dollars, up to six decimals under a dollar (a short call on a cheap
// model costs millionths) and two from a dollar up, written as the UI language writes currency.
export function formatMoney(value: number, locale: string): string {
	return new Intl.NumberFormat(locale, {
		style: "currency",
		currency: "USD",
		minimumFractionDigits: value === 0 ? 0 : 2,
		maximumFractionDigits: value === 0 ? 0 : value < 1 ? 6 : 2,
	}).format(value);
}

// formatPercent is a share out of 100, rounded to a whole percent, written as the UI language writes it.
export function formatPercent(value: number, locale: string): string {
	return new Intl.NumberFormat(locale, { style: "percent", maximumFractionDigits: 0 }).format(value / 100);
}

// entryFilterCounts is the count each entry filter shows where the run's totals decide it. "Not
// passed" has none: entries whose evaluators have no pass rule have no verdict, so completed minus
// passed would count rows the filter, which asks for an explicit fail, does not return.
export function entryFilterCounts(run: Pick<Run, "total" | "counts">): { all: number; failed: number; notPassed?: number } {
	return { all: run.total, failed: run.counts.failed ?? 0 };
}
// passRateText is the headline pass rate written as the UI language writes a percentage, or null while
// the run has none. The unit is part of the text because some languages put a space before it.
export function passRateText(passRate: number | null, locale: string): string | null {
	return passRate === null ? null : formatPercent(passRate, locale);
}

// canAddEvaluators reports whether more evaluators can be added to a run: it must have no work in
// flight (neither active nor a stopped run still settling) and have finished planning its rows.
export function canAddEvaluators(run: Pick<Run, "status" | "started_at" | "ended_at">): boolean {
	return !runHasWork(run) && Boolean(run.started_at);
}

// pinnedHumanConfig reads the human evaluator config of the version the run pinned, when available.
function pinnedHumanConfig(
	versions: Pick<EvaluatorVersion, "version" | "config">[] | undefined,
	version: number,
): HumanEvaluatorConfig | undefined {
	const config = versions?.find((candidate) => candidate.version === version)?.config;
	return config && "evaluation_type" in config ? config : undefined;
}

// pinnedGradingStyle is the grading style of the evaluator version a run pinned. A run scores against
// that snapshot, so a version published later does not change what a review score must look like.
export function pinnedGradingStyle(
	versions: Pick<EvaluatorVersion, "version" | "config">[] | undefined,
	version: number,
): GradingStyle | undefined {
	return pinnedHumanConfig(versions, version)?.evaluation_type;
}

// pinnedGradingOptions returns the allowed choice labels of a pinned multiselect human evaluator.
export function pinnedGradingOptions(versions: Pick<EvaluatorVersion, "version" | "config">[] | undefined, version: number): string[] {
	return pinnedHumanConfig(versions, version)?.pass_criteria?.entry_level?.options ?? [];
}

// pinnedGradingScale returns the numeric scale bounds of a pinned scale human evaluator.
export function pinnedGradingScale(
	versions: Pick<EvaluatorVersion, "version" | "config">[] | undefined,
	version: number,
): { min: number; max: number } | undefined {
	return pinnedHumanConfig(versions, version)?.scale;
}

export interface ReviewControls {
	yesNo: boolean;
	input: boolean;
	numeric: boolean;
	options: string[];
}

// reviewControls decides which score controls are valid for a human evaluator's grading style.
export function reviewControls(style?: GradingStyle, options?: string[]): ReviewControls {
	switch (style) {
		case "yes_no":
			return { yesNo: true, input: false, numeric: false, options: [] };
		case "scale":
		case "number":
			return { yesNo: false, input: true, numeric: true, options: [] };
		case "multiselect": {
			const choices = (options ?? []).filter((option) => option.trim() !== "");
			if (choices.length > 0) {
				return { yesNo: false, input: false, numeric: false, options: choices };
			}
			return { yesNo: false, input: true, numeric: false, options: [] };
		}
		default:
			return { yesNo: true, input: true, numeric: false, options: [] };
	}
}

// reviewScore turns what a reviewer typed into the score to send. Text that reads as a number is
// sent as one, except for a choice evaluator, whose choices are labels and may look like numbers.
// A number or scale evaluator also reads the locale's decimal mark, as its placeholder is written.
export function reviewScore(text: string, style?: GradingStyle, locale?: string): number | string {
	const trimmed = text.trim();
	if (style === "multiselect" || trimmed === "") return trimmed;
	const value = locale && (style === "number" || style === "scale") ? parseLocaleNumber(trimmed, locale) : Number(trimmed);
	return Number.isNaN(value) ? trimmed : value;
}

// headerMean is the average an evaluator's column head shows. Against a baseline it is the run's mean
// from the comparison, the same response the baseline's mean and the delta come from, so the three
// always agree; otherwise it is the run's own summary.
export function headerMean(
	own: Pick<RunEvaluatorSummary, "mean"> | undefined,
	compared: Pick<RunEvaluatorSummary, "mean"> | undefined,
	hasBaseline: boolean,
): number | undefined {
	return hasBaseline && compared ? compared.mean : own?.mean;
}