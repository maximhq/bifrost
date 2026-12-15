import type {
	AgentConnectionFilters,
	AgentPushConfigFilters,
	AgentSignInStartResponse,
	GetAgentConnectionsResponse,
	AgentPushConfigView,
	AgentRegistrationView,
	CreateAgentRequest,
	GetAgentPushConfigsResponse,
	GetAgentsResponse,
	InspectAgentCardRequest,
	InspectAgentCardResponse,
	UpdateAgentRequest,
} from "@/lib/types/agents";
import { baseApi } from "./baseApi";

export const agentsApi = baseApi.injectEndpoints({
	endpoints: (builder) => ({
		getAgentPushConfigs: builder.query<GetAgentPushConfigsResponse, AgentPushConfigFilters>({
			query: ({ agent_names, ...params }) => ({
				url: "/agents/push-configs",
				params: { ...params, agent_names: agent_names?.join(",") },
			}),
			providesTags: ["Agents"],
		}),

		deleteAgentPushConfig: builder.mutation<void, Pick<AgentPushConfigView, "agent_name" | "task_id" | "config_id">>({
			query: ({ agent_name, task_id, config_id }) => ({
				url: `/agents/push-configs/${encodeURIComponent(agent_name)}/${encodeURIComponent(task_id)}/${encodeURIComponent(config_id)}`,
				method: "DELETE",
			}),
			invalidatesTags: ["Agents"],
		}),

		getAgentConnections: builder.query<GetAgentConnectionsResponse, AgentConnectionFilters>({
			query: ({ agent, auth_mode, status, user_id, ...params }) => ({
				url: "/agents/connections",
				params: {
					...params,
					agent: agent?.join(","),
					auth_mode: auth_mode?.join(","),
					status: status?.join(","),
					user_id: user_id?.join(","),
				},
			}),
			providesTags: ["AgentConnections"],
		}),

		connectAgent: builder.mutation<AgentSignInStartResponse, { agent_name: string; origin?: string }>({
			query: (body) => ({ url: "/agents/connections/connect", method: "POST", body }),
			invalidatesTags: ["AgentConnections"],
		}),

		reauthAgentConnection: builder.mutation<AgentSignInStartResponse, string>({
			query: (id) => ({ url: `/agents/connections/${encodeURIComponent(id)}/reauth`, method: "POST" }),
			invalidatesTags: ["AgentConnections"],
		}),

		revokeAgentConnection: builder.mutation<void, string>({
			query: (id) => ({ url: `/agents/connections/${encodeURIComponent(id)}`, method: "DELETE" }),
			invalidatesTags: ["AgentConnections"],
		}),

		reregisterAgentOAuthClient: builder.mutation<void, string>({
			query: (name) => ({ url: `/agents/${encodeURIComponent(name)}/oauth/reregister`, method: "POST" }),
			invalidatesTags: ["AgentConnections"],
		}),

		getAgents: builder.query<GetAgentsResponse, void>({
			query: () => ({ url: "/agents" }),
			providesTags: ["Agents"],
		}),

		// A saved agent refetches through its own route, which restores its masked credentials.
		inspectAgentCard: builder.mutation<InspectAgentCardResponse, { name?: string; data: InspectAgentCardRequest }>({
			query: ({ name, data }) => ({
				url: name ? `/agents/${encodeURIComponent(name)}/inspect` : "/agents/inspect",
				method: "POST",
				body: data,
			}),
		}),
		createAgent: builder.mutation<AgentRegistrationView, CreateAgentRequest>({
			query: (body) => ({ url: "/agents", method: "POST", body }),
			invalidatesTags: ["Agents"],
		}),

		updateAgent: builder.mutation<AgentRegistrationView, { name: string; data: UpdateAgentRequest }>({
			query: ({ name, data }) => ({ url: `/agents/${encodeURIComponent(name)}`, method: "PUT", body: data }),
			// A registration write can end its callers' sign-ins and connections.
			invalidatesTags: (_result, _error, { name }) => ["Agents", { type: "Agents", id: name }, "AgentConnections"],
		}),

		deleteAgent: builder.mutation<void, string>({
			query: (name) => ({ url: `/agents/${encodeURIComponent(name)}`, method: "DELETE" }),
			invalidatesTags: ["Agents", "AgentConnections"],
		}),
	}),
});

export const {
	useGetAgentPushConfigsQuery,
	useDeleteAgentPushConfigMutation,
	useGetAgentsQuery,
	useInspectAgentCardMutation,
	useCreateAgentMutation,
	useUpdateAgentMutation,
	useDeleteAgentMutation,
	useGetAgentConnectionsQuery,
	useConnectAgentMutation,
	useReauthAgentConnectionMutation,
	useRevokeAgentConnectionMutation,
	useReregisterAgentOAuthClientMutation,
} = agentsApi;