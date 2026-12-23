import { describe, expect, test } from "vitest";
import { guidanceEdited, hydratedGuidanceEdited, type HydratedGuidance } from "./classifierFormSchema";
import type { EditableKeywordConfig, Suggestion, SuggestionRun } from "@/lib/types/modelRouters";
import {
	decisionCheckBaseline,
	guidanceIsSavedWithStaged,
	entryToUnstage,
	stagedEntryOf,
	stagingWaitsForSettings,
	addPhrases,
	availableWindows,
	canStartRun,
	categoryCounts,
	stagedAdditions,
	filterSuggestions,
	newPhrases,
	proposedTier,
	removePhrases,
	replacePhrase,
	routingSplit,
	runBreakdown,
	runInProgress,
	runProgress,
	runWindowDays,
	stagedPhraseCount,
	stillStaged,
	withStaged,
	withStagedEdit,
	withoutStaged,
	exampleLists,
	withExampleLists,
	stagingRoom,
	stagingReady,
	combinedRefusal,
	draftTestable,
	stagingRefusal,
	impactCheckDraft,
	impactCheckEnded,
	impactCheckProgress,
	impactCheckSize,
	MAX_IMPACT_REQUESTS,
	type StagedSuggestion,
	type SuggestionKind,
} from "./suggestions.utils";

const bank: EditableKeywordConfig = {
	simple_keywords: ["Where is my order"],
	medium_keywords: ["summarize this thread"],
	complex_keywords: ["design a schema"],
};

function suggestion(id: string, category: Suggestion["category"], phrases: string[], reason = ""): Suggestion {
	return {
		id,
		router_id: "default",
		router_version: "v1",
		stale: false,
		status: "open",
		tier: "SIMPLE",
		phrases,
		category,
		reason,
		request_count: 10,
		coverage: 1,
		nearest_similarity: 0.4,
		example_log_ids: [],
		current_routing: {},
		embedding_signature: "ns",
		run_id: "r",
		last_seen_at: "",
		created_at: "",
		updated_at: "",
	};
}

