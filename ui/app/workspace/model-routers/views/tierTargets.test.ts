import { describe, expect, test } from "vitest";
import { ModelRouterTarget } from "@/lib/types/complexityRouter";
import {
	addTargetTo,
	distinctModelCount,
	heaviestTarget,
	removeTargetAt,
	targetsByTier,
	targetShare,
	TierTargetFormData,
	tierFallbacks,
	TierTargetsUpdate,
	updateTargetAt,
	updateTierFallbacks,
	withRouterTTFT,
} from "./tierTargets";

const target = (overrides: Partial<TierTargetFormData> = {}): TierTargetFormData => ({
	tier: "SIMPLE",
	provider: "",
	model: "",
	key_id: "",
	weight: 1,
	fallbacks: [],
	...overrides,
});

// apply runs updates the way React runs queued state updates: each one on the
// result of the one before.
const apply = (start: TierTargetFormData[], updates: TierTargetsUpdate[]) => updates.reduce((targets, update) => update(targets), start);

describe("tier target updates", () => {
	test("picking a provider keeps it while clearing the model and key", () => {
		// The provider picker sends these three edits in a row; built from the
		// list the form last rendered, the last one used to undo the first.
		const start = [target({ model: "old-model", key_id: "old-key" })];
		const picked = apply(start, [
			updateTargetAt(0, { provider: "openai" }),
			updateTargetAt(0, { model: "" }),
			updateTargetAt(0, { key_id: "" }),
		]);
		expect(picked).toEqual([target({ provider: "openai" })]);
		expect(start[0].model, "the previous list is not changed").toBe("old-model");
	});

	test("edits a target by its place in the whole list", () => {
		const start = [target(), target({ tier: "COMPLEX" })];
		expect(apply(start, [updateTargetAt(1, { model: "claude-opus" })])[1].model).toBe("claude-opus");
		expect(apply(start, [updateTargetAt(1, { model: "claude-opus" })])[0]).toEqual(start[0]);
	});

	test("adds a target with what the tier's weights leave, and removes one", () => {
		const start = [target({ weight: 0.25 }), target({ tier: "COMPLEX", weight: 1 })];
		const added = apply(start, [addTargetTo("SIMPLE")]);
		expect(added).toHaveLength(3);
		expect(added[2]).toMatchObject({ tier: "SIMPLE", weight: 0.75, fallbacks: [] });
		expect(apply(added, [removeTargetAt(0)]).map((t) => t.weight)).toEqual([1, 0.75]);
	});
});

