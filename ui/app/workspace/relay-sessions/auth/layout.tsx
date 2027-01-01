import TempTokenScope from "@/components/tempTokenScope";
import { createFileRoute } from "@tanstack/react-router";
import RelaySessionsAuthPage from "./page";

// The relay sign-in and header submission page opens from a relay_auth_required link, often in a
// browser with no dashboard session: tempTokenScoped skips the dashboard chrome, and TempTokenScope
// sends the link's #t= token on the page's API calls.
function RouteComponent() {
	return (
		<TempTokenScope name="relay_auth">
			<RelaySessionsAuthPage />
		</TempTokenScope>
	);
}

export const Route = createFileRoute("/workspace/relay-sessions/auth")({
	staticData: { tempTokenScoped: true },
	component: RouteComponent,
});