import type { Run, RunEntry, RunInput, RunResult } from "@/lib/types/evalRuns";
import { describe, expect, it } from "vitest";
import {
	barShare,
	canAddEvaluators,
	canCompareRuns,
	canRerunFailed,
	canStartRun,
	compareSelectionStatus,
	reviewControls,
	reviewScore,
	passRateText,
	pinnedGradingOptions,
	pinnedGradingScale,
	pinnedGradingStyle,
	orderVariables,
	pickInputColumn,
	entriesFooter,
	entryFilterCounts,
	entryScore,
	formatDuration,
	formatFigure,
	formatMoney,
	formatPercent,
	formatScore,
	headerMean,
	boolAnswerDiffers,
	perRowMs,
	roundsToZero,
	isRunActive,
	readsLinkedEntry,
	entryHasWork,
	entryOrBaselineHasWork,
	runHasWork,
	resultTone,
	runDurationMs,
	runPassRate,
	runProgress,
	runTrend,
	stableSlots,
	scoreDelta,
	scoreRange,
	scoredOutOf,
	signed,
	toggleSelected,
	toggleSelectedRun,
} from "./runUtils";

const run = (over: Partial<Run>): Run =>
	({
		id: "r1",
		name: "run",
		status: "completed",
		total: 10,
		counts: {},
		passed: 0,
		evaluators: [],
		created_at: "2026-01-01T00:00:00Z",
		...over,
	}) as Run;
const result = (over: Partial<RunResult>): RunResult =>
	({ id: "x", entry_id: "e", evaluator_id: "ev", status: "completed", latency_ms: 0, total_tokens: 0, ...over }) as RunResult;

describe("run progress and pass rate", () => {
	it("counts entries that are finished, whatever way they ended", () => {
		expect(runProgress(run({ total: 10, counts: { completed: 4, failed: 1, stopped: 1, running: 2, queued: 2 } }))).toEqual({
			done: 6,
			total: 10,
			percent: 60,
		});
		expect(runProgress(run({ total: 0, counts: {} }))).toEqual({ done: 0, total: 0, percent: 0 });
	});

	it("gives the share of completed entries that passed, and nothing before any completed", () => {
		expect(runPassRate(run({ passed: 3, counts: { completed: 4 } }))).toBe(75);
		expect(runPassRate(run({ passed: 0, counts: { failed: 2 } }))).toBeNull();
	});

	it("knows which runs still have work to do", () => {
		expect(isRunActive("queued")).toBe(true);
		expect(isRunActive("running")).toBe(true);
		expect(isRunActive("stopped")).toBe(false);
	});

	it("keeps a stopped run changing until its calls in flight settle", () => {
		expect(runHasWork({ status: "running" })).toBe(true);
		expect(runHasWork({ status: "stopped" })).toBe(true);
		expect(runHasWork({ status: "stopped", ended_at: "2026-01-01T00:00:00Z" })).toBe(false);
		expect(runHasWork({ status: "completed", ended_at: "2026-01-01T00:00:00Z" })).toBe(false);
	});
});

describe("durations", () => {
	it("measures an active run up to now and a finished run up to its end", () => {
		const now = Date.parse("2026-01-01T00:02:05Z");
		expect(runDurationMs(run({ started_at: "2026-01-01T00:00:00Z" }), now)).toBe(125000);
		expect(runDurationMs(run({ started_at: "2026-01-01T00:00:00Z", ended_at: "2026-01-01T00:00:03Z" }), now)).toBe(3000);
		expect(runDurationMs(run({}), now)).toBeNull();
	});

	it("formats milliseconds, seconds and minutes", () => {
		expect(formatDuration(850)).toBe("850ms");
		expect(formatDuration(1400)).toBe("1.4s");
		expect(formatDuration(125000)).toBe("2m 05s");
		expect(formatDuration(null)).toBe("");
	});

	it("writes seconds as the UI language does, with the same precision", () => {
		expect(formatDuration(1500, "de")).toBe("1,5s");
		expect(formatDuration(1500, "en")).toBe("1.5s");
		expect(formatDuration(2000, "de")).toBe("2,0s");
		expect(formatDuration(850, "de")).toBe("850ms");
		expect(formatDuration(125000, "de")).toBe("2m 05s");
	});
});

