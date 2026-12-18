import type {
	AgentPushConfigFilters,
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
			query: ({ agent_ids, ...params }) => ({
				url: "/agents/push-configs",
				params: { ...params, agent_ids: agent_ids?.join(",") },
			}),
			providesTags: ["Agents"],
		}),

		deleteAgentPushConfig: builder.mutation<void, Pick<AgentPushConfigView, "agent_id" | "task_id" | "config_id">>({
			query: ({ agent_id, task_id, config_id }) => ({
				url: `/agents/push-configs/${encodeURIComponent(agent_id)}/${encodeURIComponent(task_id)}/${encodeURIComponent(config_id)}`,
				method: "DELETE",
			}),
			invalidatesTags: ["Agents"],
		}),

		getAgents: builder.query<GetAgentsResponse, void>({
			query: () => ({ url: "/agents" }),
			providesTags: (result) => ["Agents", ...(result?.agents ?? []).map((agent) => ({ type: "Agents" as const, id: agent.id }))],
		}),

		// Agents are inspected, updated and deleted by ID; the name is only the gateway path segment.
		// A saved agent refetches through its own route, which restores its masked credentials.
		inspectAgentCard: builder.mutation<InspectAgentCardResponse, { id?: string; data: InspectAgentCardRequest }>({
			query: ({ id, data }) => ({
				url: id ? `/agents/${encodeURIComponent(id)}/inspect` : "/agents/inspect",
				method: "POST",
				body: data,
			}),
		}),
		createAgent: builder.mutation<AgentRegistrationView, CreateAgentRequest>({
			query: (body) => ({ url: "/agents", method: "POST", body }),
			invalidatesTags: ["Agents"],
		}),

		// A name in data that differs from the stored one renames the agent; the ID stays.
		updateAgent: builder.mutation<AgentRegistrationView, { id: string; data: UpdateAgentRequest }>({
			query: ({ id, data }) => ({ url: `/agents/${encodeURIComponent(id)}`, method: "PUT", body: data }),
			invalidatesTags: (_result, _error, { id }) => ["Agents", { type: "Agents", id }],
		}),

		deleteAgent: builder.mutation<void, string>({
			query: (id) => ({ url: `/agents/${encodeURIComponent(id)}`, method: "DELETE" }),
			// Deleting an agent cascades its virtual key grants.
			invalidatesTags: ["Agents", "VirtualKeys"],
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
} = agentsApi;