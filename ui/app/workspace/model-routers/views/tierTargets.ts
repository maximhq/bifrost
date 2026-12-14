import { COMPLEXITY_TIER_VALUES, DecisionTier, ModelRouterTarget } from "@/lib/types/complexityRouter";
import { DEFAULT_ROUTING_TARGET, RoutingFallbackFormData, RoutingTargetFormData } from "@/lib/types/routingRules";
import { resolveTargetTTFTMs } from "@/lib/utils/routingRules";

// A target in the form: one model for one tier, with its tier's fallbacks. The
// gateway keeps the fallbacks on each target and uses the chosen one's, so the
// form edits one list per tier and writes it onto every target of the tier.
export interface TierTargetFormData extends RoutingTargetFormData {
	tier: DecisionTier;
	fallbacks: RoutingFallbackFormData[];
}

// An edit to the targets, applied to the latest list. One user action can
// make several edits in a row, as picking a provider sets it and clears the
// model and key, so each edit must build on the one before it rather than on
// the list the form last rendered.
export type TierTargetsUpdate = (targets: TierTargetFormData[]) => TierTargetFormData[];

// Changes the fields of the target at index, its place in the whole list.
export const updateTargetAt =
	(index: number, changes: Partial<TierTargetFormData>): TierTargetsUpdate =>
	(targets) =>
		targets.map((target, i) => (i === index ? { ...target, ...changes } : target));

// Adds a target to a tier, weighted with whatever the tier's other targets
// leave of 1, and with the tier's fallbacks, so the tier keeps one list.
export const addTargetTo =
	(tier: DecisionTier): TierTargetsUpdate =>
	(targets) => {
		const used = targets.filter((target) => target.tier === tier).reduce((sum, target) => sum + (target.weight || 0), 0);
		const weight = Math.max(0, parseFloat((1 - used).toFixed(4)));
		return [...targets, { ...DEFAULT_ROUTING_TARGET, tier, weight, fallbacks: [...tierFallbacks(targets, tier).fallbacks] }];
	};

// sameFallbacks reports whether two fallback lists route the same.
const sameFallbacks = (a: RoutingFallbackFormData[], b: RoutingFallbackFormData[]) => JSON.stringify(a) === JSON.stringify(b);

// sharedFallbacks is the one list a group of targets shows and is edited from:
// the first target's, empty when there is none. mixed is set when the targets
// carry different lists, which only a write outside the form makes; an edit
// then sets the shown list on all of them.
export function sharedFallbacks(targets: readonly { fallbacks: RoutingFallbackFormData[] }[]): {
	fallbacks: RoutingFallbackFormData[];
	mixed: boolean;
} {
	const fallbacks = targets[0]?.fallbacks ?? [];
	return { fallbacks, mixed: targets.some((target) => !sameFallbacks(target.fallbacks, fallbacks)) };
}

// tierFallbacks is the list a tier's fallbacks show and are edited from (see
// sharedFallbacks).
export function tierFallbacks(targets: TierTargetFormData[], tier: DecisionTier): { fallbacks: RoutingFallbackFormData[]; mixed: boolean } {
	return sharedFallbacks(targets.filter((target) => target.tier === tier));
}

// updateTierFallbacks applies an edit to a tier's fallbacks and sets the
// result on every target of the tier.
export const updateTierFallbacks =
	(tier: DecisionTier, update: (fallbacks: RoutingFallbackFormData[]) => RoutingFallbackFormData[]): TierTargetsUpdate =>
	(targets) => {
		const fallbacks = update(tierFallbacks(targets, tier).fallbacks);
		return targets.map((target) => (target.tier === tier ? { ...target, fallbacks } : target));
	};

// withRouterTTFT gives the targets the router's one first-token cutoff, as a
// conditional router's targets get theirs (see resolveTargetTTFTMs): while
// the field is as loaded each target keeps its own and a new one takes the
// shared value; once it is edited, its value goes on every target, an empty
// one turning the cutoff off.
export function withRouterTTFT(targets: TierTargetFormData[], input: string, loaded: string, edited: boolean): TierTargetFormData[] {
	return targets.map((target) => {
		const ms = resolveTargetTTFTMs(input, loaded, target.ttft_timeout_ms, edited);
		return { ...target, ttft_timeout_ms: ms > 0 ? ms : undefined };
	});
}

// Removes the target at index.
export const removeTargetAt =
	(index: number): TierTargetsUpdate =>
	(targets) =>
		targets.filter((_, i) => i !== index);

// heaviestTarget returns the target with the highest weight, the first of
// equal ones, or undefined when there is none. It is the target the routers
// list shows for a router or a tier.
export function heaviestTarget<T extends { weight: number }>(targets: readonly T[]): T | undefined {
	let heaviest: T | undefined;
	for (const target of targets) {
		if (!heaviest || target.weight > heaviest.weight) heaviest = target;
	}
	return heaviest;
}

// targetsByTier groups a classifier router's targets by tier, in tier order,
// each tier heaviest first. A target without a tier is left out.
export function targetsByTier(targets: readonly ModelRouterTarget[]): Record<DecisionTier, ModelRouterTarget[]> {
	const byTier = Object.fromEntries(COMPLEXITY_TIER_VALUES.map((tier) => [tier, [] as ModelRouterTarget[]])) as Record<
		DecisionTier,
		ModelRouterTarget[]
	>;
	for (const target of targets) {
		if (target.tier && target.tier in byTier) byTier[target.tier].push(target);
	}
	for (const tier of COMPLEXITY_TIER_VALUES) byTier[tier].sort((a, b) => b.weight - a.weight);
	return byTier;
}

// targetShare is a target's share of the weight of the targets it is chosen
// among, as a whole percentage; undefined when they carry no weight.
export function targetShare(target: { weight: number }, among: readonly { weight: number }[]): number | undefined {
	const total = among.reduce((sum, candidate) => sum + (candidate.weight > 0 ? candidate.weight : 0), 0);
	if (total <= 0) return undefined;
	return Math.round((Math.max(target.weight, 0) / total) * 100);
}

// distinctModelCount counts the different models targets send to, a provider
// and model pair each; a target that names neither keeps the request's model
// and counts as one more.
export function distinctModelCount(targets: readonly ModelRouterTarget[]): number {
	return new Set(targets.map((target) => `${target.provider ?? ""}/${target.model ?? ""}`)).size;
}