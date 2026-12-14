import {
	CreateMCPClientRequest,
	CreateMCPLibraryEntryRequest,
	GetMCPClientsParams,
	GetMCPClientsResponse,
	GetMCPLibraryParams,
	GetMCPLibraryResponse,
	MCPLibraryEntry,
	MCPLibraryFilterData,
	MCPOpenAPIPreviewRequest,
	MCPOpenAPIPreviewResponse,
	OAuthFlowResponse,
	OAuthStatusResponse,
	UpdateMCPClientRequest,
	UpdateMCPClientResponse,
} from "@/lib/types/mcp";
import { baseApi } from "./baseApi";
import { textOrJSONError } from "./responseHandlers";

type CreateMCPClientResponse = { status: "success"; message: string } | OAuthFlowResponse;

// Response of POST /mcp/client/{id}/initiate-verification — same flow fields as
// OAuthFlowResponse but without a required message, plus polling/completion hints.
type InitiateMCPClientVerificationResponse = Omit<OAuthFlowResponse, "message"> & {
	message?: string;
	status_url?: string;
	complete_url?: string;
	next_steps?: string[];
	// Set only by /reregister, so the caller can report which
	// client the consent it is about to run belongs to.
	registered_client_id?: string;
	previous_client_id?: string;
};

export const mcpApi = baseApi.injectEndpoints({
	endpoints: (builder) => ({
		// Get MCP clients with pagination
		getMCPClients: builder.query<GetMCPClientsResponse, GetMCPClientsParams | void>({
			query: (params) => ({
				url: "/mcp/clients",
				params: {
					...(params?.limit !== undefined && { limit: params.limit }),
					...(params?.offset !== undefined && { offset: params.offset }),
					...(params?.search && { search: params.search }),
					...(params?.server && { server: params.server }),
					...(params?.connection_type && { connection_type: params.connection_type }),
					...(params?.auth_type && { auth_type: params.auth_type }),
					...(params?.state && { state: params.state }),
					...(params?.virtual_keys && { virtual_keys: params.virtual_keys }),
					...(params?.code_mode !== undefined && { code_mode: params.code_mode }),
					...(params?.disabled !== undefined && { disabled: params.disabled }),
					...(params?.allowed_by_default !== undefined && { allowed_by_default: params.allowed_by_default }),
				},
			}),
			providesTags: ["MCPClients"],
		}),

		// Get MCP library catalog (synced) with search/filter/sort/pagination
		getMCPLibrary: builder.query<GetMCPLibraryResponse, GetMCPLibraryParams | void>({
			query: (params) => ({
				url: "/mcp/library",
				params: {
					...(params?.search && { search: params.search }),
					...(params?.category && { category: params.category }),
					...(params?.connection_type && { connection_type: params.connection_type }),
					...(params?.auth_type && { auth_type: params.auth_type }),
					...(params?.tags && { tags: params.tags }),
					...(params?.sort_by && { sort_by: params.sort_by }),
					...(params?.order && { order: params.order }),
					...(params?.limit !== undefined && { limit: params.limit }),
					...(params?.offset !== undefined && { offset: params.offset }),
				},
			}),
			providesTags: ["MCPLibrary"],
		}),

		// Get distinct facet values for the MCP library filter sidebar
		getMCPLibraryFilterData: builder.query<MCPLibraryFilterData, void>({
			query: () => ({ url: "/mcp/library/filterdata" }),
			providesTags: ["MCPLibrary"],
		}),

		// Force an immediate MCP library catalog sync
		forceSyncMCPLibrary: builder.mutation<{ status: string; message: string }, void>({
			query: () => ({
				url: "/mcp/library/force-sync",
				method: "POST",
			}),
			invalidatesTags: ["MCPLibrary"],
		}),

		// Publish a custom (org-internal) MCP server into the library
		createMCPLibraryEntry: builder.mutation<{ status: string; message: string; entry: MCPLibraryEntry }, CreateMCPLibraryEntryRequest>({
			query: (data) => ({
				url: "/mcp/library",
				method: "POST",
				body: data,
			}),
			invalidatesTags: ["MCPLibrary"],
		}),

		// Soft-delete (hide) a library entry — remote or custom — by numeric id
		deleteMCPLibraryEntry: builder.mutation<{ status: string; message: string }, number>({
			query: (id) => ({
				url: `/mcp/library/${id}`,
				method: "DELETE",
			}),
			async onQueryStarted(id, { dispatch, getState, queryFulfilled }) {
				// Optimistically remove the row from every cached getMCPLibrary page
				// so it disappears immediately; roll back the patches if the request fails.
				const patches: { undo: () => void }[] = [];
				const queries = (getState() as any).api.queries;
				for (const entry of Object.values(queries) as any[]) {
					if (entry?.endpointName !== "getMCPLibrary" || entry?.status !== "fulfilled") continue;
					patches.push(
						dispatch(
							mcpApi.util.updateQueryData("getMCPLibrary", entry.originalArgs, (draft) => {
								if (!draft.servers) return;
								const before = draft.servers.length;
								draft.servers = draft.servers.filter((s) => s.id !== id);
								if (draft.servers.length < before) {
									draft.count = Math.max(0, (draft.count || 0) - 1);
									draft.total_count = Math.max(0, (draft.total_count || 0) - 1);
								}
							}),
						),
					);
				}
				try {
					await queryFulfilled;
				} catch {
					patches.forEach((p) => p.undo());
				}
			},
			// Keep tag invalidation as a fallback to reconcile with the server.
			invalidatesTags: ["MCPLibrary"],
		}),
		// Create new MCP client
		createMCPClient: builder.mutation<CreateMCPClientResponse, CreateMCPClientRequest>({
			query: (data) => ({
				url: "/mcp/client",
				method: "POST",
				body: data,
			}),
			async onQueryStarted(arg, { dispatch, getState, queryFulfilled }) {
				try {
					await queryFulfilled;
					// Library entries carry a server-computed "installed" flag.
					dispatch(mcpApi.util.invalidateTags(["MCPLibrary"]));
					// MCP create may return an OAuth flow response, so we can't optimistically
					// add the client — just invalidate to refetch
					const queries = (getState() as any).api.queries;
					for (const entry of Object.values(queries) as any[]) {
						if (entry?.endpointName !== "getMCPClients" || entry?.status !== "fulfilled") continue;
						dispatch(mcpApi.util.invalidateTags(["MCPClients"]));
						break;
					}
				} catch {}
			},
		}),

		// Parse an OpenAPI/Swagger document into the tools Bifrost would synthesize.
		// Nothing is persisted, so no cache tags are involved.
		previewOpenAPISpec: builder.mutation<MCPOpenAPIPreviewResponse, MCPOpenAPIPreviewRequest>({
			query: (body) => ({
				url: "/mcp/openapi/preview",
				method: "POST",
				body,
			}),
		}),

		// The stored document of an openapi client (client reads omit it).
		getMCPClientOpenAPISpec: builder.query<string, string>({
			query: (id) => ({
				url: `/mcp/client/${id}/openapi-spec`,
				responseHandler: textOrJSONError,
			}),
			// Per client: a replaced document or a deleted client refetches only this copy.
			providesTags: (_result, _error, id) => [{ type: "MCPClientOpenAPISpec", id }],
		}),

		// Update existing MCP client
		updateMCPClient: builder.mutation<UpdateMCPClientResponse, { id: string; data: UpdateMCPClientRequest }>({
			query: ({ id, data }) => ({
				url: `/mcp/client/${id}`,
				method: "PUT",
				body: data,
			}),
			async onQueryStarted({ id, data }, { dispatch, getState, queryFulfilled }) {
				try {
					await queryFulfilled;
					// A rename or new target can change a library entry's "installed" flag.
					dispatch(mcpApi.util.invalidateTags(["MCPLibrary"]));
					// A replaced OpenAPI document changes the tool list, which the
					// field-by-field patch below cannot reconstruct: refetch instead.
					if (data.openapi_config !== undefined) {
						dispatch(mcpApi.util.invalidateTags(["MCPClients", { type: "MCPClientOpenAPISpec", id }]));
						return;
					}
					// A new connection or auth type reconnects the client, which drops its
					// tools and can change its state: refetch every cached list instead.
					if (
						data.connection_type !== undefined ||
						data.connection_string !== undefined ||
						data.stdio_config !== undefined ||
						data.auth_type !== undefined
					) {
						dispatch(mcpApi.util.invalidateTags(["MCPClients"]));
						return;
					}
					const queries = (getState() as any).api.queries;
					for (const entry of Object.values(queries) as any[]) {
						if (entry?.endpointName !== "getMCPClients" || entry?.status !== "fulfilled") continue;
						dispatch(
							mcpApi.util.updateQueryData("getMCPClients", entry.originalArgs, (draft) => {
								if (!draft.clients) return;
								const index = draft.clients.findIndex((c) => c.config.client_id === id);
								if (index !== -1) {
									// Merge the updated fields into the existing client
									if (data.name !== undefined) draft.clients[index].config.name = data.name;
									if (data.is_code_mode_client !== undefined) draft.clients[index].config.is_code_mode_client = data.is_code_mode_client;
									if (data.server_type_on_slug !== undefined) draft.clients[index].config.server_type_on_slug = data.server_type_on_slug;
									if (data.headers !== undefined) draft.clients[index].config.headers = data.headers;
									if (data.per_user_header_keys !== undefined) draft.clients[index].config.per_user_header_keys = data.per_user_header_keys;
									if (data.tools_to_execute !== undefined) draft.clients[index].config.tools_to_execute = data.tools_to_execute;
									if (data.tools_to_auto_execute !== undefined)
										draft.clients[index].config.tools_to_auto_execute = data.tools_to_auto_execute;
									if (data.prompts_to_expose !== undefined) draft.clients[index].config.prompts_to_expose = data.prompts_to_expose;
									if (data.resources_to_expose !== undefined) draft.clients[index].config.resources_to_expose = data.resources_to_expose;
									if (data.is_ping_available !== undefined) draft.clients[index].config.is_ping_available = data.is_ping_available;
									if (data.needs_session_stickiness !== undefined)
										draft.clients[index].config.needs_session_stickiness = data.needs_session_stickiness;
									if (data.tool_pricing !== undefined) draft.clients[index].config.tool_pricing = data.tool_pricing;
									// The request carries minutes, but the cached config mirrors the GET
									// response, which carries nanoseconds. Convert so the cache stays in
									// the server's unit instead of drifting until the next refetch.
									if (data.tool_sync_interval !== undefined)
										draft.clients[index].config.tool_sync_interval = data.tool_sync_interval * 6e10;
									if (data.disabled !== undefined) {
										draft.clients[index].config.disabled = data.disabled;
										if (data.disabled) {
											draft.clients[index].state = "disabled";
										}
									}
								}
							}),
						);
					}
				} catch {}
			},
		}),

		// Delete MCP client
		deleteMCPClient: builder.mutation<any, string>({
			query: (id) => ({
				url: `/mcp/client/${id}`,
				method: "DELETE",
			}),
			async onQueryStarted(id, { dispatch, getState, queryFulfilled }) {
				try {
					await queryFulfilled;
					// A deleted client's stored document is gone; drop the cached copy.
					// Library entries it installed are no longer "installed".
					dispatch(mcpApi.util.invalidateTags([{ type: "MCPClientOpenAPISpec", id }, "MCPLibrary"]));
					const queries = (getState() as any).api.queries;
					for (const entry of Object.values(queries) as any[]) {
						if (entry?.endpointName !== "getMCPClients" || entry?.status !== "fulfilled") continue;
						dispatch(
							mcpApi.util.updateQueryData("getMCPClients", entry.originalArgs, (draft) => {
								if (!draft.clients) return;
								const before = draft.clients.length;
								draft.clients = draft.clients.filter((c) => c.config.client_id !== id);
								if (draft.clients.length < before) {
									draft.count = Math.max(0, (draft.count || 0) - 1);
									draft.total_count = Math.max(0, (draft.total_count || 0) - 1);
								}
							}),
						);
					}
				} catch {}
			},
		}),

		// Reconnect MCP client
		reconnectMCPClient: builder.mutation<any, string>({
			query: (id) => ({
				url: `/mcp/client/${id}/reconnect`,
				method: "POST",
			}),
			invalidatesTags: ["MCPClients"],
		}),

		// Re-discover an MCP client's tools from its upstream server now, rather
		// than waiting out the tool sync interval (10 minutes by default). Applies
		// to every client type, including the per-call ones Reconnect cannot act on.
		refreshMCPClientTools: builder.mutation<{ status: string; message: string; tool_count: number }, string>({
			query: (id) => ({
				url: `/mcp/client/${id}/refresh-tools`,
				method: "POST",
			}),
			invalidatesTags: ["MCPClients"],
		}),

		// Get OAuth config status (for polling). Pass flowId for a reauthorize
		// flow: the config's own status never leaves "authorized" once a client
		// has been verified, so only the flow row can say whether this consent
		// has actually completed.
		getOAuthConfigStatus: builder.query<OAuthStatusResponse, string | { oauthConfigId: string; flowId?: string }>({
			query: (arg) => {
				const { oauthConfigId, flowId } = typeof arg === "string" ? { oauthConfigId: arg, flowId: undefined } : arg;
				return {
					url: `/oauth/config/${oauthConfigId}/status`,
					...(flowId && { params: { flow_id: flowId } }),
				};
			},
			providesTags: (result, error, arg) => [{ type: "OAuth2Config", id: typeof arg === "string" ? arg : arg.oauthConfigId }],
		}),

		// Complete OAuth flow for MCP client
		completeOAuthFlow: builder.mutation<{ status: string; message: string }, string>({
			query: (oauthConfigId) => ({
				url: `/mcp/client/${oauthConfigId}/complete-oauth`,
				method: "POST",
			}),
			invalidatesTags: ["MCPClients"],
		}),

		// Initiate verification for a pending_verification MCP client (config.json bootstrap).
		// Returns authorize_url + oauth_config_id; the caller drives the same
		// OAuth2Authorizer dialog the UI Create flow uses.
		initiateMCPClientVerification: builder.mutation<InitiateMCPClientVerificationResponse, string>({
			query: (mcpClientId) => ({
				url: `/mcp/client/${mcpClientId}/initiate-verification`,
				method: "POST",
			}),
		}),

		// Redo the OAuth consent dance for an already-authorized shared
		// (auth_type 'oauth') MCP client sitting in needs_reauth — without
		// delete-and-recreate. Same response shape as initiateMCPClientVerification;
		// the caller drives the same OAuth2Authorizer dialog.
		reauthorizeMCPClient: builder.mutation<InitiateMCPClientVerificationResponse, string>({
			query: (mcpClientId) => ({
				url: `/mcp/client/${mcpClientId}/reauthorize`,
				method: "POST",
			}),
		}),

		// reauthorizeMCPClient's counterpart for a provider that no longer
		// recognises the client_id it issued through dynamic registration:
		// registers a replacement client, then runs the same consent flow
		// against it. Separate endpoint rather than a flag, because it
		// invalidates every token bound to the config — on a per_user_oauth
		// server, every end user's — and that is not something to hide in a
		// request body. Same response shape, so the caller drives the same
		// OAuth2Authorizer dialog.
		reregisterMCPClient: builder.mutation<InitiateMCPClientVerificationResponse, string>({
			query: (mcpClientId) => ({
				url: `/mcp/client/${mcpClientId}/reregister`,
				method: "POST",
			}),
			invalidatesTags: ["MCPClients"],
		}),

		// Verify a pending_verification per_user_headers MCP client by submitting
		// admin sample header values. Backend runs verify + discover synchronously,
		// persists DiscoveredTools, and reconnects.
		verifyMCPClientHeaders: builder.mutation<
			{ status: string; message: string; tools_count: number },
			{ id: string; userHeaders: Record<string, string> }
		>({
			query: ({ id, userHeaders }) => ({
				url: `/mcp/client/${id}/verify-headers`,
				method: "POST",
				body: { user_headers: userHeaders },
			}),
			invalidatesTags: ["MCPClients"],
		}),

		// Verify a token_exchange MCP client (pending_verification bootstrap, or
		// needs_reauth repair). No body: the backend exchanges the signed-in
		// admin's own identity-provider token, verifies upstream, discovers
		// tools, and retains the admin discovery credential.
		verifyMCPClientExchange: builder.mutation<{ status: string; message: string; tools_count: number }, string>({
			query: (mcpClientId) => ({
				url: `/mcp/client/${mcpClientId}/verify-exchange`,
				method: "POST",
			}),
			invalidatesTags: ["MCPClients"],
		}),
	}),
});

export const {
	useGetMCPClientsQuery,
	useGetMCPLibraryQuery,
	useGetMCPLibraryFilterDataQuery,
	useForceSyncMCPLibraryMutation,
	useCreateMCPLibraryEntryMutation,
	useDeleteMCPLibraryEntryMutation,
	useCreateMCPClientMutation,
	usePreviewOpenAPISpecMutation,
	useLazyGetMCPClientOpenAPISpecQuery,
	useUpdateMCPClientMutation,
	useDeleteMCPClientMutation,
	useReconnectMCPClientMutation,
	useRefreshMCPClientToolsMutation,
	useLazyGetMCPClientsQuery,
	useLazyGetOAuthConfigStatusQuery,
	useCompleteOAuthFlowMutation,
	useInitiateMCPClientVerificationMutation,
	useReauthorizeMCPClientMutation,
	useReregisterMCPClientMutation,
	useVerifyMCPClientHeadersMutation,
	useVerifyMCPClientExchangeMutation,
} = mcpApi;