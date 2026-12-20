// RTK Query endpoints for per-user relay credentials (/api/relay-sessions): the credentials list,
// connect and revoke, and the relay sign-in and header submission pages.

import {
	RelayHeadersFlowDetail,
	RelayHeadersSubmitResponse,
	RelayOAuthFlowDetail,
	RelaySessionConnectRequest,
	RelaySessionConnectResponse,
	RelaySessionsListResponse,
	RelaySessionsQueryParams,
} from "@/lib/types/relaySessions";
import { baseApi } from "./baseApi";

// buildRelaySessionsListParams shapes the filters for the URL: lists are csv-joined and sorted so one
// filter set always makes one cache key, and empty values are dropped.
function buildRelaySessionsListParams(params?: RelaySessionsQueryParams) {
	if (!params) return {};
	const out: Record<string, string | number> = {};
	if (params.q) out.q = params.q;
	if (params.relay_name?.length) out.relay_name = [...params.relay_name].sort().join(",");
	if (params.kind?.length) out.kind = [...params.kind].sort().join(",");
	if (params.status?.length) out.status = [...params.status].sort().join(",");
	if (params.auth_mode?.length) out.auth_mode = [...params.auth_mode].sort().join(",");
	if (params.user_id?.length) out.user_id = [...params.user_id].sort().join(",");
	if (params.limit !== undefined) out.limit = params.limit;
	if (params.offset !== undefined) out.offset = params.offset;
	return out;
}

export const relaySessionsApi = baseApi.injectEndpoints({
	endpoints: (builder) => ({
		// The relay credentials and pending sign-ins the requester may see.
		getRelaySessions: builder.query<RelaySessionsListResponse, RelaySessionsQueryParams | void>({
			query: (params) => ({ url: "/relay-sessions", params: buildRelaySessionsListParams(params ?? undefined) }),
			providesTags: ["RelaySessions"],
		}),

		// Starts the user's own sign-in or header submission for a relay they may call. The list
		// changes once it completes, which a later list query picks up.
		connectRelaySession: builder.mutation<RelaySessionConnectResponse, RelaySessionConnectRequest>({
			query: (body) => ({ url: "/relay-sessions/connect", method: "POST", body }),
		}),

		// Deletes a relay credential or pending sign-in.
		revokeRelaySession: builder.mutation<void, string>({
			query: (rowId) => ({ url: `/relay-sessions/${rowId}`, method: "DELETE" }),
			invalidatesTags: ["RelaySessions"],
		}),

		// A pending relay sign-in, for the sign-in page.
		getRelayOAuthFlow: builder.query<RelayOAuthFlowDetail, string>({
			query: (flowId) => ({ url: `/relay-sessions/oauth-flows/${flowId}` }),
			providesTags: (_result, _err, id) => [{ type: "RelaySessions", id }],
		}),

		// The provider authorize URL of a pending relay sign-in; a mutation so a click triggers it.
		startRelayOAuthFlow: builder.mutation<{ authorize_url: string }, string>({
			query: (flowId) => ({ url: `/relay-sessions/oauth-flows/${flowId}/start`, method: "GET" }),
		}),

		// A pending relay header submission, with the header names the relay declares.
		getRelayHeadersFlow: builder.query<RelayHeadersFlowDetail, string>({
			query: (flowId) => ({ url: `/relay-sessions/header-flows/${flowId}` }),
			providesTags: (_result, _err, id) => [{ type: "RelaySessions", id }],
		}),

		// Stores the submitted header values for a relay and consumes the submission.
		submitRelayHeadersFlow: builder.mutation<RelayHeadersSubmitResponse, { flowId: string; headers: Record<string, string> }>({
			query: ({ flowId, headers }) => ({ url: `/relay-sessions/header-flows/${flowId}`, method: "PUT", body: { headers } }),
			invalidatesTags: ["RelaySessions"],
		}),
	}),
});

export const {
	useGetRelaySessionsQuery,
	useConnectRelaySessionMutation,
	useRevokeRelaySessionMutation,
	useGetRelayOAuthFlowQuery,
	useStartRelayOAuthFlowMutation,
	useGetRelayHeadersFlowQuery,
	useSubmitRelayHeadersFlowMutation,
} = relaySessionsApi;