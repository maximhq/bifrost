import { createFileRoute, redirect } from "@tanstack/react-router";

// The old per-kind route; the list now lives under the generic entity route.
export const Route = createFileRoute("/workspace/governance/business-units")({
	beforeLoad: ({ search }) => {
		const record = (search as Record<string, unknown>).selected_bu;
		throw redirect({
			to: "/workspace/governance/entities/$slug",
			params: { slug: "business_unit" },
			search: typeof record === "string" && record ? { record } : {},
			replace: true,
		});
	},
});