describe("staging suggestions", () => {
	test("adds only phrases the bank does not hold, in any tier or case", () => {
		expect(newPhrases(bank, ["where is my ORDER ", "reset my password", "Reset my password", "  "])).toEqual(["reset my password"]);
	});

	test("adds, edits and takes back staged phrases in their tier", () => {
		const added = addPhrases(bank, "SIMPLE", ["reset my password"]);
		expect(added.simple_keywords).toEqual(["Where is my order", "reset my password"]);
		expect(added.medium_keywords).toBe(bank.medium_keywords);
		const edited = replacePhrase(added, "SIMPLE", "reset my password", "reset my account password");
		expect(edited.simple_keywords).toEqual(["Where is my order", "reset my account password"]);
		expect(removePhrases(edited, "SIMPLE", ["reset my account password"]).simple_keywords).toEqual(["Where is my order"]);
	});

	test("forgets a staged suggestion whose phrases were removed from the list", () => {
		const staged: StagedSuggestion[] = [
			{ id: "a", kind: "phrases", tier: "SIMPLE", phrases: ["reset my password", "change my email"] },
			{ id: "b", kind: "phrases", tier: "COMPLEX", phrases: ["plan a migration"] },
		];
		const keywords = addPhrases(bank, "SIMPLE", ["reset my password"]);
		expect(stillStaged(staged, "phrases", keywords)).toEqual([
			{ id: "a", kind: "phrases", tier: "SIMPLE", phrases: ["reset my password"] },
		]);
		expect(stagedPhraseCount(staged)).toBe(3);
	});

	// The draft holds a semantic router's phrase lists and a decision-model
	// router's examples at once, and the same text can be in both. A staged
	// entry is matched only against the lists it was staged into, so taking it
	// back never removes the other kind's item.
	test("a staged entry belongs only to the lists it was staged into", () => {
		const staged: StagedSuggestion[] = [
			{ id: "a", kind: "phrases", tier: "SIMPLE", phrases: ["reset my password"] },
			{ id: "b", kind: "examples", tier: "SIMPLE", phrases: ["Where is my order"] },
		];
		const lists = addPhrases(bank, "SIMPLE", ["reset my password"]);
		expect(stillStaged(staged, "phrases", lists)).toEqual([staged[0]]);
		expect(stillStaged(staged, "examples", lists)).toEqual([staged[1]]);
	});

	// One suggestion staged under each kind, as a classifier switch between
	// the two stagings allows, keeps one entry per kind: restaging, unstaging
	// or editing it under one kind leaves the other kind's entry, whose items
	// are still in its lists, for its discard to take back out.
	test("a suggestion keeps its entry of each kind staged", () => {
		const asExamples: StagedSuggestion = { id: "g", kind: "examples", tier: "MEDIUM", phrases: ["Compare two plans"] };
		const asPhrases: StagedSuggestion = { id: "g", kind: "phrases", tier: "MEDIUM", phrases: ["compare plans"] };
		const both = withStaged([asExamples], asPhrases);
		expect(both).toEqual([asExamples, asPhrases]);

		const restaged: StagedSuggestion = { ...asPhrases, phrases: ["compare two plans"] };
		expect(withStaged(both, restaged)).toEqual([asExamples, restaged]);

		expect(withoutStaged(both, "g", "phrases")).toEqual([asExamples]);
		expect(withoutStaged(both, "g", "examples")).toEqual([asPhrases]);

		expect(withStagedEdit(both, "g", "phrases", "compare plans", "Compare two plans")).toEqual([
			asExamples,
			{ ...asPhrases, phrases: ["Compare two plans"] },
		]);
	});

	// Undo takes back what its accept staged: the entry of the kind it was
	// staged as, even after the draft moved to the other kind and staged the
	// suggestion again there.
	// An Undo after the draft moved to another classifier still finds what
	// its accept staged, in the lists of the kind it was staged as.
	test("an unstage of another kind finds its entry in that kind's lists", () => {
		const asExamples: StagedSuggestion = { id: "g", kind: "examples", tier: "MEDIUM", phrases: ["Compare two plans", "gone"] };
		const asPhrases: StagedSuggestion = { id: "g", kind: "phrases", tier: "MEDIUM", phrases: ["compare plans"] };
		const lists = (kind: SuggestionKind) =>
			kind === "examples"
				? { simple_keywords: [], medium_keywords: ["Compare two plans"], complex_keywords: [] }
				: { simple_keywords: [], medium_keywords: ["compare plans"], complex_keywords: [] };
		const staged = [asExamples, asPhrases];
		expect(entryToUnstage(staged, "g", "examples", lists)).toEqual({ ...asExamples, phrases: ["Compare two plans"] });
		expect(entryToUnstage(staged, "g", "phrases", lists)).toEqual(asPhrases);
		expect(entryToUnstage([asPhrases], "g", "examples", lists)).toBeUndefined();
	});

	test("the entry an unstage acts on is the one of the kind it names", () => {
		const asPhrases: StagedSuggestion = { id: "g", kind: "phrases", tier: "MEDIUM", phrases: ["compare plans"] };
		const asExamples: StagedSuggestion = { id: "g", kind: "examples", tier: "MEDIUM", phrases: ["Compare two plans"] };
		const both = [asPhrases, asExamples];
		expect(stagedEntryOf(both, "g", "examples")).toEqual(asExamples);
		expect(stagedEntryOf(both, "g", "phrases")).toEqual(asPhrases);
		expect(stagedEntryOf([asPhrases], "g", "examples")).toBeUndefined();
	});
});

