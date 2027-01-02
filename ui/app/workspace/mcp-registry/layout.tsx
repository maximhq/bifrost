import { createFileRoute, Outlet, useChildMatches } from "@tanstack/react-router";
import { NoPermissionView } from "@/components/noPermissionView";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import MCPServersPage from "./page";

function RouteComponent() {
	const hasMCPGatewayAccess = useRbac(RbacResource.MCPGateway, RbacOperation.View);
	const childMatches = useChildMatches();
	// A publicShell child (the OAuth callback landing) is shown to a visitor with no session, so no permissions.
	if (childMatches.some((m) => (m.staticData as { publicShell?: boolean } | undefined)?.publicShell === true)) {
		return <Outlet />;
	}
	if (!hasMCPGatewayAccess) {
		return <NoPermissionView entity="MCP gateway configuration" />;
	}
	return childMatches.length === 0 ? <MCPServersPage /> : <Outlet />;
}

export const Route = createFileRoute("/workspace/mcp-registry")({
	component: RouteComponent,
});