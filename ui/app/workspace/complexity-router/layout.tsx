import { createFileRoute, redirect } from "@tanstack/react-router";

// The Complexity Router became classifier model routers. Redirect the old path
// so existing links and bookmarks land on the routers.
export const Route = createFileRoute("/workspace/complexity-router")({
	beforeLoad: () => {
		throw redirect({ to: "/workspace/model-routers", replace: true });
	},
});