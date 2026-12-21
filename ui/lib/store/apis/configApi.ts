import i18n from "@/lib/i18n";
import { BifrostConfig, GlobalProxyConfig, LatestReleaseResponse } from "@/lib/types/config";
import { baseApi } from "./baseApi";

export const LATEST_RELEASE_TIMEOUT_MS = 3000;

export async function fetchLatestRelease(signal?: AbortSignal, timeoutMs = LATEST_RELEASE_TIMEOUT_MS) {
	const controller = new AbortController();
	let timedOut = false;
	const onAbort = () => controller.abort(signal?.reason);

	if (signal) {
		if (signal.aborted) {
			controller.abort(signal.reason);
		} else {
			signal.addEventListener("abort", onAbort, { once: true });
		}
	}

	const timer = setTimeout(() => {
		timedOut = true;
		controller.abort();
	}, timeoutMs);

	try {
		const response = await fetch("https://getbifrost.ai/latest-release", {
			signal: controller.signal,
			headers: {
				Accept: "application/json",
			},
		});
		if (!response.ok) {
			throw new Error(`Request failed with status ${response.status}`);
		}
		const data = (await response.json()) as Record<string, unknown>;
		const normalized: LatestReleaseResponse = {
			name: String(data?.name ?? data?.tag ?? data?.version ?? ""),
			changelogUrl: String(data?.changelogUrl ?? data?.changelog_url ?? ""),
		};
		return { data: normalized };
	} catch (error) {
		if (timedOut) {
			console.warn("Latest release fetch timed out after 3s");
			return {
				error: {
					status: "TIMEOUT_ERROR" as const,
					error: "Request timeout",
					data: { error: { message: i18n.t("apiErrors.requestTimeout") } },
				},
			};
		}
		console.error("Latest release fetch error:", error instanceof Error ? error.message : error);
		return {
			error: {
				status: "FETCH_ERROR" as const,
				error: String(error),
				data: { error: { message: i18n.t("apiErrors.network") } },
			},
		};
	} finally {
		clearTimeout(timer);
		signal?.removeEventListener("abort", onAbort);
	}
}

const isPlainObject = (value: unknown): value is Record<string, unknown> =>
	typeof value === "object" && value !== null && !Array.isArray(value);

const applyMetadataPatch = (metadata: BifrostConfig["metadata"] | undefined, patch: Record<string, unknown>): Record<string, unknown> => {
	const next = { ...(metadata ?? {}) };
	Object.entries(patch).forEach(([key, value]) => {
		if (value === null) {
			delete next[key];
			return;
		}
		const currentValue = next[key];
		next[key] = isPlainObject(value) && isPlainObject(currentValue) ? applyMetadataPatch(currentValue, value) : value;
	});
	return next;
};