describe("adding a target to a tier", () => {
	const weightsIn = (targets: TierTargetFormData[], tier: TierTargetFormData["tier"]) =>
		targets.filter((t) => t.tier === tier).map((t) => t.weight);

	test("the first target of a tier takes the whole tier, with nothing picked yet", () => {
		expect(apply([], [addTargetTo("MEDIUM")])).toEqual([target({ tier: "MEDIUM", weight: 1 })]);
	});

	test("a third target takes exactly what two of 0.33 leave", () => {
		// 1 - 0.66 is 0.33999999999999997 in floating point; the weight field must show 0.34.
		const start = [target({ weight: 0.33 }), target({ weight: 0.33 })];
		expect(weightsIn(apply(start, [addTargetTo("SIMPLE")]), "SIMPLE")).toEqual([0.33, 0.33, 0.34]);
	});

	test("does not carry floating point noise from the tier's weights into the new one", () => {
		// 0.1 + 0.2 is 0.30000000000000004.
		const start = [target({ weight: 0.1 }), target({ weight: 0.2 })];
		expect(apply(start, [addTargetTo("SIMPLE")])[2].weight).toBe(0.7);
	});

	test("a full tier leaves the new target nothing, and an over-full one never a negative weight", () => {
		expect(apply([target({ weight: 1 })], [addTargetTo("SIMPLE")])[1].weight).toBe(0);
		expect(apply([target({ weight: 0.7 }), target({ weight: 0.6 })], [addTargetTo("SIMPLE")])[2].weight).toBe(0);
	});

	test("counts only the tier's own targets", () => {
		const start = [target({ weight: 0.4 }), target({ tier: "COMPLEX", weight: 1 })];
		const added = apply(start, [addTargetTo("MEDIUM"), addTargetTo("SIMPLE")]);
		expect(weightsIn(added, "MEDIUM")).toEqual([1]);
		expect(weightsIn(added, "SIMPLE")).toEqual([0.4, 0.6]);
		expect(weightsIn(added, "COMPLEX")).toEqual([1]);
	});

	test("a target whose weight field was emptied counts as nothing", () => {
		const start = [target({ weight: Number.NaN }), target({ weight: 0.25 })];
		expect(apply(start, [addTargetTo("SIMPLE")])[2].weight).toBe(0.75);
	});

	test("adding twice in a row splits what is left once, not twice", () => {
		// Two clicks before a render: the second builds on the first's result.
		const added = apply([target({ weight: 0.6 })], [addTargetTo("SIMPLE"), addTargetTo("SIMPLE")]);
		expect(weightsIn(added, "SIMPLE")).toEqual([0.6, 0.4, 0]);
	});

	test("puts the new target last and leaves the others as they were", () => {
		const start = [target({ provider: "openai", model: "gpt-4o-mini", weight: 0.5 }), target({ tier: "COMPLEX", model: "claude-opus" })];
		const added = apply(start, [addTargetTo("SIMPLE")]);
		expect(added.slice(0, 2)).toEqual(start);
		expect(added[0], "an untouched target is the same object").toBe(start[0]);
		expect(start, "the previous list is not changed").toHaveLength(2);
	});

	test("gives each new target a fallback list of its own", () => {
		const added = apply([], [addTargetTo("SIMPLE"), addTargetTo("COMPLEX")]);
		expect(added[0].fallbacks).toEqual([]);
		expect(added[0].fallbacks).not.toBe(added[1].fallbacks);
	});

	test("a new target joins its tier's fallbacks, so the tier keeps one list", () => {
		const backup = { provider: "anthropic", model: "claude-haiku", key_id: "" };
		const added = apply([target({ tier: "COMPLEX", fallbacks: [backup] })], [addTargetTo("COMPLEX"), addTargetTo("SIMPLE")]);
		expect(added[1].fallbacks).toEqual([backup]);
		expect(added[1].fallbacks, "a copy, not the first target's list").not.toBe(added[0].fallbacks);
		expect(added[2].fallbacks, "another tier's list is its own").toEqual([]);
	});
});

describe("a tier's fallbacks", () => {
	const azure = { provider: "azure", model: "gpt-4o", key_id: "" };
	const bedrock = { provider: "bedrock", model: "", key_id: "" };

	test("show the first target's list, and none for a tier without targets", () => {
		const targets = [target({ tier: "MEDIUM", fallbacks: [azure] }), target({ tier: "MEDIUM", fallbacks: [azure] })];
		expect(tierFallbacks(targets, "MEDIUM")).toEqual({ fallbacks: [azure], mixed: false });
		expect(tierFallbacks(targets, "SIMPLE")).toEqual({ fallbacks: [], mixed: false });
	});

	test("an edit sets the one list on every target of the tier and leaves the other tiers as they were", () => {
		const start = [target({ tier: "MEDIUM" }), target({ tier: "SIMPLE" }), target({ tier: "MEDIUM" })];
		const edited = apply(start, [updateTierFallbacks("MEDIUM", (current) => [...current, azure])]);
		expect(edited.map((t) => t.fallbacks)).toEqual([[azure], [], [azure]]);
		expect(edited[1], "another tier's target is the same object").toBe(start[1]);
	});

	test("edits queued in a row build on each other", () => {
		const edited = apply(
			[target({ tier: "COMPLEX" })],
			[
				updateTierFallbacks("COMPLEX", (current) => [...current, azure]),
				updateTierFallbacks("COMPLEX", (current) => [...current, bedrock]),
				updateTierFallbacks("COMPLEX", (current) => current.filter((_, i) => i !== 0)),
			],
		);
		expect(edited[0].fallbacks).toEqual([bedrock]);
	});

	test("flags a tier whose targets carry different lists, and an edit makes them one list again", () => {
		const start = [target({ tier: "COMPLEX", fallbacks: [azure] }), target({ tier: "COMPLEX", fallbacks: [bedrock] })];
		expect(tierFallbacks(start, "COMPLEX")).toEqual({ fallbacks: [azure], mixed: true });
		const edited = apply(start, [updateTierFallbacks("COMPLEX", (current) => current)]);
		expect(tierFallbacks(edited, "COMPLEX")).toEqual({ fallbacks: [azure], mixed: false });
	});
});