describe("scores", () => {
	it("formats numbers, booleans and labels", () => {
		expect(formatScore({ status: "ok", number: 4 })).toBe("4");
		expect(formatScore({ status: "ok", number: 0.9333 })).toBe("0.93");
		expect(formatScore({ status: "ok", bool: true })).toBe("true");
		expect(formatScore({ status: "ok", string: "polite" })).toBe("polite");
		expect(formatScore(undefined)).toBe("");
	});

	it("writes a numeric score as the UI language does", () => {
		expect(formatScore({ status: "ok", number: 1.5 }, "de")).toBe("1,5");
		expect(formatScore({ status: "ok", number: 1.5 }, "en")).toBe("1.5");
		expect(formatScore({ status: "ok", string: "polite" }, "de")).toBe("polite");
	});

	it("words a yes or no score in the UI language when asked to", () => {
		const words = { yes: "Ja", no: "Nein" };
		expect(formatScore({ status: "ok", bool: true }, "de", words)).toBe("Ja");
		expect(formatScore({ status: "ok", bool: false }, "de", words)).toBe("Nein");
		expect(formatScore({ status: "ok", number: 1.5 }, "de", words)).toBe("1,5");
	});

	it("never writes a score that rounds to zero with a sign", () => {
		expect(formatScore({ status: "ok", number: -0.001 })).toBe("0");
		expect(formatScore({ status: "ok", number: -0.001 }, "en")).toBe("0");
		expect(formatScore({ status: "ok", number: -0.4 }, "en")).toBe("-0.4");
	});

	it("keeps a large finite score finite", () => {
		expect(formatScore({ status: "ok", number: 1e308 }, "en")).not.toContain("∞");
		expect(formatScore({ status: "ok", number: 1e308 })).not.toBe("Infinity");
	});

	it("tones a result by its state", () => {
		expect(resultTone(result({ pass: true }))).toBe("pass");
		expect(resultTone(result({ pass: false }))).toBe("fail");
		expect(resultTone(result({ status: "failed" }))).toBe("fail");
		expect(resultTone(result({ status: "awaiting_review" }))).toBe("warn");
		expect(resultTone(result({ status: "not_applicable" }))).toBe("warn");
		expect(resultTone(result({ status: "queued" }))).toBe("none");
		expect(resultTone(result({}))).toBe("none");
		expect(resultTone(undefined)).toBe("none");
	});

	it("reads an entry's numeric score for an evaluator, with yes and no as 1 and 0", () => {
		const entry = {
			results: [
				result({ evaluator_id: "a", score: { status: "ok", number: 3 } }),
				result({ evaluator_id: "b", score: { status: "ok", bool: false } }),
			],
		} as RunEntry;
		expect(entryScore(entry, "a")).toBe(3);
		expect(entryScore(entry, "b")).toBe(0);
		expect(entryScore(entry, "c")).toBeNull();
		expect(entryScore(null, "a")).toBeNull();
	});

	it("sizes a bar within the range of the scores on screen", () => {
		expect(scoreRange([1, 5, null, 3])).toEqual({ min: 0, max: 5 });
		expect(scoreRange([null])).toEqual({ min: 0, max: 1 });
		expect(scoreRange([-2, 4])).toEqual({ min: -2, max: 4 });
		expect(barShare(2.5, { min: 0, max: 5 })).toBe(50);
		expect(barShare(9, { min: 0, max: 5 })).toBe(100);
		expect(barShare(null, { min: 0, max: 5 })).toBe(0);
	});
});

describe("toggleSelected", () => {
	it("adds and removes, and never goes past the limit", () => {
		expect(toggleSelected(["a"], "b", 5)).toEqual(["a", "b"]);
		expect(toggleSelected(["a", "b"], "a", 5)).toEqual(["b"]);
		expect(toggleSelected(["a", "b"], "c", 2)).toEqual(["a", "b"]);
	});
});

describe("toggleSelectedRun", () => {
	const item = (id: string, dataset_id: string) => ({ id, dataset_id });

	it("adds and removes run references by id up to the limit", () => {
		expect(toggleSelectedRun([item("r1", "d1")], item("r2", "d1"), 5)).toEqual([item("r1", "d1"), item("r2", "d1")]);
		expect(toggleSelectedRun([item("r1", "d1"), item("r2", "d2")], item("r1", "d1"), 5)).toEqual([item("r2", "d2")]);
		expect(toggleSelectedRun([item("r1", "d1"), item("r2", "d1")], item("r3", "d1"), 2)).toEqual([item("r1", "d1"), item("r2", "d1")]);
	});
});

