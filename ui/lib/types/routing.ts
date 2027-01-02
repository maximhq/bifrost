/**
 * Routing type definitions shared by the model router forms: targets,
 * fallbacks and the scopes a router can take requests from.
 */

import i18n from "@/lib/i18n";
import type { ParseKeys } from "i18next";

/** A fallback that may pin a provider key. The API accepts and returns the legacy "provider/model" string for unpinned entries. */
/** Wire object form of a fallback, used when it pins a provider key or sets skip_fallback_on_caller_fault. */
export interface RoutingFallbackObject {
	provider?: string;
	model?: string;
	key_id?: string;
	skip_fallback_on_caller_fault?: boolean;
}

export type RoutingFallbackWire = string | RoutingFallbackObject;

/** Form state, split so the sheet can drive separate provider and model selects. */
export interface RoutingFallbackFormData {
	provider: string;
	model: string;
	key_id: string;
	skip_fallback_on_caller_fault?: boolean;
}

export interface RoutingTarget {
	provider?: string;
	model?: string;
	key_id?: string;
	weight: number;
	/** Time-to-first-token deadline (ms) for streaming requests; unset when off. */
	ttft_timeout_ms?: number | null;
	/** When true, caller-fault failures do not try fallbacks for requests routed to this target. */
	skip_fallback_on_caller_fault?: boolean;
}

export interface RoutingTargetFormData {
	provider: string;
	model: string;
	key_id: string;
	weight: number;
	/** Deadline loaded from the stored target; kept so mixed values survive a save. */
	ttft_timeout_ms?: number;
	/** Loaded caller-fault fallback skip policy; preserved unchanged across dashboard saves. */
	skip_fallback_on_caller_fault?: boolean;
}

export enum RoutingScope {
	Global = "global",
	Team = "team",
	Customer = "customer",
	VirtualKey = "virtual_key",
	// Not part of ROUTING_SCOPES: the form offers it only when a user
	// picker is registered (builds with a user directory).
	User = "user",
}

// Labels resolve through i18n when read (getters) so the list follows the active locale.
const scopeOption = (value: RoutingScope, labelKey: ParseKeys<"models">) => ({
	value,
	get label(): string {
		return i18n.t(labelKey, { ns: "models" });
	},
});

export const ROUTING_SCOPES = [
	scopeOption(RoutingScope.Global, "routing.scopeGlobal"),
	scopeOption(RoutingScope.Team, "routing.scopeTeam"),
	scopeOption(RoutingScope.Customer, "routing.scopeCustomer"),
	scopeOption(RoutingScope.VirtualKey, "routing.scopeVirtualKey"),
];

export const DEFAULT_ROUTING_FALLBACK: RoutingFallbackFormData = {
	provider: "",
	model: "",
	key_id: "",
};

export const DEFAULT_ROUTING_TARGET: RoutingTargetFormData = {
	provider: "",
	model: "",
	key_id: "",
	weight: 1,
};