import type { ModelRouter, ModelRouterRouting, ModelRouterTarget } from "@/lib/types/modelRouters";
import { DEFAULT_ROUTING_TARGET, RoutingFallbackFormData, RoutingScope, RoutingTargetFormData } from "@/lib/types/routing";
import {
	denormalizeFallback,
	normalizeFallback,
	parseTTFTTimeoutInput,
	resolveTargetTTFTMs,
	summarizeTargetsTTFT,
} from "@/lib/utils/routing";
import type { TFunction } from "i18next";
import type { RuleGroupType } from "react-querybuilder";
import type { ConditionMode } from "./formParts";
import { sharedFallbacks } from "./tierTargets";

// A target in the form, with its own fallbacks. The gateway keeps the fallbacks
// on each target and uses the chosen one's, so the form edits one list for the
// router and writes it onto every target (see conditionalFallbacks).
export interface ConditionalTargetFormData extends RoutingTargetFormData {
	fallbacks: RoutingFallbackFormData[];
}

// A conditional router's routing as the form holds it, with the condition
// kept by the condition builder beside it.
export interface ConditionalRouterForm {
	enabled: boolean;
	chain: boolean;
	scope: string;
	scope_id: string;
	priority: string;
	targets: ConditionalTargetFormData[];
	// The first-token deadline as typed, applied to every target (see resolveTargetTTFTMs).
	ttft: string;
}

// ConditionalRouterCondition is the condition as the builder holds it.
export interface ConditionalRouterCondition {
	mode: ConditionMode;
	celExpression: string;
	query: RuleGroupType;
}

// conditionalRouterForm fills the form from a saved router, or from nothing
// for a new one: global, on, not chained, one target. A saved router with no
// target keeps none: it passes its requests on to the next router.
export function conditionalRouterForm(router?: Pick<ModelRouter, "routing" | "targets">): ConditionalRouterForm {
	const routing = router?.routing;
	const targets = router?.targets ?? [];
	return {
		enabled: routing?.enabled ?? true,
		chain: routing?.chain ?? false,
		scope: routing?.scope ?? RoutingScope.Global,
		scope_id: routing?.scope_id ?? "",
		priority: routing ? String(routing.priority) : "",
		targets:
			targets.length > 0
				? targets.map((target) => ({
						provider: target.provider ?? "",
						model: target.model ?? "",
						key_id: target.key_id ?? "",
						weight: target.weight,
						ttft_timeout_ms: target.ttft_timeout_ms,
						...(target.skip_fallback_on_caller_fault ? { skip_fallback_on_caller_fault: true } : {}),
						fallbacks: (target.fallbacks ?? []).map(normalizeFallback),
					}))
				: router
					? []
					: [{ ...DEFAULT_ROUTING_TARGET, fallbacks: [] }],
		ttft: summarizeTargetsTTFT(targets).ms?.toString() ?? "",
	};
}

// validateConditionalRouter checks the form the way the gateway does, so each
// problem shows before a round trip: a scoped router names its entity, the
// priority is a whole number from 0, each target has a weight above 0, the
// weights add up to 1, and the first-token deadline is in range. A new router
// needs a target; a saved one may have none (requireTarget false), as the
// gateway then passes its requests to the next router.
export function validateConditionalRouter(
	form: ConditionalRouterForm,
	t: TFunction<"models">,
	{ requireTarget = true }: { requireTarget?: boolean } = {},
): Partial<Record<"scope_id" | "priority" | "targets" | "ttft", string>> {
	const errors: Partial<Record<"scope_id" | "priority" | "targets" | "ttft", string>> = {};
	if (form.scope !== RoutingScope.Global && !form.scope_id.trim()) {
		errors.scope_id = t("routing.modelRouters.conditional.scopeEntityRequired");
	}
	const priority = Number(form.priority);
	if (form.priority.trim() !== "" && (!Number.isInteger(priority) || priority < 0)) {
		errors.priority = t("routing.modelRouters.routing.priorityInvalid");
	}
	if (form.targets.length === 0) {
		if (requireTarget) errors.targets = t("routing.atLeastOneTarget");
	} else if (form.targets.some((target) => !(target.weight > 0))) {
		errors.targets = t("routing.targetWeightGtZero");
	} else {
		const total = form.targets.reduce((sum, target) => sum + target.weight, 0);
		if (Math.abs(total - 1) > 0.001) errors.targets = t("routing.weightsMustSum", { total: total.toFixed(4) });
	}
	if (parseTTFTTimeoutInput(form.ttft) === null) {
		errors.ttft = t("routing.ttftInvalid", { max: 300000 });
	}
	return errors;
}