describe("compareSelectionStatus and canCompareRuns", () => {
	const item = (id: string, dataset_id: string) => ({ id, dataset_id });

	it("needs at least two runs", () => {
		expect(compareSelectionStatus([])).toBe("needMore");
		expect(compareSelectionStatus([item("r1", "d1")])).toBe("needMore");
		expect(canCompareRuns([item("r1", "d1")])).toBe(false);
	});

	it("allows comparing two to five runs on the same dataset", () => {
		expect(compareSelectionStatus([item("r1", "d1"), item("r2", "d1")])).toBe("ready");
		expect(canCompareRuns([item("r1", "d1"), item("r2", "d1")])).toBe(true);
		expect(canCompareRuns([item("r1", "d1"), item("r2", "d1"), item("r3", "d1")])).toBe(true);
	});

	it("rejects runs from different datasets", () => {
		expect(compareSelectionStatus([item("r1", "d1"), item("r2", "d2")])).toBe("differentDatasets");
		expect(compareSelectionStatus([item("r1", "d1"), item("r2", "d1"), item("r3", "d2")])).toBe("differentDatasets");
		expect(canCompareRuns([item("r1", "d1"), item("r2", "d2")])).toBe(false);
	});
});

describe("canRerunFailed", () => {
	const started = "2026-01-01T00:00:00Z";

	it("allows rerunning a finished or stopped run that has failed or stopped entries", () => {
		expect(canRerunFailed(run({ status: "completed", started_at: started, counts: { completed: 3, failed: 1 } }))).toBe(true);
		expect(canRerunFailed(run({ status: "stopped", started_at: started, counts: { completed: 2, stopped: 3 } }))).toBe(true);
		expect(canRerunFailed(run({ status: "failed", started_at: started, counts: { failed: 2 } }))).toBe(true);
	});

	it("disallows rerunning when no entries failed or stopped", () => {
		expect(canRerunFailed(run({ status: "completed", started_at: started, counts: { completed: 5 } }))).toBe(false);
		expect(canRerunFailed(run({ status: "completed", started_at: started, counts: { completed: 5, failed: 0, stopped: 0 } }))).toBe(false);
	});

	it("disallows rerunning active or unplanned runs", () => {
		expect(canRerunFailed(run({ status: "running", started_at: started, counts: { failed: 1 } }))).toBe(false);
		expect(canRerunFailed(run({ status: "queued", started_at: started, counts: { failed: 1 } }))).toBe(false);
		expect(canRerunFailed(run({ status: "failed", counts: { failed: 1 } }))).toBe(false);
	});
});

describe("runTrend", () => {
	const scored = (id: string, name: string, pass_rate: number, total = 4) =>
		({ evaluator_id: id, name, pass_rate, scored: total }) as never;
	const finished = (id: string, created_at: string, passed: number, evaluators: never[]) =>
		run({ id, name: id, created_at, passed, counts: { completed: 4 }, summary: { evaluators, totals: {} as never } });

	it("orders runs oldest first and gives each evaluator a series", () => {
		const trend = runTrend(
			[
				finished("new", "2026-01-03T00:00:00Z", 4, [scored("a", "Clarity", 100), scored("b", "Tone", 50)]),
				finished("old", "2026-01-01T00:00:00Z", 2, [scored("a", "Clarity", 25)]),
			],
			5,
		);
		expect(trend.points.map((point) => point.name)).toEqual(["old", "new"]);
		expect(trend.series).toEqual([
			{ id: "a", name: "Clarity", average: 62.5 },
			{ id: "b", name: "Tone", average: 50 },
		]);
		expect(trend.points[0]).toMatchObject({ rows: 50, a: 25 });
		expect(trend.points[0].b).toBeUndefined();
		expect(trend.points[1]).toMatchObject({ rows: 100, a: 100, b: 50 });
	});

	it("leaves out runs with no scores and keeps the most used evaluators", () => {
		const trend = runTrend(
			[
				run({ id: "active", status: "running" }),
				finished("one", "2026-01-01T00:00:00Z", 1, [scored("a", "A", 10), scored("b", "B", 20)]),
				finished("two", "2026-01-02T00:00:00Z", 1, [scored("b", "B", 40), scored("c", "C", 0, 0)]),
			],
			1,
		);
		expect(trend.points).toHaveLength(2);
		expect(trend.series).toEqual([{ id: "b", name: "B", average: 30 }]);
	});
});

