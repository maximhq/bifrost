import { createFileRoute, redirect } from "@tanstack/react-router";

// The old per-kind route; the list now lives under the generic entity route.
export const Route = createFileRoute("/workspace/governance/customers")({
	beforeLoad: ({ search }) => {
		const record = (search as Record<string, unknown>).customer;
		throw redirect({
			to: "/workspace/governance/entities/$slug",
			params: { slug: "customer" },
			search: typeof record === "string" && record ? { record } : {},
			replace: true,
		});
	},
});