describe("filtering suggestions", () => {
	const list = [
		suggestion("a", "weak", ["where is my refund"], "refund questions"),
		suggestion("b", "uncovered", ["plan a database migration"]),
		suggestion("c", "weak", ["reset my password"]),
		suggestion("d", "template", ["write an image prompt for a scene"], "one image-prompt scaffold"),
	];

	test("searches phrases and reasons, filters by category, and leaves out staged ones", () => {
		expect(filterSuggestions(list, { query: "REFUND", category: "all" }, new Set()).map((s) => s.id)).toEqual(["a"]);
		expect(filterSuggestions(list, { query: "", category: "weak" }, new Set(["c"])).map((s) => s.id)).toEqual(["a"]);
		expect(filterSuggestions(list, { query: "", category: "template" }, new Set()).map((s) => s.id)).toEqual(["d"]);
		expect(categoryCounts(list, new Set(["c"]))).toEqual({ all: 3, uncovered: 1, weak: 1, misrouted: 0, mixed: 0, template: 1 });
	});
});

describe("run windows", () => {
	test("offers only windows the lookback still holds", () => {
		expect(availableWindows(7)).toEqual(["24h", "7d"]);
		expect(availableWindows(30)).toEqual(["24h", "7d", "14d", "30d"]);
		expect(availableWindows(1)).toEqual(["24h"]);
	});

	test("starts a run on requests in the window, or on a backfill that could not be counted", () => {
		const estimate = { requests: 0, clustered: 0, assigned: 0, skipped: 0, max_model_calls: 0 };
		expect(canStartRun(estimate)).toBe(false);
		expect(canStartRun({ ...estimate, requests: 3 })).toBe(true);
		expect(canStartRun({ ...estimate, backfill_unknown: true })).toBe(true);
	});
});
function run(overrides: Partial<SuggestionRun>): SuggestionRun {
	return {
		id: "r",
		router_id: "default",
		router_version: "v1",
		window_start: "2026-11-03T03:00:00Z",
		triggered_by: "manual",
		status: "succeeded",
		requests_read: 0,
		requests_clustered: 0,
		requests_assigned: 0,
		requests_skipped: 0,
		requests_grouped: 0,
		clusters: 0,
		clusters_decided: 0,
		clusters_over_limit: 0,
		clusters_asked: 0,
		clusters_done: 0,
		clusters_failed: 0,
		clusters_covered: 0,
		clusters_incoherent: 0,
		clusters_unreadable: 0,
		created: 0,
		refreshed: 0,
		superseded: 0,
		cost: 0,
		started_at: "2026-11-10T03:00:00Z",
		...overrides,
	};
}

describe("proposals and routing", () => {
	test("a low-confidence tier is no proposal", () => {
		expect(proposedTier({ tier: "MEDIUM", confidence: "high" })).toBe("MEDIUM");
		expect(proposedTier({ tier: "MEDIUM", confidence: undefined })).toBe("MEDIUM");
		expect(proposedTier({ tier: "MEDIUM", confidence: "Low" })).toBeNull();
	});

	test("the routing split lists the busiest tier first and no match last", () => {
		expect(routingSplit({ none: 300, MEDIUM: 20, COMPLEX: 172, SIMPLE: 0 })).toEqual([
			{ tier: "COMPLEX", count: 172 },
			{ tier: "MEDIUM", count: 20 },
			{ tier: "none", count: 300 },
		]);
		expect(routingSplit(undefined)).toEqual([]);
	});
});