describe("scoreDelta", () => {
	const scored = (evaluator: string, score: RunResult["score"]): RunEntry =>
		({ results: [{ evaluator_id: evaluator, status: "completed", score }] }) as unknown as RunEntry;

	it("is how far an entry's score moved from the baseline's", () => {
		expect(scoreDelta(scored("e", { status: "ok", number: 4 }), scored("e", { status: "ok", number: 2.5 }), "e")).toBe(1.5);
		expect(scoreDelta(scored("e", { status: "ok", bool: false }), scored("e", { status: "ok", bool: true }), "e")).toBe(-1);
		expect(scoreDelta(scored("e", { status: "ok", bool: true }), scored("e", { status: "ok", bool: true }), "e")).toBe(0);
	});

	it("is null when either side has no numeric score", () => {
		expect(scoreDelta(scored("e", { status: "ok", number: 4 }), undefined, "e")).toBeNull();
		expect(scoreDelta(scored("e", { status: "ok", string: "good" }), scored("e", { status: "ok", number: 1 }), "e")).toBeNull();
		expect(scoreDelta(scored("e", { status: "ok", number: 4 }), scored("other", { status: "ok", number: 1 }), "e")).toBeNull();
	});
});

describe("signed", () => {
	it("writes a change with its sign, to two places", () => {
		expect(signed(1.5, "en")).toBe("+1.5");
		expect(signed(-0.333, "en")).toBe("-0.33");
		expect(signed(0, "en")).toBe("0");
	});
	it("keeps a finite change finite when scaling it would overflow", () => {
		expect(signed(1e308, "en")).not.toContain("∞");
		expect(signed(1e308, "en").startsWith("+")).toBe(true);
	});
	it("writes the number as the UI language does", () => {
		expect(signed(1.5, "de")).toBe("+1,5");
		expect(signed(-0.333, "de")).toBe("-0,33");
	});
});

describe("entriesFooter", () => {
	const ENDED = "2026-01-01T00:00:00Z";
	it("says every row ran only when every row completed", () => {
		expect(entriesFooter(run({ status: "completed", total: 3, counts: { completed: 3 } }), 0)).toEqual({ kind: "allRan" });
		expect(entriesFooter(run({ status: "stopped", ended_at: ENDED, total: 3, counts: { stopped: 3 } }), 0)).toEqual({
			kind: "unfinished",
			count: 3,
		});
		expect(entriesFooter(run({ status: "stopped", ended_at: ENDED, total: 3, counts: { completed: 1 } }), 0)).toEqual({
			kind: "unfinished",
			count: 2,
		});
	});
	it("keeps progress while a stop settles, and counts what did not finish once it has", () => {
		expect(entriesFooter(run({ status: "stopped", total: 3, counts: { completed: 1, stopped: 1, evaluating: 1 } }), 0)).toEqual({
			kind: "progress",
		});
		expect(
			entriesFooter(run({ status: "stopped", ended_at: ENDED, total: 3, counts: { completed: 1, stopped: 1, evaluating: 1 } }), 0),
		).toEqual({ kind: "unfinished", count: 2 });
	});
	it("does not say every row ran for a run that has no entries", () => {
		expect(entriesFooter(run({ status: "failed", total: 0, counts: {} }), 0)).toEqual({ kind: "empty" });
	});
	it("puts failures, progress and pending results first", () => {
		expect(entriesFooter(run({ status: "completed", total: 3, counts: { completed: 2, failed: 1 } }), 0)).toEqual({
			kind: "failed",
			count: 1,
		});
		expect(entriesFooter(run({ status: "running", total: 3, counts: { completed: 1 } }), 0)).toEqual({ kind: "progress" });
		expect(entriesFooter(run({ status: "completed", total: 3, counts: { completed: 3 } }), 2)).toEqual({ kind: "pending", count: 2 });
	});
});

describe("scoredOutOf", () => {
	it("counts results awaiting review in the denominator", () => {
		expect(scoredOutOf({ scored: 5, total: 5, pending: 5 })).toEqual({ scored: 5, outOf: 10 });
		expect(scoredOutOf({ scored: 4, total: 6, pending: 0 })).toEqual({ scored: 4, outOf: 6 });
	});
});

