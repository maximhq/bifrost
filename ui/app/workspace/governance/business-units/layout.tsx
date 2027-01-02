import { createFileRoute, redirect } from "@tanstack/react-router";

// The old per-kind route; the list now lives under the generic entity route.
export const Route = createFileRoute("/workspace/governance/business-units")({
	beforeLoad: ({ search }) => {
		const { selected_bu: record, search: query, sort_by, order } = search as Record<string, unknown>;
		throw redirect({
			to: "/workspace/governance/entities/$slug",
			params: { slug: "business_unit" },
			search: {
				...(typeof record === "string" && record ? { record } : {}),
				...(query ? { search: query } : {}),
				...(sort_by ? { sort_by, order } : {}),
			},
			replace: true,
		});
	},
});