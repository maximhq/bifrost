import { NoPermissionView } from "@/components/noPermissionView";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { createFileRoute, Outlet, useChildMatches } from "@tanstack/react-router";
import ModelRoutersPage from "./page";

// The router APIs are gated on the Routers permission, so the page and its
// routing tree (a child route) are too.
function RouteComponent() {
	const hasAccess = useRbac(RbacResource.Routers, RbacOperation.View);
	const childMatches = useChildMatches();
	if (!hasAccess) {
		return <NoPermissionView entity="model routers" />;
	}
	return childMatches.length === 0 ? <ModelRoutersPage /> : <Outlet />;
}

export const Route = createFileRoute("/workspace/model-routers")({
	component: RouteComponent,
});