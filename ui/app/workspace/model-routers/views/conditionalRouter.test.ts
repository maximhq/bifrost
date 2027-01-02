import type { ModelRouter } from "@/lib/types/modelRouters";
import { describe, expect, it } from "vitest";
import {
	type ConditionalRouterCondition,
	conditionalFallbacks,
	conditionalRouterForm,
	conditionalRouterRouting,
	conditionalRouterTargets,
	conditionalRoutingChanges,
	conditionalTargetsSent,
	validateConditionalRouter,
	withConditionalFallbacks,
} from "./conditionalRouter";
import { withSavedRouting } from "./routerSheet.utils";

const t = ((key: string) => key) as never;

// A conditional router "EU to Azure": team scope, a header
// condition, two weighted targets with a key pin and a first-token deadline,
// and the rule's fallback chain on each target, as the upgrade writes it.
const chain = ["anthropic/claude-sonnet", { provider: "openai", model: "gpt-4o-mini", key_id: "key-backup" }];
const router: Pick<ModelRouter, "routing" | "targets"> = {
	routing: {
		enabled: true,
		chain: true,
		scope: "team",
		scope_id: "team-platform",
		priority: 4,
		cel_expression: 'headers["x-env"] == "prod"',
	},
	targets: [
		{ provider: "azure", model: "gpt-4o", key_id: "key-eu", weight: 0.7, ttft_timeout_ms: 1500, fallbacks: chain },
		{ provider: "openai", model: "gpt-4o", weight: 0.3, ttft_timeout_ms: 1500, fallbacks: chain },
	],
};
const chainForm = [
	{ provider: "anthropic", model: "claude-sonnet", key_id: "" },
	{ provider: "openai", model: "gpt-4o-mini", key_id: "key-backup" },
];

describe("conditionalRouterForm", () => {
	it("fills the form from a saved router", () => {
		const form = conditionalRouterForm(router);
		expect(form).toMatchObject({ enabled: true, chain: true, scope: "team", scope_id: "team-platform", priority: "4", ttft: "1500" });
		expect(form.targets.map((target) => [target.provider, target.model, target.key_id, target.weight])).toEqual([
			["azure", "gpt-4o", "key-eu", 0.7],
			["openai", "gpt-4o", "", 0.3],
		]);
		expect(form.targets.map((target) => target.fallbacks)).toEqual([chainForm, chainForm]);
		expect(conditionalFallbacks(form)).toEqual({ fallbacks: chainForm, mixed: false });
	});

	it("starts a new router global, on, not chained, with one target and no priority", () => {
		const form = conditionalRouterForm();
		expect(form).toMatchObject({ enabled: true, chain: false, scope: "global", scope_id: "", priority: "", ttft: "" });
		expect(form.targets).toHaveLength(1);
		expect(conditionalFallbacks(form)).toEqual({ fallbacks: [], mixed: false });
	});

	it("keeps a saved router's empty target list, which passes its requests to the next router", () => {
		expect(conditionalRouterForm({ ...router, targets: [] }).targets).toEqual([]);
		expect(conditionalRouterForm({ ...router, targets: undefined as never }).targets).toEqual([]);
	});
});

