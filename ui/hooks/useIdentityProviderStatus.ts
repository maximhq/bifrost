import { IS_ENTERPRISE } from "@/lib/constants/config";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { useGetSCIMProvidersQuery } from "@enterprise/lib/store/apis/scimApi";

// Entra's on-behalf-of grant requires use_idp_credentials: see the Microsoft
// Entra ID section of docs/enterprise/token-exchange-identity-providers.mdx for
// why a dedicated exchange app can't work there.
const ENTRA_PROVIDER_NAMES = ["entra", "azure", "azuread"];

/**
 * useIdentityProviderStatus reports whether the deployment has an enabled
 * identity provider, and whether it is Microsoft Entra ID. Providers are read
 * only on enterprise builds and with UserProvisioning:View; otherwise, or while
 * skip is set, none is configured. idpStatusPending is true while a lookup that
 * runs has not answered yet, and idpStatusFailed when it failed without an answer;
 * either way idpConfigured is false, but neither means no provider is enabled.
 */
export function useIdentityProviderStatus({ skip = false }: { skip?: boolean } = {}) {
	const hasUserProvisioningAccess = useRbac(RbacResource.UserProvisioning, RbacOperation.View);
	const shouldSkip = skip || !IS_ENTERPRISE || !hasUserProvisioningAccess;
	const { data, isError } = useGetSCIMProvidersQuery(undefined, { skip: shouldSkip });
	// A skipped lookup still returns its last answer, which no longer applies.
	const scimProviders = shouldSkip ? undefined : data;
	const enabledProvider = scimProviders?.find((p) => (p as { enabled?: boolean }).enabled) as { name?: string } | undefined;
	return {
		idpConfigured: !!enabledProvider,
		isEntraIdp: ENTRA_PROVIDER_NAMES.includes((enabledProvider?.name ?? "").toLowerCase()),
		idpStatusPending: !shouldSkip && !scimProviders && !isError,
		idpStatusFailed: !shouldSkip && !scimProviders && isError,
	};
}