import { useGetModelsQuery } from "@/lib/store/apis/providersApi";
import { type DecisionModelListing, groupDecisionModels } from "@/lib/utils/decisionModelProviders";
import { useMemo } from "react";

// useDecisionModelListing reads every decision model the gateway lists across the
// configured providers, grouped by provider, which is what decides the providers
// a decision-model picker offers. It is fetched again each time a picker mounts,
// so a provider or key added since is offered the next time one opens.
// ready is false until a listing has arrived, while a refetch is in flight, and
// whenever the latest request failed, even with an earlier listing kept: until a
// current listing is known only the providers that serve every model are known to
// be decision providers, so nothing may conclude that any other one is not. The
// earlier listing still decides which providers a picker offers meanwhile.
export function useDecisionModelListing(): { listing: DecisionModelListing; ready: boolean } {
	// limit 0 lists every decision model: a provider is offered when it has any.
	const { data, isError, isFetching } = useGetModelsQuery({ decisions: true, limit: 0 }, { refetchOnMountOrArgChange: true });
	const listing = useMemo(() => groupDecisionModels(data?.models), [data]);
	return { listing, ready: data !== undefined && !isError && !isFetching };
}