describe("readsLinkedEntry", () => {
	it("reads a linked entry on its own once the list settles without it, or fails", () => {
		expect(readsLinkedEntry({ openEntry: "e1", listLoaded: false, listFailed: false, inList: false })).toBe(false);
		expect(readsLinkedEntry({ openEntry: "e1", listLoaded: true, listFailed: false, inList: false })).toBe(true);
		expect(readsLinkedEntry({ openEntry: "e1", listLoaded: false, listFailed: true, inList: false })).toBe(true);
		expect(readsLinkedEntry({ openEntry: "e1", listLoaded: true, listFailed: false, inList: true })).toBe(false);
		expect(readsLinkedEntry({ openEntry: "", listLoaded: true, listFailed: false, inList: false })).toBe(false);
	});
});

describe("pickInputColumn", () => {
	it("prefers a variable named like an input", () => {
		expect(pickInputColumn(["context", "expected_output", "input", "name"])).toBe("input");
		expect(pickInputColumn(["context", "question"])).toBe("question");
	});
	it("falls back to the first variable that is not an output", () => {
		expect(pickInputColumn(["output", "expected_output", "topic"])).toBe("topic");
		expect(pickInputColumn(["output"])).toBeUndefined();
	});
});

describe("orderVariables", () => {
	it("puts the input first, the expected output last and drops the output", () => {
		expect(orderVariables(["name", "expected_output", "output", "input", "context"])).toEqual([
			"input",
			"context",
			"name",
			"expected_output",
		]);
	});
});

describe("stableSlots", () => {
	const series = (id: string, average = 50) => ({ id, name: id, average });

	it("keeps every place when nothing is shown", () => {
		expect(stableSlots([series("a"), series("b")], [], 4)).toEqual([
			{ id: "a", name: "a" },
			{ id: "b", name: "b" },
		]);
	});

	it("keeps an evaluator in its place and gives a vacated one to a newcomer", () => {
		expect(stableSlots([series("a"), series("b")], [series("c", 10), series("b", 20)], 4)).toEqual([series("c", 10), series("b", 20)]);
	});

	it("adds newcomers up to the limit", () => {
		expect(stableSlots([series("a")], [series("a"), series("b"), series("c")], 2)).toEqual([series("a"), series("b")]);
	});
});
describe("report number formatting", () => {
	it("writes figures, money and percentages as the UI language writes them", () => {
		expect(formatFigure(1234.5678, "en")).toBe("1,234.57");
		expect(formatFigure(1234.5678, "de")).toBe("1.234,57");
		expect(formatFigure(-0.001, "en")).toBe("0");
		expect(formatFigure(1e308, "en")).not.toContain("∞");
		expect(formatMoney(0, "en")).toBe("$0");
		expect(formatMoney(0.01234, "en")).toBe("$0.01234");
		expect(formatMoney(0.000015, "en")).toBe("$0.000015");
		expect(formatMoney(0.5, "en")).toBe("$0.50");
		expect(formatMoney(12.5, "en")).toBe("$12.50");
		expect(formatMoney(12.5, "de")).toBe("12,50\u00a0$");
		expect(formatPercent(85.4, "en")).toBe("85%");
		expect(formatPercent(85.4, "de")).toBe("85\u00a0%");
	});
});

describe("entryFilterCounts", () => {
	it("gives no count for not passed: entries with no verdict are neither passed nor not passed", () => {
		const counts = entryFilterCounts(run({ total: 10, passed: 2, counts: { completed: 10, failed: 1 } }));
		expect(counts).toEqual({ all: 10, failed: 1 });
		expect(counts.notPassed).toBeUndefined();
	});
});
describe("roundsToZero", () => {
	it("is true for a change the two-place display writes as zero", () => {
		expect(roundsToZero(0)).toBe(true);
		expect(roundsToZero(0.001)).toBe(true);
		expect(roundsToZero(-0.004)).toBe(true);
		expect(roundsToZero(0.01)).toBe(false);
		expect(roundsToZero(-0.5)).toBe(false);
	});
});

describe("boolAnswerDiffers", () => {
	it("is true when a yes or no answer is not what the verdict says", () => {
		expect(boolAnswerDiffers({ status: "completed", pass: true, score: { status: "ok", bool: false } } as RunResult)).toBe(true);
		expect(boolAnswerDiffers({ status: "completed", pass: true, score: { status: "ok", bool: true } } as RunResult)).toBe(false);
		expect(boolAnswerDiffers({ status: "completed", pass: false, score: { status: "ok", number: 0.2 } } as RunResult)).toBe(false);
		expect(boolAnswerDiffers({ status: "completed", score: { status: "ok", bool: true } } as RunResult)).toBe(false);
	});
});

