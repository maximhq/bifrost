// twsl build registration for Circuit Breaker. Imported for its side effects by
// the page, so the OSS registry is filled before the view first renders.
import { registerCircuitBreakerStore } from "@/lib/registries/circuitBreaker";
import {
	useCreateCircuitBreakerPolicyMutation,
	useDeleteCircuitBreakerPolicyMutation,
	useGetCircuitBreakerStateQuery,
	useListCircuitBreakerPoliciesQuery,
	useUpdateCircuitBreakerPolicyMutation,
} from "@/app/twsl/lib/store/apis/circuitBreakerApi";

registerCircuitBreakerStore({
	useListCircuitBreakerPoliciesQuery,
	useGetCircuitBreakerStateQuery,
	useCreateCircuitBreakerPolicyMutation,
	useUpdateCircuitBreakerPolicyMutation,
	useDeleteCircuitBreakerPolicyMutation,
});