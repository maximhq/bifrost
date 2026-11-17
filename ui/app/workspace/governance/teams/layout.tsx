import { createFileRoute, redirect } from "@tanstack/react-router";

// The old per-kind route; the list now lives under the generic entity route.
export const Route = createFileRoute("/workspace/governance/teams")({
	beforeLoad: ({ search }) => {
		const record = (search as Record<string, unknown>).team;
		throw redirect({
			to: "/workspace/governance/entities/$slug",
			params: { slug: "team" },
			search: typeof record === "string" && record ? { record } : {},
			replace: true,
		});
	},
});