describe("perRowMs", () => {
	it("divides a run's duration over the rows it finished", () => {
		expect(perRowMs(run({ status: "completed", counts: { completed: 3, failed: 1 } }), 8000)).toBe(2000);
	});
	it("has no figure for a stopped run, whose unstarted rows cannot be told from the rest", () => {
		expect(perRowMs(run({ status: "stopped", counts: { completed: 1, stopped: 2 } }), 8000)).toBeNull();
	});
	it("has none before a duration or a finished row", () => {
		expect(perRowMs(run({ counts: {} }), 8000)).toBeNull();
		expect(perRowMs(run({ counts: { completed: 2 } }), null)).toBeNull();
	});
});
describe("canStartRun", () => {
	const input = (name: string): RunInput => ({
		name,
		target: { type: "dataset" },
		dataset_id: "d",
		dataset_version: 0,
		evaluators: [{ id: "e" }],
	});
	const valid = { valid: true, problems: [], variables: [] };

	it("starts only on settings the server approved", () => {
		const approved = input("one");
		expect(canStartRun({ input: approved, result: valid }, approved)).toBe(true);
	});

	it("does not start on settings edited since the approval", () => {
		expect(canStartRun({ input: input("one"), result: valid }, input("two"))).toBe(false);
	});

	it("does not start before an answer, or on a refusal", () => {
		const current = input("one");
		expect(canStartRun(null, current)).toBe(false);
		expect(canStartRun({ input: current, result: { ...valid, valid: false, problems: ["no evaluators"] } }, current)).toBe(false);
	});
});

describe("reviewScore", () => {
	it("sends a number for numeric text", () => {
		expect(reviewScore(" 7 ")).toBe(7);
		expect(reviewScore("0.5", "scale")).toBe(0.5);
	});

	it("keeps a choice that looks like a number as text", () => {
		expect(reviewScore("3", "multiselect")).toBe("3");
	});

	it("sends other text trimmed", () => {
		expect(reviewScore(" good ")).toBe("good");
		expect(reviewScore("")).toBe("");
	});

	it("reads the locale's decimal mark for a number or scale evaluator", () => {
		expect(reviewScore("1,5", "number", "de")).toBe(1.5);
		expect(reviewScore("4,5", "scale", "de")).toBe(4.5);
		expect(reviewScore("1.5", "scale", "en")).toBe(1.5);
		expect(reviewScore("1,5", "multiselect", "de")).toBe("1,5");
	});
});

describe("headerMean", () => {
	it("shows the comparison's mean against a baseline, so it agrees with the delta", () => {
		expect(headerMean({ mean: 4 }, { mean: 7 }, true)).toBe(7);
	});
	it("shows the run's own mean without a baseline or before the comparison is read", () => {
		expect(headerMean({ mean: 4 }, { mean: 7 }, false)).toBe(4);
		expect(headerMean({ mean: 4 }, undefined, true)).toBe(4);
	});
});
describe("passRateText", () => {
	it("writes the headline pass rate as the UI language writes a percentage", () => {
		expect(passRateText(75, "en")).toBe("75%");
		expect(passRateText(75, "de")).toBe("75\u00a0%");
	});
	it("has no text before a run has a pass rate", () => {
		expect(passRateText(null, "en")).toBeNull();
	});
});

describe("pinnedGradingStyle", () => {
	const versions = [
		{ version: 1, config: { evaluation_type: "number" } },
		{ version: 2, config: { evaluation_type: "multiselect" } },
	] as unknown as Parameters<typeof pinnedGradingStyle>[0];

	it("reads the grading style of the version the run pinned, not the latest", () => {
		expect(pinnedGradingStyle(versions, 1)).toBe("number");
		expect(pinnedGradingStyle(versions, 2)).toBe("multiselect");
	});
	it("has none when the pinned version is not there or has no style", () => {
		expect(pinnedGradingStyle(versions, 3)).toBeUndefined();
		expect(pinnedGradingStyle(undefined, 1)).toBeUndefined();
		expect(pinnedGradingStyle([{ version: 1, config: {} }] as unknown as Parameters<typeof pinnedGradingStyle>[0], 1)).toBeUndefined();
	});
});
describe("entryOrBaselineHasWork", () => {
	it("is true while the row or its baseline row is still being scored", () => {
		expect(entryOrBaselineHasWork({ status: "completed", baseline: { status: "evaluating" } as RunEntry })).toBe(true);
		expect(entryOrBaselineHasWork({ status: "running" })).toBe(true);
	});

	it("is false once both are final, or when there is no baseline row", () => {
		expect(entryOrBaselineHasWork({ status: "completed", baseline: { status: "failed" } as RunEntry })).toBe(false);
		expect(entryOrBaselineHasWork({ status: "completed" })).toBe(false);
		expect(entryOrBaselineHasWork(undefined)).toBe(false);
	});
});