describe("conditionalRouter payloads", () => {
	it("round-trips a saved router unchanged", () => {
		const form = conditionalRouterForm(router);
		expect(conditionalRouterTargets(form, form.ttft, false)).toEqual(router.targets);
		expect(
			conditionalRouterRouting(form, {
				mode: "cel",
				celExpression: router.routing.cel_expression!,
				query: { combinator: "and", rules: [] },
			}),
		).toEqual({
			enabled: true,
			chain: true,
			scope: "team",
			scope_id: "team-platform",
			priority: 4,
			cel_expression: 'headers["x-env"] == "prod"',
			query: undefined,
		});
	});

	it("applies an edited deadline to every target, and 0 turns it off", () => {
		const form = { ...conditionalRouterForm(router), ttft: "800" };
		expect(conditionalRouterTargets(form, "1500", true).map((target) => target.ttft_timeout_ms)).toEqual([800, 800]);
		const cleared = { ...form, ttft: "" };
		expect(conditionalRouterTargets(cleared, "1500", true).map((target) => target.ttft_timeout_ms)).toEqual([undefined, undefined]);
	});

	it("leaves out a fallback with no provider, and a global router's scope id", () => {
		const form = withConditionalFallbacks(conditionalRouterForm(), () => [{ provider: "", model: "x", key_id: "" }]);
		expect(conditionalRouterTargets(form, "", true)[0]).not.toHaveProperty("fallbacks");
		const routing = conditionalRouterRouting(form, { mode: "builder", celExpression: "", query: { combinator: "and", rules: [] } });
		expect(routing.scope_id).toBeUndefined();
		expect(routing).not.toHaveProperty("priority");
	});

	it("keeps a target that names neither provider nor model: the request's own", () => {
		const form = { ...conditionalRouterForm(), targets: [{ provider: "", model: "", key_id: "", weight: 1, fallbacks: [] }] };
		expect(conditionalRouterTargets(form, "", true)).toEqual([{ provider: undefined, model: undefined, key_id: undefined, weight: 1 }]);
	});

	it("preserves target-level and per-fallback skip_fallback_on_caller_fault across saves", () => {
		const flaggedTargets = [
			{
				provider: "azure",
				model: "gpt-4o",
				weight: 0.6,
				skip_fallback_on_caller_fault: true,
				fallbacks: [
					{ provider: "anthropic", model: "claude-sonnet", skip_fallback_on_caller_fault: true },
					{ provider: "openai", model: "gpt-4o-mini", key_id: "key-backup", skip_fallback_on_caller_fault: true },
					"vertex/gemini-2.5-pro",
				],
			},
			{
				provider: "openai",
				model: "gpt-4o",
				weight: 0.4,
				fallbacks: [{ provider: "anthropic", skip_fallback_on_caller_fault: true }],
			},
		];
		const form = conditionalRouterForm({ ...router, targets: flaggedTargets });
		expect(conditionalRouterTargets(form, form.ttft, false)).toEqual(flaggedTargets);
	});
});

describe("conditional router fallbacks", () => {
	it("are one list, set on every target by an edit", () => {
		const form = withConditionalFallbacks(conditionalRouterForm(router), (fallbacks) => fallbacks.slice(1));
		expect(form.targets.map((target) => target.fallbacks)).toEqual([[chainForm[1]], [chainForm[1]]]);
		expect(conditionalRouterTargets(form, form.ttft, false).map((target) => target.fallbacks)).toEqual([[chain[1]], [chain[1]]]);
	});

	it("show the first target's list as mixed when a write outside the form set the targets apart, and an edit sets it on all", () => {
		const apart = conditionalRouterForm({
			...router,
			targets: [
				{ provider: "azure", model: "gpt-4o", weight: 0.5, fallbacks: ["anthropic/claude-sonnet"] },
				{ provider: "openai", model: "gpt-4o", weight: 0.5, fallbacks: ["openai/gpt-4o-mini"] },
			],
		});
		expect(conditionalFallbacks(apart)).toEqual({ fallbacks: [chainForm[0]], mixed: true });
		// Untouched, each target keeps its own.
		expect(conditionalRouterTargets(apart, apart.ttft, false).map((target) => target.fallbacks)).toEqual([
			["anthropic/claude-sonnet"],
			["openai/gpt-4o-mini"],
		]);
		const edited = withConditionalFallbacks(apart, (fallbacks) => fallbacks);
		expect(conditionalFallbacks(edited).mixed).toBe(false);
		expect(conditionalRouterTargets(edited, edited.ttft, false).map((target) => target.fallbacks)).toEqual([
			["anthropic/claude-sonnet"],
			["anthropic/claude-sonnet"],
		]);
	});

	it("go nowhere on a router with no targets", () => {
		const empty = conditionalRouterForm({ ...router, targets: [] });
		expect(conditionalFallbacks(withConditionalFallbacks(empty, () => chainForm))).toEqual({ fallbacks: [], mixed: false });
	});
});