// conditionalFallbacks is the list the router's fallbacks show and are edited
// from: its first target's, mixed when its targets carry different lists (see
// sharedFallbacks).
export function conditionalFallbacks(form: ConditionalRouterForm): { fallbacks: RoutingFallbackFormData[]; mixed: boolean } {
	return sharedFallbacks(form.targets);
}

// withConditionalFallbacks applies an edit to the router's fallbacks and sets
// the result on every target.
export function withConditionalFallbacks(
	form: ConditionalRouterForm,
	update: (fallbacks: RoutingFallbackFormData[]) => RoutingFallbackFormData[],
): ConditionalRouterForm {
	const fallbacks = update(conditionalFallbacks(form).fallbacks);
	return { ...form, targets: form.targets.map((target) => ({ ...target, fallbacks })) };
}

// conditionalRouterTargets turns the form's targets into the wire ones, each
// with its fallbacks, leaving out a row with no provider. An untouched deadline
// keeps each target's own (see resolveTargetTTFTMs); an edited one applies to
// every target, 0 turning it off.
export function conditionalRouterTargets(form: ConditionalRouterForm, loadedTTFT: string, ttftEdited: boolean): ModelRouterTarget[] {
	return form.targets.map((target) => {
		const ttft = resolveTargetTTFTMs(form.ttft, loadedTTFT, target.ttft_timeout_ms, ttftEdited);
		const fallbacks = target.fallbacks.filter((fallback) => fallback.provider.trim()).map(denormalizeFallback);
		return {
			provider: target.provider || undefined,
			model: target.model || undefined,
			key_id: target.key_id || undefined,
			weight: target.weight,
			...(ttft > 0 ? { ttft_timeout_ms: ttft } : {}),
			...(target.skip_fallback_on_caller_fault ? { skip_fallback_on_caller_fault: true } : {}),
			...(fallbacks.length > 0 ? { fallbacks } : {}),
		};
	});
}

// conditionalTargetsSent is the targets a save sends (conditionalRouterTargets), as one string to
// compare with what was last sent. It reads the cutoff as it applies, not as typed: on targets with
// different cutoffs the field opens empty, and once a cutoff is typed and cleared the field reads
// the same while a save turns every cutoff off.
export function conditionalTargetsSent(form: ConditionalRouterForm, loadedTTFT: string, ttftEdited: boolean): string {
	return JSON.stringify(conditionalRouterTargets(form, loadedTTFT, ttftEdited));
}

// conditionalRouterRouting turns the form and condition into the routing to
// send. An empty priority is left out, so a new router goes after the others
// in its scope.
export function conditionalRouterRouting(form: ConditionalRouterForm, condition: ConditionalRouterCondition): Partial<ModelRouterRouting> {
	const isGlobal = form.scope === RoutingScope.Global;
	const routing: Partial<ModelRouterRouting> = {
		enabled: form.enabled,
		chain: form.chain,
		scope: form.scope as ModelRouterRouting["scope"],
		scope_id: isGlobal ? undefined : form.scope_id.trim(),
		cel_expression: condition.celExpression.trim(),
		query: condition.mode === "builder" ? condition.query : undefined,
	};
	if (form.priority.trim() !== "") routing.priority = Number(form.priority);
	return routing;
}
// conditionalRoutingChanges is the routing a save of an existing router sends: only the fields
// that differ from the router as last saved, so a change saved elsewhere meanwhile is not
// overwritten, and a scope that did not move is not sent to be looked up again. The condition
// counts as changed when its expression or its editor mode did, as in routerSheetChanges. An
// empty priority keeps the saved one. Undefined when nothing differs.
export function conditionalRoutingChanges(
	saved: ConditionalRouterForm,
	savedCondition: ConditionalRouterCondition,
	form: ConditionalRouterForm,
	condition: ConditionalRouterCondition,
): Partial<ModelRouterRouting> | undefined {
	const routing: Partial<ModelRouterRouting> = {};
	const isGlobal = form.scope === RoutingScope.Global;
	const scopeId = isGlobal ? "" : form.scope_id.trim();
	if (form.scope !== saved.scope || scopeId !== (saved.scope === RoutingScope.Global ? "" : saved.scope_id)) {
		routing.scope = form.scope as ModelRouterRouting["scope"];
		routing.scope_id = isGlobal ? undefined : scopeId;
	}
	const celExpression = condition.celExpression.trim();
	if (celExpression !== savedCondition.celExpression.trim() || condition.mode !== savedCondition.mode) {
		routing.cel_expression = celExpression;
		routing.query = condition.mode === "builder" ? condition.query : undefined;
	}
	if (form.priority.trim() !== "" && Number(form.priority) !== Number(saved.priority)) routing.priority = Number(form.priority);
	if (form.enabled !== saved.enabled) routing.enabled = form.enabled;
	if (form.chain !== saved.chain) routing.chain = form.chain;
	return Object.keys(routing).length > 0 ? routing : undefined;
}