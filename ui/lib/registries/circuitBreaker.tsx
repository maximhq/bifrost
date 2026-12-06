// Runtime registry for the Circuit Breaker store.
//
// OSS owns the typed seam but registers nothing: the view stays inactive until
// a build fills the registry. The twsl build registers its RTK Query hooks in
// app/twsl/lib/registrations/circuitBreaker, reached through the @enterprise
// alias from the page and the registration index.

import type {
	CircuitBreakerPolicy,
	CircuitBreakerPolicyRequest,
	GetCircuitBreakerPoliciesResponse,
	GetCircuitBreakerStateResponse,
} from "@/lib/types/circuitBreaker";

export type CircuitBreakerQueryHook<TData, TArg = void> = (
	arg: TArg,
	options?: { pollingInterval?: number },
) => {
	data?: TData;
	isLoading: boolean;
	error?: unknown;
	refetch: () => unknown;
};

export type CircuitBreakerMutationHook<TResult, TArg> = () => readonly [
	(arg: TArg) => { unwrap: () => Promise<TResult> },
	{ isLoading: boolean },
];

export interface CircuitBreakerStore {
	useListCircuitBreakerPoliciesQuery: CircuitBreakerQueryHook<GetCircuitBreakerPoliciesResponse>;
	useGetCircuitBreakerStateQuery: CircuitBreakerQueryHook<GetCircuitBreakerStateResponse>;
	useCreateCircuitBreakerPolicyMutation: CircuitBreakerMutationHook<CircuitBreakerPolicy, CircuitBreakerPolicyRequest>;
	useUpdateCircuitBreakerPolicyMutation: CircuitBreakerMutationHook<
		CircuitBreakerPolicy,
		{ name: string; data: CircuitBreakerPolicyRequest }
	>;
	useDeleteCircuitBreakerPolicyMutation: CircuitBreakerMutationHook<{ status: string }, string>;
}

let store: CircuitBreakerStore | undefined;

/** Registers (or replaces) the store. Called once at module load by the injected build. */
export function registerCircuitBreakerStore(registered: CircuitBreakerStore): void {
	store = registered;
}

/** Returns the registered store, or undefined when the feature is not injected. */
export function getCircuitBreakerStore(): CircuitBreakerStore | undefined {
	return store;
}