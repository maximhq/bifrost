import { createFileRoute, redirect } from "@tanstack/react-router";

// Routing rules became model routers. Redirect the old path, and its tree, so
// existing links and bookmarks land on the routers that replaced them.
export const Route = createFileRoute("/workspace/routing-rules")({
	beforeLoad: ({ location }) => {
		const tree = location.pathname.replace(/\/+$/, "").endsWith("/tree");
		throw redirect({ to: tree ? "/workspace/model-routers/tree" : "/workspace/model-routers", replace: true });
	},
});