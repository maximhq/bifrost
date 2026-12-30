import type { ModelRouter, ModelRouterTarget } from "@/lib/types/modelRouters";
import { describe, expect, it } from "vitest";
import { DEFAULT_DECISION_CONFIG } from "@/lib/types/modelRouters";
import { getProviderLabel } from "@/lib/constants/logs";
import { targetsByTier } from "./tierTargets";
import {
	classifierSummary,
	fallbackNames,
	modelCount,
	modelLabel,
	overviewStatus,
	targetEntries,
	tierEntries,
	tierFallbacks,
	tiersWithModels,
	wholeShares,
} from "./overviewTab";

const router = (targets: ModelRouterTarget[]) => ({ targets }) as unknown as ModelRouter;

describe("tiersWithModels", () => {
	it("counts each tier that has a target with a model once", () => {
		expect(
			tiersWithModels(
				router([
					{ tier: "SIMPLE", model: "gpt-4o-mini", weight: 0.5 },
					{ tier: "SIMPLE", provider: "openai", model: "gpt-4o", weight: 0.5 },
					{ tier: "COMPLEX", model: "claude-opus", weight: 1 },
				]),
			),
		).toBe(2);
	});

	it("does not count a tier whose targets only change the provider", () => {
		expect(tiersWithModels(router([{ tier: "MEDIUM", provider: "anthropic", weight: 1 }]))).toBe(0);
	});

	it("counts nothing for a router without targets", () => {
		expect(tiersWithModels(router([]))).toBe(0);
	});

	it("counts nothing for a router the gateway sent no targets for", () => {
		expect(tiersWithModels({} as unknown as ModelRouter)).toBe(0);
	});

	it("does not count a tier whose model is only spaces", () => {
		expect(tiersWithModels(router([{ tier: "SIMPLE", provider: "openai", model: "  ", weight: 1 }]))).toBe(0);
	});

	it("counts a tier once any of its targets sets a model, and all three when each does", () => {
		expect(
			tiersWithModels(
				router([
					{ tier: "MEDIUM", provider: "anthropic", weight: 0.5 },
					{ tier: "MEDIUM", model: "gpt-4o", weight: 0.5 },
				]),
			),
		).toBe(1);
		expect(
			tiersWithModels(
				router([
					{ tier: "COMPLEX", model: "claude-opus", weight: 1 },
					{ tier: "SIMPLE", model: "gpt-4o-mini", weight: 1 },
					{ tier: "MEDIUM", model: "gpt-4o", weight: 1 },
				]),
			),
		).toBe(3);
	});
});

describe("modelCount", () => {
	it("counts every model, so two on one tier are two", () => {
		expect(
			modelCount(
				router([
					{ tier: "SIMPLE", model: "gpt-4o-mini", weight: 0.5 },
					{ tier: "SIMPLE", provider: "openai", model: "gpt-4o", weight: 0.5 },
					{ tier: "MEDIUM", model: "gpt-4o", weight: 1 },
					{ tier: "COMPLEX", model: "claude-opus", weight: 1 },
				]),
			),
		).toBe(4);
	});

	it("does not count a target that names no model", () => {
		expect(
			modelCount(
				router([
					{ tier: "MEDIUM", provider: "anthropic", weight: 0.5 },
					{ tier: "MEDIUM", provider: "openai", model: "  ", weight: 0.25 },
					{ tier: "MEDIUM", model: "gpt-4o", weight: 0.25 },
				]),
			),
		).toBe(1);
	});

	it("counts nothing for a router without targets", () => {
		expect(modelCount(router([]))).toBe(0);
		expect(modelCount({} as unknown as ModelRouter)).toBe(0);
	});
});

describe("overviewStatus", () => {
	it("says the router is off whatever its traffic", () => {
		expect(overviewStatus(false, "ready", 12)).toBe("off");
		expect(overviewStatus(false, "pending", 0)).toBe("off");
	});

	it("says only that the router is on until its traffic has been read", () => {
		expect(overviewStatus(true, "pending", 0)).toBe("on");
		expect(overviewStatus(true, "unavailable", 0)).toBe("on");
	});

	it("says whether it took requests once its traffic has been read", () => {
		expect(overviewStatus(true, "ready", 0)).toBe("noTraffic");
		expect(overviewStatus(true, "ready", 12)).toBe("serving");
	});
});