describe("validateConditionalRouter", () => {
	it("accepts a valid router", () => {
		expect(validateConditionalRouter(conditionalRouterForm(router), t)).toEqual({});
	});

	it("checks the scope entity, priority, weights and deadline as the gateway does", () => {
		const form = conditionalRouterForm(router);
		expect(validateConditionalRouter({ ...form, scope_id: " " }, t)).toHaveProperty("scope_id");
		expect(validateConditionalRouter({ ...form, priority: "-1" }, t)).toHaveProperty("priority");
		expect(validateConditionalRouter({ ...form, priority: "1500" }, t)).toEqual({});
		expect(validateConditionalRouter({ ...form, targets: [] }, t)).toHaveProperty("targets");
		// A saved router may have no target: it passes its requests to the next router.
		expect(validateConditionalRouter({ ...form, targets: [] }, t, { requireTarget: false })).toEqual({});
		expect(validateConditionalRouter({ ...form, targets: [{ ...form.targets[0], weight: 0.5 }] }, t)).toHaveProperty("targets");
		expect(validateConditionalRouter({ ...form, ttft: "999999" }, t)).toHaveProperty("ttft");
	});
});
describe("conditionalRoutingChanges", () => {
	const saved = conditionalRouterForm(router);
	const savedCondition: ConditionalRouterCondition = {
		mode: "cel",
		celExpression: 'headers["x-env"] == "prod"',
		query: { combinator: "and", rules: [] },
	};

	it("sends nothing when the routing is as saved, as for a target-only edit", () => {
		expect(conditionalRoutingChanges(saved, savedCondition, saved, savedCondition)).toBeUndefined();
		const weights = {
			...saved,
			targets: [
				{ ...saved.targets[0], weight: 0.5 },
				{ ...saved.targets[1], weight: 0.5 },
			],
		};
		expect(conditionalRoutingChanges(saved, savedCondition, weights, savedCondition)).toBeUndefined();
	});

	it("sends only the fields that changed, never the scope it was not asked to move", () => {
		expect(conditionalRoutingChanges(saved, savedCondition, { ...saved, priority: "6" }, savedCondition)).toEqual({ priority: 6 });
		expect(conditionalRoutingChanges(saved, savedCondition, { ...saved, enabled: false }, savedCondition)).toEqual({ enabled: false });
		expect(conditionalRoutingChanges(saved, savedCondition, { ...saved, chain: false }, savedCondition)).toEqual({ chain: false });
		expect(conditionalRoutingChanges(saved, savedCondition, { ...saved, scope_id: "team-billing" }, savedCondition)).toEqual({
			scope: "team",
			scope_id: "team-billing",
		});
		expect(conditionalRoutingChanges(saved, savedCondition, saved, { ...savedCondition, celExpression: 'model == "o3"' })).toEqual({
			cel_expression: 'model == "o3"',
			query: undefined,
		});
	});

	it("keeps the saved priority when the field is left empty", () => {
		expect(conditionalRoutingChanges(saved, savedCondition, { ...saved, priority: "" }, savedCondition)).toBeUndefined();
	});

	it("compares a retry with the routing already saved, so switching back is sent", () => {
		const off = { ...router, routing: { ...router.routing, enabled: false } } as ModelRouter;
		const turnedOn = { ...conditionalRouterForm(off), enabled: true };
		const first = conditionalRoutingChanges(conditionalRouterForm(off), savedCondition, turnedOn, savedCondition);
		expect(first).toEqual({ enabled: true });

		// The switch was saved and a later write failed; the operator switches it back off.
		const baseline = withSavedRouting(off, first!);
		const switchedBack = { ...turnedOn, enabled: false };
		expect(conditionalRoutingChanges(conditionalRouterForm(baseline), savedCondition, switchedBack, savedCondition)).toEqual({
			enabled: false,
		});
	});
});
describe("conditionalTargetsSent", () => {
	// Targets saved through the API with a cutoff each: the form opens with the field empty.
	const mixed = conditionalRouterForm({
		...router,
		targets: [
			{ provider: "azure", model: "gpt-4o", weight: 0.5, ttft_timeout_ms: 1500 },
			{ provider: "openai", model: "gpt-4o", weight: 0.5, ttft_timeout_ms: 2000 },
		],
	});

	it("keeps each target's own cutoff while the field is untouched", () => {
		expect(mixed.ttft).toBe("");
		expect(JSON.parse(conditionalTargetsSent(mixed, mixed.ttft, false))).toEqual([
			{ provider: "azure", model: "gpt-4o", weight: 0.5, ttft_timeout_ms: 1500 },
			{ provider: "openai", model: "gpt-4o", weight: 0.5, ttft_timeout_ms: 2000 },
		]);
	});

	it("changes when a cutoff is typed and cleared, as the save then turns every cutoff off", () => {
		const cleared = conditionalTargetsSent({ ...mixed, ttft: "" }, mixed.ttft, true);
		expect(cleared).not.toBe(conditionalTargetsSent(mixed, mixed.ttft, false));
		expect(JSON.parse(cleared)).toEqual([
			{ provider: "azure", model: "gpt-4o", weight: 0.5 },
			{ provider: "openai", model: "gpt-4o", weight: 0.5 },
		]);
	});

	it("is unchanged when the shared cutoff is typed back to what it was", () => {
		const opened = conditionalRouterForm(router);
		expect(conditionalTargetsSent({ ...opened, ttft: "1500" }, opened.ttft, true)).toBe(conditionalTargetsSent(opened, opened.ttft, false));
	});
});