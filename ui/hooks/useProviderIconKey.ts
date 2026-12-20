import { ProviderIconType, resolveProviderIconKey } from "@/lib/constants/icons";
import { useGetProvidersQuery } from "@/lib/store/apis/providersApi";
import { useMemo } from "react";

// useProviderIconKey returns how a provider is drawn, as the providers page and the provider
// picker draw it: the provider's own icon, or a custom provider's base provider's. A provider
// without either has no icon.
export function useProviderIconKey(): (provider?: string) => ProviderIconType | undefined {
	const { data: providers } = useGetProvidersQuery();
	return useMemo(() => {
		const baseTypes = new Map<string, string | undefined>(
			(providers ?? []).map((provider) => [provider.name, provider.custom_provider_config?.base_provider_type]),
		);
		return (provider?: string) => (provider ? resolveProviderIconKey(provider, baseTypes.get(provider)) : undefined);
	}, [providers]);
}