describe("runs", () => {
	test("progress follows the stage, and the suggesting stage its groups", () => {
		expect(runInProgress(run({ status: "queued" }))).toBe(true);
		expect(runInProgress(run({ status: "cancelled" }))).toBe(false);
		expect(runProgress(run({ status: "queued" }))).toBe(0);
		expect(runProgress(run({ status: "running", stage: "backfilling" }))).toBeGreaterThan(0);
		expect(runProgress(run({ status: "running", stage: "backfilling" }))).toBeLessThan(
			runProgress(run({ status: "running", stage: "reading" })),
		);
		expect(runProgress(run({ status: "running", stage: "reading" }))).toBeCloseTo(0.05);
		expect(runProgress(run({ status: "running", stage: "suggesting", clusters_asked: 10, clusters_done: 5 }))).toBeCloseTo(0.6);
		expect(runProgress(run({ status: "running", stage: "suggesting", clusters_asked: 0, clusters_done: 0 }))).toBeCloseTo(0.3);
		expect(runProgress(run({ status: "running", stage: "saving" }))).toBeCloseTo(0.95);
	});

	test("the window is whole days, at least one", () => {
		expect(runWindowDays(run({}))).toBe(7);
		expect(runWindowDays(run({ window_start: "2026-11-10T02:00:00Z" }))).toBe(1);
	});

	test("the breakdown narrows requests to groups and leaves out steps that took nothing", () => {
		const rows = runBreakdown(
			run({
				requests_read: 1000,
				requests_clustered: 600,
				requests_assigned: 380,
				requests_skipped: 20,
				requests_grouped: 900,
				clusters: 12,
				clusters_decided: 2,
				clusters_asked: 10,
				clusters_covered: 3,
				clusters_over_limit: 1,
				created: 4,
				refreshed: 3,
			}),
		);
		expect(rows.map((row) => [row.step, row.value, row.kind])).toEqual([
			["window", 1000, "total"],
			["skipped", 20, "minus"],
			["ungrouped", 80, "minus"],
			["grouped", 12, "result"],
			["decided", 2, "minus"],
			["overLimit", 1, "minus"],
			["covered", 3, "minus"],
			["shown", 7, "result"],
		]);
	});
});

