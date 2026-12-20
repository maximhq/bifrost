import { createFileRoute, Outlet, useChildMatches } from "@tanstack/react-router";
import RelaySessionsPage from "./page";

// Any signed-in dashboard user may open the relay credentials list: the API shows a caller their
// own rows, and everyone's only to a caller allowed to see others'. Yields to the /auth child route.
function RouteComponent() {
	const childMatches = useChildMatches();
	return childMatches.length === 0 ? <RelaySessionsPage /> : <Outlet />;
}

export const Route = createFileRoute("/workspace/relay-sessions")({
	component: RouteComponent,
});