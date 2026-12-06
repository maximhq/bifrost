// Injected edition API barrel. Imported for its side effects by the OSS store,
// so every edition endpoint is injected into baseApi before first use.
import "./circuitBreakerApi";

export const scimApi = null;
export const guardrailsApi = null;
export const clusterApi = null;
export const rbacApi = null;
export const auditLogsApi = null;

export const apis = [];

export {
	useListCircuitBreakerPoliciesQuery,
	useGetCircuitBreakerStateQuery,
	useCreateCircuitBreakerPolicyMutation,
	useUpdateCircuitBreakerPolicyMutation,
	useDeleteCircuitBreakerPolicyMutation,
} from "./circuitBreakerApi";