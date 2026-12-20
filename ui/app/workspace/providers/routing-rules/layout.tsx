import { createFileRoute, redirect } from "@tanstack/react-router";

// Sends old links to the Routers page.
export const Route = createFileRoute("/workspace/providers/routing-rules")({
	beforeLoad: () => {
		throw redirect({ to: "/workspace/model-routers", replace: true });
	},
});