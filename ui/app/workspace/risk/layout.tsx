import { NoPermissionView } from "@/components/noPermissionView";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { createFileRoute, Outlet, redirect } from "@tanstack/react-router";

function RouteComponent() {
	const hasRiskAccess = useRbac(RbacResource.RiskProfiles, RbacOperation.View);
	if (!hasRiskAccess) {
		return <NoPermissionView entity="risk profiles" />;
	}
	return <Outlet />;
}

export const Route = createFileRoute("/workspace/risk")({
	beforeLoad: ({ location }) => {
		if (location.pathname === "/workspace/risk" || location.pathname === "/workspace/risk/") {
			throw redirect({ to: "/workspace/risk/overview", replace: true });
		}
	},
	component: RouteComponent,
});