describe("the router's first-token cutoff", () => {
	test("untouched, each target keeps its own cutoff and a new target takes the shared one", () => {
		const targets = [target({ ttft_timeout_ms: 800 }), target({ ttft_timeout_ms: 1500 }), target()];
		expect(withRouterTTFT(targets, "", "", false).map((t) => t.ttft_timeout_ms)).toEqual([800, 1500, undefined]);
		expect(withRouterTTFT([target({ ttft_timeout_ms: 900 }), target()], "900", "900", false).map((t) => t.ttft_timeout_ms)).toEqual([
			900, 900,
		]);
	});

	test("edited, its value goes on every target, and emptied it turns the cutoff off", () => {
		const targets = [target({ ttft_timeout_ms: 800 }), target({ tier: "COMPLEX" })];
		expect(withRouterTTFT(targets, "1200", "", true).map((t) => t.ttft_timeout_ms)).toEqual([1200, 1200]);
		expect(withRouterTTFT(targets, "", "800", true).map((t) => t.ttft_timeout_ms)).toEqual([undefined, undefined]);
	});
});

describe("removing a target", () => {
	test("removes only that target and leaves the rest of the tier's weights for the operator", () => {
		const start = [
			target({ model: "a", weight: 0.5 }),
			target({ tier: "MEDIUM", model: "b", weight: 1 }),
			target({ model: "c", weight: 0.5 }),
		];
		const removed = apply(start, [removeTargetAt(0)]);
		expect(removed).toEqual([start[1], start[2]]);
		expect(removed[1].weight, "the tier is left at 0.5 until it is rebalanced").toBe(0.5);
		expect(start, "the previous list is not changed").toHaveLength(3);
	});

	test("the weight a removed target frees goes to the next one added", () => {
		const start = [target({ model: "a", weight: 0.3 }), target({ model: "b", weight: 0.7 })];
		const replaced = apply(start, [removeTargetAt(1), addTargetTo("SIMPLE")]);
		expect(replaced.map((t) => t.weight)).toEqual([0.3, 0.7]);
		expect(replaced[1].model, "the new target starts blank").toBe("");
	});

	test("removing a tier's only target leaves the tier with none", () => {
		const start = [target({ tier: "MEDIUM", model: "b" }), target({ tier: "COMPLEX", model: "c" })];
		expect(apply(start, [removeTargetAt(0)])).toEqual([start[1]]);
		expect(apply(start, [removeTargetAt(1), removeTargetAt(0)])).toEqual([]);
	});

	test("a place the list no longer has removes nothing", () => {
		const start = [target({ model: "a" })];
		expect(apply(start, [removeTargetAt(3)])).toEqual(start);
		expect(apply(start, [removeTargetAt(-1)])).toEqual(start);
	});
});

