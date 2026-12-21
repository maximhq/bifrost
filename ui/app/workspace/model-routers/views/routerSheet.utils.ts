import { sameTargetSelection, type ModelRouter, type ModelRouterRouting } from "@/lib/types/modelRouters";
import { RoutingScope } from "@/lib/types/routing";
import type { ModelRouterSheetFormSchema } from "@/lib/types/schemas";
import type { RuleGroupType } from "react-querybuilder";
import type { ConditionMode } from "./formParts";

// RouterCondition is the routing condition as the condition builder holds it.
export interface RouterCondition {
	mode: ConditionMode;
	celExpression: string;
	query: RuleGroupType;
}

// RouterSheetChanges is what a save of a router's form sends: the routing
// fields (and the on/off switch) on the routing endpoint, the name and
// description on the router's own. A part or field
// left out is unchanged and is not sent, so the gateway keeps what it has.
export interface RouterSheetChanges {
	routing?: Partial<ModelRouterRouting>;
	identity?: { name?: string; description?: string };
}

// routerSheetDefaults fills a router's form from the saved router: its details
// (name, description, on or off) and its routing. A conditional router's sheet
// edits only the details through it, so it leaves the routing at these saved
// values.
export function routerSheetDefaults(router: ModelRouter): ModelRouterSheetFormSchema {
	return {
		name: router.name,
		description: router.description ?? "",
		enabled: router.routing.enabled,
		chain: router.routing.chain ?? false,
		empty_target: router.routing.empty_target ?? "original_model",
		target_selection: router.routing.target_selection ?? [],
		scope: router.routing.scope,
		scope_id: router.routing.scope_id ?? "",
		priority: String(router.routing.priority),
	};
}

// routerSheetChanges compares a router's form with its baseline: the router as
// it was when the form opened, with any routing it has since saved
// (withSavedRouting), never a copy refreshed from elsewhere. Only what
// differs is sent, field group by field group, and the routing endpoint keeps
// every field a body leaves out, so a change saved elsewhere meanwhile is not
// overwritten: the scope with its entity, the condition (its expression and
// the builder query it came from, which the gateway stores together), the
// priority, and `enabled` when the switch moved. The condition counts as
// changed when its expression or its editor mode did: the builder's query is
// only how the expression was built. The name and description are each sent
// only when edited.
export function routerSheetChanges(
	baseline: ModelRouter,
	values: ModelRouterSheetFormSchema,
	condition: RouterCondition,
	baselineMode: ConditionMode,
): RouterSheetChanges {
	const saved = baseline.routing;
	const isGlobal = values.scope === RoutingScope.Global;
	const scopeId = isGlobal ? "" : values.scope_id.trim();
	const priority = Number(values.priority);
	const celExpression = condition.celExpression.trim();

	const routing: Partial<ModelRouterRouting> = {};
	if (values.scope !== saved.scope || scopeId !== (isGlobal ? "" : (saved.scope_id ?? ""))) {
		routing.scope = values.scope as ModelRouterRouting["scope"];
		routing.scope_id = isGlobal ? undefined : scopeId;
	}
	if (celExpression !== (saved.cel_expression ?? "").trim() || condition.mode !== baselineMode) {
		routing.cel_expression = celExpression;
		routing.query = condition.mode === "builder" ? condition.query : undefined;
	}
	if (priority !== saved.priority) routing.priority = priority;
	if (values.enabled !== saved.enabled) routing.enabled = values.enabled;
	if (values.chain !== (saved.chain ?? false)) routing.chain = values.chain;
	if (values.empty_target !== (saved.empty_target ?? "original_model")) routing.empty_target = values.empty_target;
	if (!sameTargetSelection(values.target_selection, saved.target_selection)) routing.target_selection = values.target_selection;

	const changes: RouterSheetChanges = {};
	if (Object.keys(routing).length > 0) changes.routing = routing;
	const identity = routerIdentityChanges(baseline, values);
	if (identity) changes.identity = identity;
	return changes;
}

// routerIdentityChanges is the name and description a save sends: each only
// when it differs from the baseline, and undefined when neither does.
export function routerIdentityChanges(
	baseline: ModelRouter,
	values: Pick<ModelRouterSheetFormSchema, "name" | "description">,
): RouterSheetChanges["identity"] {
	const identity: NonNullable<RouterSheetChanges["identity"]> = {};
	const name = values.name.trim();
	const description = values.description.trim();
	if (name !== baseline.name) identity.name = name;
	if (description !== (baseline.description ?? "")) identity.description = description;
	return identity.name !== undefined || identity.description !== undefined ? identity : undefined;
}

// withSavedRouting is baseline with a routing update the gateway accepted
// applied as the gateway applies it: the fields sent replace their saved
// values, and a condition sent replaces the stored query too, even when it
// sends none. baseline is not modified.
export function withSavedRouting(baseline: ModelRouter, sent: Partial<ModelRouterRouting>): ModelRouter {
	const routing: ModelRouterRouting = { ...baseline.routing };
	if (sent.scope !== undefined) {
		routing.scope = sent.scope;
		routing.scope_id = sent.scope_id;
	}
	if (sent.cel_expression !== undefined) {
		routing.cel_expression = sent.cel_expression;
		routing.query = sent.query;
	}
	if (sent.priority !== undefined) routing.priority = sent.priority;
	if (sent.enabled !== undefined) routing.enabled = sent.enabled;
	if (sent.chain !== undefined) routing.chain = sent.chain;
	if (sent.empty_target !== undefined) routing.empty_target = sent.empty_target;
	// The gateway omits an empty list, as it does an empty_target of original_model.
	if (sent.target_selection !== undefined) routing.target_selection = sent.target_selection.length > 0 ? sent.target_selection : undefined;
	return { ...baseline, routing };
}

// routingSaveOrder splits a routing save around a targets save. The routing goes first, so a
// taken priority or a bad condition is refused before the targets change, except turning the
// router on, which waits until its new targets are saved: turned on first, it would serve the
// targets they replace, and keep serving them if their save failed.
export function routingSaveOrder(
	routing: Partial<ModelRouterRouting> | undefined,
	targetsChanged: boolean,
): { before?: Partial<ModelRouterRouting>; after?: Partial<ModelRouterRouting> } {
	if (!routing) return {};
	if (routing.enabled !== true || !targetsChanged) return { before: routing };
	const { enabled, ...rest } = routing;
	return Object.keys(rest).length > 0 ? { before: rest, after: { enabled } } : { after: { enabled } };
}

// hasRouterSheetChanges reports whether a save would send anything.
export function hasRouterSheetChanges(changes: RouterSheetChanges): boolean {
	return changes.routing !== undefined || changes.identity !== undefined;
}