import { createFileRoute, redirect } from "@tanstack/react-router";

// Sends old tree links to the routing tree on the Routers page.
export const Route = createFileRoute("/workspace/routing-rules/tree")({
	beforeLoad: () => {
		throw redirect({ to: "/workspace/model-routers/tree", replace: true });
	},
});