describe("entryHasWork", () => {
	it("is true until the entry is final", () => {
		for (const status of ["queued", "running", "evaluating"] as const) expect(entryHasWork({ status })).toBe(true);
	});

	it("is false for a final or missing entry", () => {
		for (const status of ["completed", "failed", "stopped"] as const) expect(entryHasWork({ status })).toBe(false);
		expect(entryHasWork(undefined)).toBe(false);
	});
});

describe("canAddEvaluators", () => {
	const started = "2026-01-01T00:00:00Z";
	const ended = "2026-01-01T00:01:00Z";

	it("allows adding evaluators to a settled, planned run", () => {
		expect(canAddEvaluators({ status: "completed", started_at: started, ended_at: ended })).toBe(true);
		expect(canAddEvaluators({ status: "stopped", started_at: started, ended_at: ended })).toBe(true);
		expect(canAddEvaluators({ status: "failed", started_at: started, ended_at: ended })).toBe(true);
	});

	it("disallows adding evaluators while active, settling after stop, or unplanned", () => {
		expect(canAddEvaluators({ status: "queued" })).toBe(false);
		expect(canAddEvaluators({ status: "running", started_at: started })).toBe(false);
		expect(canAddEvaluators({ status: "stopped", started_at: started })).toBe(false);
		expect(canAddEvaluators({ status: "failed", ended_at: ended })).toBe(false);
	});
});

describe("pinnedGradingOptions and pinnedGradingScale", () => {
	const versions = [
		{
			version: 1,
			config: { evaluation_type: "scale", scale: { min: 1, max: 5 } },
		},
		{
			version: 2,
			config: {
				evaluation_type: "multiselect",
				pass_criteria: { entry_level: { name: "score", operator: "is one of", value: ["Good"], options: ["Bad", "Okay", "Good"] } },
			},
		},
	] as unknown as Parameters<typeof pinnedGradingOptions>[0];

	it("reads scale bounds and multiselect options from the pinned version", () => {
		expect(pinnedGradingScale(versions, 1)).toEqual({ min: 1, max: 5 });
		expect(pinnedGradingScale(versions, 2)).toBeUndefined();
		expect(pinnedGradingOptions(versions, 2)).toEqual(["Bad", "Okay", "Good"]);
		expect(pinnedGradingOptions(versions, 1)).toEqual([]);
		expect(pinnedGradingOptions(undefined, 2)).toEqual([]);
	});
});

describe("reviewControls", () => {
	it("shows only Yes/No buttons for yes_no", () => {
		expect(reviewControls("yes_no")).toEqual({ yesNo: true, input: false, numeric: false, options: [] });
	});

	it("shows only the numeric score input for scale and number", () => {
		expect(reviewControls("scale")).toEqual({ yesNo: false, input: true, numeric: true, options: [] });
		expect(reviewControls("number")).toEqual({ yesNo: false, input: true, numeric: true, options: [] });
	});

	it("shows option buttons for multiselect when options exist, and falls back to text input without them", () => {
		expect(reviewControls("multiselect", ["Low", "High"])).toEqual({
			yesNo: false,
			input: false,
			numeric: false,
			options: ["Low", "High"],
		});
		expect(reviewControls("multiselect", ["", "  "])).toEqual({
			yesNo: false,
			input: true,
			numeric: false,
			options: [],
		});
		expect(reviewControls("multiselect")).toEqual({
			yesNo: false,
			input: true,
			numeric: false,
			options: [],
		});
	});

	it("shows both controls as a fallback when style is unknown", () => {
		expect(reviewControls(undefined)).toEqual({ yesNo: true, input: true, numeric: false, options: [] });
	});
});