export const configApi = baseApi.injectEndpoints({
	endpoints: (builder) => ({
		getUserAgentMappings: builder.query<{ mappings: UserAgentMapping[] }, void>({
			query: () => ({
				url: "/logs/user-agent-mappings",
			}),
			providesTags: ["UserAgentMappings"],
		}),
		createUserAgentMapping: builder.mutation<UserAgentMapping, UserAgentMappingPayload>({
			query: (data) => ({
				url: "/logs/user-agent-mappings",
				method: "POST",
				body: data,
			}),
			invalidatesTags: ["UserAgentMappings"],
		}),
		updateUserAgentMapping: builder.mutation<UserAgentMapping, { id: string; data: UserAgentMappingPayload }>({
			query: ({ id, data }) => ({
				url: `/logs/user-agent-mappings/${id}`,
				method: "PUT",
				body: data,
			}),
			invalidatesTags: ["UserAgentMappings"],
		}),
		getAppIcons: builder.query<{ icons: AppIcon[] }, void>({
			query: () => ({
				url: "/logs/app-icons",
			}),
			providesTags: ["UserAgentMappings"],
		}),
		deleteUserAgentMapping: builder.mutation<{ success: boolean }, string>({
			query: (id) => ({
				url: `/logs/user-agent-mappings/${id}`,
				method: "DELETE",
			}),
			invalidatesTags: ["UserAgentMappings"],
		}),

		// Get core configuration
		getCoreConfig: builder.query<BifrostConfig, { fromDB?: boolean }>({
			query: ({ fromDB = false } = {}) => ({
				url: "/config",
				params: { from_db: fromDB },
			}),
			providesTags: ["Config"],
		}),

		// Get version information
		getVersion: builder.query<string, void>({
			query: () => ({
				url: "/version",
			}),
		}),

		// Get latest release from public site
		getLatestRelease: builder.query<LatestReleaseResponse, void>({
			queryFn: async (_arg, { signal }) => fetchLatestRelease(signal),
			keepUnusedDataFor: 300, // Cache for 5 minutes (seconds)
		}),
		// Update core configuration
		updateCoreConfig: builder.mutation<null, BifrostConfig>({
			query: (data) => ({
				url: "/config",
				method: "PUT",
				body: data,
			}),
			invalidatesTags: ["Config"],
		}),

		// Update proxy configuration
		updateProxyConfig: builder.mutation<null, GlobalProxyConfig>({
			query: (data) => ({
				url: "/proxy-config",
				method: "PUT",
				body: data,
			}),
			invalidatesTags: ["Config"],
		}),

		// Force a pricing sync immediately
		forcePricingSync: builder.mutation<null, void>({
			query: () => ({
				url: "/pricing/force-sync",
				method: "POST",
			}),
			invalidatesTags: ["Config"],
		}),

		// Merge-patch the ClientConfig.metadata UI/admin preferences blob.
		// Pass {key: null} to remove a key.
		updateClientMetadata: builder.mutation<{ success: boolean }, Record<string, unknown>>({
			query: (patch) => ({
				url: "/config/metadata",
				method: "POST",
				body: patch,
			}),
			async onQueryStarted(patch, { dispatch, queryFulfilled }) {
				const patchResults = [
					dispatch(
						configApi.util.updateQueryData("getCoreConfig", {}, (draft) => {
							draft.metadata = applyMetadataPatch(draft.metadata, patch);
						}),
					),
					dispatch(
						configApi.util.updateQueryData("getCoreConfig", { fromDB: true }, (draft) => {
							draft.metadata = applyMetadataPatch(draft.metadata, patch);
						}),
					),
				];
				try {
					await queryFulfilled;
				} catch {
					patchResults.forEach((patchResult) => patchResult.undo());
				}
			},
		}),
	}),
});

export type UserAgentMappingMatchType = "contains" | "starts_with" | "exact" | "regex";

export interface UserAgentMapping {
	id: string;
	pattern: string;
	match_type: UserAgentMappingMatchType;
	app: string;
	logo?: string;
	logo_mime?: string | null;
	is_active: boolean;
	created_at: string;
	updated_at: string;
}

export interface AppIcon {
	app: string;
	logo: string;
	logo_mime: string;
}

export interface UserAgentMappingPayload {
	pattern: string;
	match_type: UserAgentMappingMatchType;
	app: string;
	logo?: string;
	logo_mime?: string | null;
	is_active: boolean;
}

export const {
	useGetVersionQuery,
	useGetCoreConfigQuery,
	useUpdateCoreConfigMutation,
	useUpdateProxyConfigMutation,
	useForcePricingSyncMutation,
	useUpdateClientMetadataMutation,
	useLazyGetCoreConfigQuery,
	useGetLatestReleaseQuery,
	useLazyGetLatestReleaseQuery,
	useGetUserAgentMappingsQuery,
	useGetAppIconsQuery,
	useCreateUserAgentMappingMutation,
	useUpdateUserAgentMappingMutation,
	useDeleteUserAgentMappingMutation,
} = configApi;