describe("editing a target", () => {
	test("changes only the fields named, in that target alone", () => {
		const start = [
			target({
				provider: "openai",
				model: "gpt-4o",
				key_id: "key-1",
				weight: 0.5,
				fallbacks: [{ provider: "anthropic", model: "", key_id: "" }],
			}),
			target({ provider: "openai", model: "gpt-4o-mini", weight: 0.5 }),
			target({ tier: "COMPLEX", model: "claude-opus" }),
		];
		const edited = apply(start, [updateTargetAt(0, { weight: 0.2 })]);
		expect(edited[0]).toEqual({ ...start[0], weight: 0.2 });
		expect(edited[1], "the tier's other target is untouched").toBe(start[1]);
		expect(edited[2], "another tier's target is untouched").toBe(start[2]);
	});

	test("replaces a target's fallbacks without touching another target's", () => {
		const shared = [{ provider: "anthropic", model: "claude-haiku", key_id: "" }];
		const start = [target({ fallbacks: shared }), target({ tier: "MEDIUM", fallbacks: shared })];
		const edited = apply(start, [updateTargetAt(0, { fallbacks: [...shared, { provider: "openai", model: "", key_id: "" }] })]);
		expect(edited[0].fallbacks).toHaveLength(2);
		expect(edited[1].fallbacks).toEqual(shared);
	});

	test("a place the list no longer has changes nothing", () => {
		const start = [target({ model: "a" })];
		expect(apply(start, [updateTargetAt(1, { model: "b" })])).toEqual(start);
	});

	test("an edit queued behind a removal lands on the target now in that place", () => {
		// Edits address a target by its place, so they must run on the latest list.
		const start = [target({ model: "a" }), target({ model: "b" }), target({ model: "c" })];
		const result = apply(start, [removeTargetAt(0), updateTargetAt(0, { weight: 0.4 })]);
		expect(result).toEqual([target({ model: "b", weight: 0.4 }), target({ model: "c" })]);
	});
});

describe("summarizing a router's targets for the routers list", () => {
	const routed = (tier: ModelRouterTarget["tier"], provider: string, model: string, weight: number): ModelRouterTarget => ({
		tier,
		provider,
		model,
		weight,
	});

	test("the heaviest target is the one with the highest weight, the first of equal ones", () => {
		const first = routed(undefined, "openai", "gpt-4o", 0.5);
		const second = routed(undefined, "anthropic", "claude-sonnet-4", 0.5);
		expect(heaviestTarget([first, second])).toBe(first);
		expect(heaviestTarget([routed(undefined, "openai", "gpt-4o-mini", 0.2), second])).toBe(second);
		expect(heaviestTarget([])).toBeUndefined();
	});

	test("targets are grouped by tier in tier order, heaviest first, leaving out targets without a tier", () => {
		const byTier = targetsByTier([
			routed("MEDIUM", "openai", "gpt-4o", 0.3),
			routed("SIMPLE", "openai", "gpt-4o-mini", 1),
			routed("MEDIUM", "anthropic", "claude-sonnet-4", 0.7),
			routed(undefined, "openai", "gpt-4o", 1),
		]);
		expect(Object.keys(byTier)).toEqual(["SIMPLE", "MEDIUM", "COMPLEX"]);
		expect(byTier.SIMPLE.map((target) => target.model)).toEqual(["gpt-4o-mini"]);
		expect(byTier.MEDIUM.map((target) => target.model)).toEqual(["claude-sonnet-4", "gpt-4o"]);
		expect(byTier.COMPLEX).toEqual([]);
	});

	test("a target's share is its part of the weight it is chosen among", () => {
		const heavy = routed("MEDIUM", "anthropic", "claude-sonnet-4", 7);
		const light = routed("MEDIUM", "openai", "gpt-4o", 3);
		expect(targetShare(heavy, [heavy, light])).toBe(70);
		expect(targetShare(light, [heavy, light])).toBe(30);
		expect(targetShare({ weight: 0 }, [{ weight: 0 }])).toBeUndefined();
	});

	test("models are counted once per provider and model, the request's own model counting as one", () => {
		expect(
			distinctModelCount([
				routed("SIMPLE", "openai", "gpt-4o-mini", 1),
				routed("MEDIUM", "openai", "gpt-4o-mini", 1),
				routed("COMPLEX", "anthropic", "claude-opus-4", 1),
				{ tier: "COMPLEX", weight: 1 },
			]),
		).toBe(3);
		expect(distinctModelCount([])).toBe(0);
	});
});