describe("classifierSummary", () => {
	const t = (key: string) => key;
	const decisionRouter = (decision: object | undefined) => ({ classifier: "decision", decision }) as unknown as ModelRouter;

	it("shows the gateway's default decision model when the router saves none", () => {
		expect(classifierSummary(decisionRouter(undefined), t).model).toBe(DEFAULT_DECISION_CONFIG.model);
		expect(classifierSummary(decisionRouter({ timeout: "1s" }), t).model).toBe(DEFAULT_DECISION_CONFIG.model);
	});

	it("shows the decision model the router saves", () => {
		expect(classifierSummary(decisionRouter({ provider: "openrouter", model: "jev-1.14.0" }), t).model).toBe("jev-1.14.0");
	});

	it("shows the gateway's default decision model for a block saved with only a model or only a provider", () => {
		expect(classifierSummary(decisionRouter({ model: "jev-1.14.0" }), t).model).toBe(DEFAULT_DECISION_CONFIG.model);
		expect(classifierSummary(decisionRouter({ provider: "openrouter" }), t).model).toBe(DEFAULT_DECISION_CONFIG.model);
	});

	it("names each classifier, with the model behind it", () => {
		const semantic = { classifier: "semantic", semantic: { provider: "openai", embedding_model: "text-embedding-3-small" } };
		const llm = { classifier: "llm", llm: { provider: "openai", model: "gpt-4o-mini" } };
		expect(classifierSummary(semantic as unknown as ModelRouter, t)).toEqual({
			name: "classifierNameSemantic",
			model: "text-embedding-3-small",
		});
		expect(classifierSummary(llm as unknown as ModelRouter, t)).toEqual({ name: "classifierNameLlm", model: "gpt-4o-mini" });
		expect(classifierSummary(decisionRouter(undefined), t).name).toBe("classifierNameDecision");
	});

	it("has no model to show for a semantic or llm classifier that is not set up yet", () => {
		// The routers list shows "Not configured" in its place.
		expect(classifierSummary({ classifier: "semantic" } as unknown as ModelRouter, t).model).toBeUndefined();
		expect(classifierSummary({ classifier: "llm" } as unknown as ModelRouter, t).model).toBeUndefined();
	});

	it("does not show the llm fallback's model as a semantic router's classifier", () => {
		const router = {
			classifier: "semantic",
			semantic: { provider: "openai", embedding_model: "text-embedding-3-small", fallback: "llm" },
			llm: { provider: "openai", model: "gpt-4o-mini" },
		};
		expect(classifierSummary(router as unknown as ModelRouter, t)).toEqual({
			name: "classifierNameSemantic",
			model: "text-embedding-3-small",
		});
	});

	it("reads a router saved before classifiers had a name as semantic", () => {
		const legacy = { semantic: { provider: "openai", embedding_model: "text-embedding-3-small" } };
		expect(classifierSummary(legacy as unknown as ModelRouter, t).name).toBe("classifierNameSemantic");
	});
});

describe("tierFallbacks", () => {
	it("shows shared fallbacks once per tier in tier and fallback order, skipping empty tiers", () => {
		const byTier = targetsByTier([
			{ tier: "COMPLEX", model: "c", weight: 1, fallbacks: ["openai/mini"] },
			{ tier: "SIMPLE", model: "a", weight: 0.5, fallbacks: ["openai/mini", "azure/backup"] },
			{ tier: "SIMPLE", model: "b", weight: 0.5, fallbacks: ["openai/mini", "azure/backup"] },
			{ tier: "MEDIUM", model: "d", weight: 1, fallbacks: [] },
		]);
		expect(tierFallbacks(byTier)).toEqual([
			{ tier: "SIMPLE", names: ["openai/mini", "azure/backup"] },
			{ tier: "COMPLEX", names: ["openai/mini"] },
		]);
	});

	it("omits tiers without fallbacks", () => {
		expect(tierFallbacks(targetsByTier([{ tier: "MEDIUM", weight: 1 }]))).toEqual([]);
	});
});

describe("modelLabel", () => {
	it("names a target by its model, else its provider, else the request's own model", () => {
		expect(modelLabel({ provider: "openai", model: "gpt-4o", weight: 1 }, "Request's model")).toBe("gpt-4o");
		expect(modelLabel({ provider: "openai", model: " ", weight: 1 }, "Request's model")).toBe("openai");
		expect(modelLabel({ weight: 1 }, "Request's model")).toBe("Request's model");
	});
});

