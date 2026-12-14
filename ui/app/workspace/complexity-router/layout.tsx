import { createFileRoute, redirect } from "@tanstack/react-router";

// Sends old links to the Routers page.
export const Route = createFileRoute("/workspace/complexity-router")({
	beforeLoad: () => {
		throw redirect({ to: "/workspace/model-routers", replace: true });
	},
});