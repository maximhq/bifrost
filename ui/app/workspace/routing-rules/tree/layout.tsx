import { createFileRoute, redirect } from "@tanstack/react-router";

// The routing tree moved under model routers; see ../layout.tsx.
export const Route = createFileRoute("/workspace/routing-rules/tree")({
	beforeLoad: () => {
		throw redirect({ to: "/workspace/model-routers/tree", replace: true });
	},
});