describe("staged additions", () => {
	test("the staged phrases by tier, trimmed, blanks left out", () => {
		expect(
			stagedAdditions([
				{ id: "s1", kind: "phrases", tier: "SIMPLE", phrases: ["a", " "] },
				{ id: "s2", kind: "phrases", tier: "COMPLEX", phrases: [" c "] },
				{ id: "s3", kind: "phrases", tier: "SIMPLE", phrases: ["b"] },
			]),
		).toEqual({ SIMPLE: ["a", "b"], COMPLEX: ["c"] });
	});
});
describe("decision-router examples staging", () => {
	const criteria = {
		SIMPLE: { definition: "simple", signals: ["one lookup"], examples: ["Answer a direct question"] },
		MEDIUM: { definition: "medium", signals: [], examples: [] },
		COMPLEX: { definition: "complex", signals: [], examples: ["Design a system"] },
	};

	test("reads each tier's examples as its list and writes them back, leaving the rest", () => {
		const lists = exampleLists(criteria);
		expect(lists).toEqual({ simple_keywords: ["Answer a direct question"], medium_keywords: [], complex_keywords: ["Design a system"] });
		const staged = addPhrases(lists, "MEDIUM", ["Solve a routine word problem"]);
		const written = withExampleLists(criteria, staged);
		expect(written.MEDIUM).toEqual({ definition: "medium", signals: [], examples: ["Solve a routine word problem"] });
		expect(written.SIMPLE.signals).toEqual(["one lookup"]);
		expect(criteria.MEDIUM.examples, "the criteria given are not modified").toEqual([]);
	});

	test("an example already in any tier is not staged again, whatever its case", () => {
		expect(newPhrases(exampleLists(criteria), ["answer a DIRECT question", "Plan a migration"])).toEqual(["Plan a migration"]);
	});

	test("examples are bounded per tier; phrases share one bank-wide cap", () => {
		const lists = { simple_keywords: ["a", "b"], medium_keywords: ["c"], complex_keywords: [] };
		expect(stagingRoom("examples", lists, "SIMPLE", 750, 3)).toBe(1);
		expect(stagingRoom("examples", lists, "COMPLEX", 750, 3)).toBe(3);
		expect(stagingRoom("examples", { ...lists, simple_keywords: ["a", "b", "c", "d"] }, "SIMPLE", 750, 3)).toBe(0);
		expect(stagingRoom("phrases", lists, "COMPLEX", 5, 3)).toBe(2);
	});

	// Staging says why it added nothing, from what it was given: items all
	// listed already are a duplicate whatever room is left, and new items that
	// do not all fit in their tier are refused for room. A group is accepted
	// whole or not at all: its accepted status covers every item in it.
	test("staging that added nothing is a duplicate before it is at cap", () => {
		expect(stagingRefusal(0, 0)).toBe("duplicate");
		expect(stagingRefusal(0, 5)).toBe("duplicate");
		expect(stagingRefusal(2, 0)).toBe("atCap");
		expect(stagingRefusal(3, 1)).toBe("atCap");
		expect(stagingRefusal(2, 2)).toBeNull();
		expect(stagingRefusal(2, 5)).toBeNull();
	});

	// The gateway tests what is staged against the saved router: examples only
	// while it is saved as a decision-model router, phrases only while it is
	// not. A classifier switched in the draft is tested once it is saved.
	test("a draft is testable only while its kind matches the saved classifier", () => {
		expect(draftTestable("examples", "decision")).toBe(true);
		expect(draftTestable("phrases", "semantic")).toBe(true);
		expect(draftTestable("examples", "semantic")).toBe(false);
		expect(draftTestable("phrases", "decision")).toBe(false);
		// The phrase bank routes only a semantic router; a router saved with no
		// classifier is semantic.
		expect(draftTestable("phrases", "llm")).toBe(false);
		expect(draftTestable("examples", "llm")).toBe(false);
		expect(draftTestable("phrases", undefined)).toBe(true);
		expect(draftTestable("phrases", "")).toBe(true);
	});

	// Several groups that staged nothing are reported at cap when any of them
	// was refused for room, and as already listed only when all were.
	test("refusals of several groups are at cap when any was refused for room", () => {
		expect(combinedRefusal(["duplicate", "duplicate"])).toBe("duplicate");
		expect(combinedRefusal(["duplicate", "atCap"])).toBe("atCap");
		expect(combinedRefusal([])).toBe("duplicate");
	});

	// Staging that is closed until the router's settings have loaded checked
	// nothing against the lists, so it is said as such, never as a duplicate.
	test("groups refused before staging opens are reported as not ready", () => {
		expect(combinedRefusal(["notReady"])).toBe("notReady");
		expect(combinedRefusal(["notReady", "duplicate"])).toBe("notReady");
		expect(combinedRefusal(["atCap", "notReady"])).toBe("notReady");
	});

	// Staging closed until the router's settings load is said beside the
	// locked controls, to whoever could stage; a save in flight locks them
	// without it, since it says so itself.
	test("the tab explains staging locked until the router's settings load", () => {
		expect(stagingWaitsForSettings({ canUpdate: true, isSaving: false, ready: false })).toBe(true);
		expect(stagingWaitsForSettings({ canUpdate: true, isSaving: false, ready: true })).toBe(false);
		expect(stagingWaitsForSettings({ canUpdate: true, isSaving: true, ready: false })).toBe(false);
		expect(stagingWaitsForSettings({ canUpdate: false, isSaving: false, ready: false })).toBe(false);
	});

	// A decision tier's lists are saved whole, each replacing the shipped one,
	// so staging waits until the shipped defaults have filled every list that
	// is still to be filled: staged into before that, the save would drop them.
	test("examples are staged only once the shipped defaults are in the draft", () => {
		const defaults = { criteria };
		const notEdited = () => false;
		const editedDefinitionOnly = {
			SIMPLE: { definition: "our own", signals: [], examples: [] },
			MEDIUM: { definition: "", signals: [], examples: [] },
			COMPLEX: { definition: "", signals: [], examples: [] },
		};
		const empty = { ...editedDefinitionOnly, SIMPLE: { definition: "", signals: [], examples: [] } };
		expect(stagingReady("phrases", undefined, undefined, undefined, notEdited)).toBe(true);
		expect(stagingReady("examples", editedDefinitionOnly, undefined, undefined, notEdited)).toBe(false);
		expect(stagingReady("examples", undefined, defaults, undefined, notEdited)).toBe(false);
		expect(stagingReady("examples", empty, defaults, undefined, notEdited)).toBe(false);
		expect(stagingReady("examples", criteria, defaults, undefined, notEdited)).toBe(true);
	});

	// A saved custom definition fills the draft before the defaults arrive;
	// the shipped examples and signals come in only once they do, and staging
	// waits for them. A list the operator cleared stays cleared and does not
	// hold staging back.
	test("staging waits for the defaults to fill lists a saved definition left empty", () => {
		const defaults = { criteria };
		const saved = { previous_message_count: 1, criteria: { SIMPLE: { definition: "our own" } } };
		const savedDefinitionOnly = {
			SIMPLE: { definition: "our own", signals: [], examples: [] },
			MEDIUM: { definition: "medium", signals: [], examples: [] },
			COMPLEX: { definition: "complex", signals: [], examples: ["Design a system"] },
		};
		expect(stagingReady("examples", savedDefinitionOnly, defaults, saved, () => false)).toBe(false);
		const filled = { ...savedDefinitionOnly, SIMPLE: { ...criteria.SIMPLE, definition: "our own" } };
		expect(stagingReady("examples", filled, defaults, saved, () => false)).toBe(true);
		const cleared = (tier: string, field: string) => tier === "SIMPLE" && field !== "definition";
		expect(stagingReady("examples", savedDefinitionOnly, defaults, saved, cleared)).toBe(true);
	});

	// A field filled from the defaults keeps the empty value the form was reset
	// with as its baseline, so the form does not count clearing it as an edit.
	// It is one all the same: the cleared field is not filled again, and
	// staging does not wait for it. A field never filled still waits for its
	// fill, and one still holding what it was filled with is not edited.
	test("a field cleared after the defaults filled it is edited, and staging does not wait for it", () => {
		const defaults = { criteria };
		const saved = { previous_message_count: 1 };
		const notDirty = () => false;
		const hydrated: HydratedGuidance = { "SIMPLE.signals": ["one lookup"], "SIMPLE.definition": "simple" };
		const cleared = { criteria: { ...criteria, SIMPLE: { definition: "", signals: [], examples: criteria.SIMPLE.examples } } };
		const edited = guidanceEdited(notDirty, hydrated, cleared);
		expect(edited("SIMPLE", "signals")).toBe(true);
		expect(edited("SIMPLE", "definition")).toBe(true);
		expect(edited("SIMPLE", "examples"), "a field never filled is edited only when the form marks it dirty").toBe(false);
		expect(stagingReady("examples", cleared.criteria, defaults, saved, edited)).toBe(true);

		const unfilled = { criteria: { ...criteria, SIMPLE: { ...criteria.SIMPLE, signals: [] } } };
		expect(
			stagingReady("examples", unfilled.criteria, defaults, saved, guidanceEdited(notDirty, {}, unfilled)),
			"a list never filled waits for its fill",
		).toBe(false);

		const unchanged = { criteria };
		const kept = guidanceEdited(notDirty, hydrated, unchanged);
		expect(kept("SIMPLE", "signals")).toBe(false);
		expect(kept("SIMPLE", "definition")).toBe(false);
		expect(stagingReady("examples", unchanged.criteria, defaults, saved, kept)).toBe(true);
		expect(guidanceEdited(() => true, {}, unchanged)("MEDIUM", "examples"), "a dirty field is edited").toBe(true);
	});

	test("an impact check's draft holds every staged example, and its key keeps each tier's order", () => {
		const staged: StagedSuggestion[] = [
			{ id: "a", tier: "SIMPLE", kind: "examples", phrases: [" Check a refund ", ""] },
			{ id: "b", tier: "COMPLEX", kind: "examples", phrases: ["Plan a migration"] },
			{ id: "a", tier: "SIMPLE", kind: "examples", phrases: ["Track a parcel"] },
			{ id: "c", tier: "MEDIUM", kind: "examples", phrases: ["  "] },
			{ id: "d", tier: "MEDIUM", kind: "phrases", phrases: ["a phrase"] },
		];
		const draft = impactCheckDraft(staged);
		expect(draft.examples).toEqual([
			{ tier: "SIMPLE", text: "Check a refund" },
			{ tier: "COMPLEX", text: "Plan a migration" },
			{ tier: "SIMPLE", text: "Track a parcel" },
		]);
		expect(draft.suggestionIds, "a suggestion staged twice is named once; one with nothing left is not named").toEqual(["a", "b"]);
		// The decision model reads each tier's examples in order, so an order
		// within a tier is part of the key, and the order across tiers is not.
		expect(impactCheckDraft([staged[1], staged[0], ...staged.slice(2)]).key, "another tier between them").toBe(draft.key);
		expect(impactCheckDraft([...staged].reverse()).key, "a tier's examples in another order").not.toBe(draft.key);
		// The key is of the text the check sends: trimmed, its case kept.
		expect(impactCheckDraft([{ ...staged[0], phrases: ["check a refund"] }, ...staged.slice(1)]).key, "a case edit is a change").not.toBe(
			draft.key,
		);
		expect(impactCheckDraft([{ ...staged[0], phrases: ["Check a refund"] }, ...staged.slice(1)]).key, "surrounding space is not sent").toBe(
			draft.key,
		);
		expect(impactCheckDraft([{ ...staged[0], tier: "MEDIUM" }, ...staged.slice(1)]).key).not.toBe(draft.key);
		expect(impactCheckDraft(staged.slice(0, 4)).key, "a phrase list entry is not part of it").toBe(draft.key);
		expect(draft.key).toMatch(/^[0-9a-f]{16}$/);
		// The gateway fills the focus in the order the suggestions are sent,
		// so they are sent in the order the key reads them: one key, one focus.
		expect(impactCheckDraft([staged[1], staged[0]]).suggestionIds).toEqual(["a", "b"]);
		// The check asks about each staged suggestion's own requests, so the
		// same examples staged from another group are another draft.
		expect(impactCheckDraft([{ ...staged[1], id: "e" }]).key).not.toBe(impactCheckDraft([staged[1]]).key);
	});

	test("an impact check's sample size is a whole number of requests within the bound", () => {
		expect(impactCheckSize("80")).toBe(80);
		expect(impactCheckSize(" 250 ")).toBe(250);
		expect(impactCheckSize(String(MAX_IMPACT_REQUESTS))).toBe(MAX_IMPACT_REQUESTS);
		for (const typed of ["", "0", "-3", "2.5", "1e3", "abc", String(MAX_IMPACT_REQUESTS + 1)]) {
			expect(impactCheckSize(typed), typed).toBeNull();
		}
	});

	test("an impact check's progress runs through asking, and it ends when it succeeded, failed or was cancelled", () => {
		expect(impactCheckProgress({ status: "queued", asked: 0, to_ask: 0 })).toBe(0);
		expect(impactCheckProgress({ status: "running", stage: "reading", asked: 0, to_ask: 0 })).toBe(0);
		expect(impactCheckProgress({ status: "running", stage: "asking", asked: 0, to_ask: 100 })).toBe(5);
		expect(impactCheckProgress({ status: "running", stage: "asking", asked: 50, to_ask: 100 })).toBe(50);
		expect(impactCheckProgress({ status: "running", stage: "asking", asked: 120, to_ask: 100 })).toBe(95);
		expect(impactCheckProgress({ status: "running", stage: "pricing", asked: 100, to_ask: 100 })).toBe(95);
		expect(impactCheckProgress({ status: "succeeded", stage: "pricing", asked: 100, to_ask: 100 })).toBe(100);
		expect(impactCheckEnded(undefined)).toBe(false);
		for (const status of ["queued", "running"] as const) expect(impactCheckEnded({ status }), status).toBe(false);
		for (const status of ["succeeded", "failed", "cancelled"] as const) expect(impactCheckEnded({ status }), status).toBe(true);
	});
});

