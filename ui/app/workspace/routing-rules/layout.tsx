import { createFileRoute, redirect } from "@tanstack/react-router";

// Sends old links to the Routers page, and old tree links to the routing tree.
export const Route = createFileRoute("/workspace/routing-rules")({
	beforeLoad: ({ location }) => {
		const tree = location.pathname.replace(/\/+$/, "").endsWith("/tree");
		throw redirect({ to: tree ? "/workspace/model-routers/tree" : "/workspace/model-routers", replace: true });
	},
});