describe("wholeShares", () => {
	it("gives each count its whole-percent share of the sum", () => {
		expect(wholeShares([70, 30])).toEqual([70, 30]);
		expect(wholeShares([2, 1])).toEqual([67, 33]);
		expect(wholeShares([9])).toEqual([100]);
	});

	it("adds up to exactly 100 by giving the leftover points to the largest remainders", () => {
		expect(wholeShares([1, 1, 1])).toEqual([34, 33, 33]);
		expect(wholeShares([1, 1, 1, 1, 1, 1, 1])).toEqual([15, 15, 14, 14, 14, 14, 14]);
		expect(wholeShares([995, 3, 2]).reduce((sum, share) => sum + share, 0)).toBe(100);
	});

	it("keeps a zero count at zero", () => {
		expect(wholeShares([10, 0, 0])).toEqual([100, 0, 0]);
		expect(wholeShares([1, 0, 1, 1])).toEqual([34, 0, 33, 33]);
	});

	it("has nothing to share when the counts sum to zero", () => {
		expect(wholeShares([])).toEqual([]);
		expect(wholeShares([0, 0, 0])).toEqual([]);
	});
});

describe("tierEntries", () => {
	const label = (tier: string) => tier.toLowerCase();

	it("gives every tier its share, a tier that took nothing included", () => {
		expect(
			tierEntries(
				[
					{ tier: "SIMPLE", requests: 10 },
					{ tier: "MEDIUM", requests: 0 },
					{ tier: "COMPLEX", requests: 0 },
				],
				label,
			),
		).toEqual([
			{ key: "SIMPLE", label: "simple", name: "simple", requests: 10, share: 100 },
			{ key: "MEDIUM", label: "medium", name: "medium", requests: 0, share: 0 },
			{ key: "COMPLEX", label: "complex", name: "complex", requests: 0, share: 0 },
		]);
	});

	it("has nothing to show when no request was given a tier", () => {
		expect(
			tierEntries(
				[
					{ tier: "SIMPLE", requests: 0 },
					{ tier: "MEDIUM", requests: 0 },
					{ tier: "COMPLEX", requests: 0 },
				],
				label,
			),
		).toEqual([]);
	});
});

describe("targetEntries", () => {
	it("names each target by its model on the line and by provider and model in the tooltip", () => {
		expect(
			targetEntries([
				{ provider: "anthropic", model: "claude-opus", requests: 2 },
				{ provider: "anthropic", model: "claude-haiku", requests: 1 },
			]),
		).toEqual([
			{ key: "anthropic/claude-opus", label: "claude-opus", name: "Anthropic / claude-opus", requests: 2, share: 67 },
			{ key: "anthropic/claude-haiku", label: "claude-haiku", name: "Anthropic / claude-haiku", requests: 1, share: 33 },
		]);
	});

	it("adds the provider on the line when the same model ran on more than one", () => {
		const entries = targetEntries([
			{ provider: "anthropic", model: "claude-opus", requests: 3 },
			{ provider: "bedrock", model: "claude-opus", requests: 1 },
			{ provider: "openai", model: "gpt-4o", requests: 1 },
		]);
		expect(entries.map((entry) => entry.label)).toEqual([
			"Anthropic / claude-opus",
			`${getProviderLabel("bedrock")} / claude-opus`,
			"gpt-4o",
		]);
		expect(entries.map((entry) => entry.share)).toEqual([60, 20, 20]);
	});

	it("has nothing to show when nothing was counted", () => {
		expect(targetEntries([])).toEqual([]);
	});
});

describe("fallbackNames", () => {
	const targets = (...lists: ModelRouterTarget["fallbacks"][]) =>
		lists.map((fallbacks) => ({ provider: "anthropic", weight: 1 / lists.length, fallbacks }));
	const pinned: ModelRouterTarget["fallbacks"] = [
		{ provider: "openai", model: "gpt-4o", key_id: "key-a" },
		{ provider: "openai", model: "gpt-4o", key_id: "key-b" },
	];

	it("counts every entry of a list, two pinned to different keys of one model included", () => {
		expect(fallbackNames(targets(pinned))).toEqual(["openai/gpt-4o", "openai/gpt-4o"]);
	});

	it("names a list its targets share once", () => {
		expect(fallbackNames(targets(["azure/gpt-4o"], ["azure/gpt-4o"]))).toEqual(["azure/gpt-4o"]);
	});

	it("names each list once when the targets carry different ones, and none for a target without", () => {
		expect(fallbackNames(targets(["azure/gpt-4o"], ["openai/gpt-4o-mini"], undefined, ["azure/gpt-4o"]))).toEqual([
			"azure/gpt-4o",
			"openai/gpt-4o-mini",
		]);
	});
});