describe("an impact check's draft key", () => {
	const staged: StagedSuggestion[] = [{ id: "g1", kind: "examples", tier: "SIMPLE", phrases: ["Fix a typo"] }];
	const saved = {
		provider: "typesafe",
		model: "jev-latest",
		previous_message_count: 1,
		timeout: "1.5s",
		criteria: { SIMPLE: { examples: ["A"] } },
	};

	test("names the saved decision settings the check asked with", () => {
		const before = impactCheckDraft(staged, decisionCheckBaseline(saved)).key;
		expect(impactCheckDraft(staged, decisionCheckBaseline(saved)).key).toBe(before);
		expect(impactCheckDraft(staged, decisionCheckBaseline({ ...saved, previous_message_count: 3 })).key).not.toBe(before);
		expect(impactCheckDraft(staged, decisionCheckBaseline({ ...saved, criteria: { SIMPLE: { examples: ["A", "B"] } } })).key).not.toBe(
			before,
		); // The check does not use the confidence floor, so a report stays of the
		// draft when only that changed.
		expect(impactCheckDraft(staged, decisionCheckBaseline({ ...saved, min_confidence: 0.9 })).key, "min_confidence").toBe(before);
	});

	test("reads the settings in any key order", () => {
		const reordered = { criteria: saved.criteria, timeout: "1.5s", previous_message_count: 1, model: "jev-latest", provider: "typesafe" };
		expect(decisionCheckBaseline(reordered)).toBe(decisionCheckBaseline(saved));
	});
});

