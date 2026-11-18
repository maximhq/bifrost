import { createFileRoute, Outlet, useChildMatches } from "@tanstack/react-router";
import { NoPermissionView } from "@/components/noPermissionView";
import { useEntityRbac } from "@/hooks/useEntityRbac";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import GovernancePage from "./page";

function RouteComponent() {
	const hasVirtualKeysAccess = useRbac(RbacResource.VirtualKeys, RbacOperation.View);
	const hasUsersAccess = useRbac(RbacResource.Users, RbacOperation.View);
	const { allowsAny: hasEntitiesAccess } = useEntityRbac(RbacOperation.View);
	const hasOrgUnitsAccess = useRbac(RbacResource.OrgUnits, RbacOperation.View);
	const hasEntityTypesAccess = useRbac(RbacResource.EntityTypes, RbacOperation.View);
	const hasRbacAccess = useRbac(RbacResource.RBAC, RbacOperation.View);
	const hasAccessProfilesAccess = useRbac(RbacResource.AccessProfiles, RbacOperation.View);

	const hasAnyGovernanceAccess =
		hasVirtualKeysAccess ||
		hasUsersAccess ||
		hasEntitiesAccess ||
		hasOrgUnitsAccess ||
		hasEntityTypesAccess ||
		hasRbacAccess ||
		hasAccessProfilesAccess;

	const childMatches = useChildMatches();
	if (!hasAnyGovernanceAccess) {
		return <NoPermissionView entity="governance" />;
	}
	return childMatches.length === 0 ? <GovernancePage /> : <Outlet />;
}

export const Route = createFileRoute("/workspace/governance")({
	component: RouteComponent,
});