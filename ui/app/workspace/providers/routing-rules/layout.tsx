import { createFileRoute, redirect } from "@tanstack/react-router";

// Routing rules became model routers; see ../../routing-rules/layout.tsx.
export const Route = createFileRoute("/workspace/providers/routing-rules")({
	beforeLoad: () => {
		throw redirect({ to: "/workspace/model-routers", replace: true });
	},
});