describe("guidanceIsSavedWithStaged", () => {
	const tier = (examples: string[], definition = "d", signals: string[] = []) => ({ definition, signals, examples });
	const saved = { SIMPLE: tier(["A", "B"]), MEDIUM: tier([]), COMPLEX: tier([]) };
	const staged: StagedSuggestion[] = [{ id: "g1", kind: "examples", tier: "SIMPLE", phrases: ["C"] }];

	test("holds for the saved guidance with the staged examples appended", () => {
		expect(guidanceIsSavedWithStaged({ ...saved, SIMPLE: tier(["A", "B", "C"]) }, saved, staged)).toBe(true);
		expect(guidanceIsSavedWithStaged(saved, saved, [])).toBe(true);
	});

	test("fails once a saved example is removed, or a definition or signal edited", () => {
		expect(guidanceIsSavedWithStaged({ ...saved, SIMPLE: tier(["B", "C"]) }, saved, staged)).toBe(false);
		expect(guidanceIsSavedWithStaged({ ...saved, SIMPLE: tier(["A", "B", "C"], "edited") }, saved, staged)).toBe(false);
		expect(guidanceIsSavedWithStaged({ ...saved, MEDIUM: tier([], "d", ["long"]) }, saved, [])).toBe(false);
	});
});

describe("an accept's Undo", () => {
	const lists: EditableKeywordConfig = { simple_keywords: [], medium_keywords: ["Fix a typo"], complex_keywords: [] };
	const restaged: StagedSuggestion[] = [{ id: "g1", kind: "examples", tier: "MEDIUM", phrases: ["Fix a typo"], token: 2 }];

	test("takes back only the acceptance that showed it", () => {
		expect(entryToUnstage(restaged, "g1", "examples", () => lists, 1)).toBeUndefined();
		expect(entryToUnstage(restaged, "g1", "examples", () => lists, 2)?.tier).toBe("MEDIUM");
		expect(entryToUnstage(restaged, "g1", "examples", () => lists)?.tier).toBe("MEDIUM");
	});
});

describe("hydratedGuidanceEdited", () => {
	const hydrated: HydratedGuidance = { "SIMPLE.examples": ["Answer a direct everyday question"] };

	test("is set once a field the defaults filled was cleared", () => {
		expect(hydratedGuidanceEdited(hydrated, (tier, field) => tier === "SIMPLE" && field === "examples")).toBe(true);
	});

	test("is not set while every filled field holds what it was filled with", () => {
		expect(hydratedGuidanceEdited(hydrated, () => false)).toBe(false);
		expect(hydratedGuidanceEdited({}, () => true)).toBe(false);
	});
});