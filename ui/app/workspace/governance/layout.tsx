import { createFileRoute, Outlet, useChildMatches } from "@tanstack/react-router";
import { NoPermissionView } from "@/components/noPermissionView";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import UsageSyncGovernanceLock from "@enterprise/components/cluster/usageSyncGovernanceLock";
import GovernancePage from "./page";

function RouteComponent() {
	const hasVirtualKeysAccess = useRbac(RbacResource.VirtualKeys, RbacOperation.View);
	const hasTeamsAccess = useRbac(RbacResource.Teams, RbacOperation.View);
	const hasUsersAccess = useRbac(RbacResource.Users, RbacOperation.View);
	const hasCustomersAccess = useRbac(RbacResource.Customers, RbacOperation.View);
	const hasBusinessUnitsAccess = useRbac(RbacResource.BusinessUnits, RbacOperation.View);
	const hasEntitiesAccess = useRbac(RbacResource.Entities, RbacOperation.View);
	const hasEntityTypesAccess = useRbac(RbacResource.EntityTypes, RbacOperation.View);
	const hasRbacAccess = useRbac(RbacResource.RBAC, RbacOperation.View);
	const hasAccessProfilesAccess = useRbac(RbacResource.AccessProfiles, RbacOperation.View);

	const hasAnyGovernanceAccess =
		hasVirtualKeysAccess ||
		hasTeamsAccess ||
		hasUsersAccess ||
		hasCustomersAccess ||
		hasBusinessUnitsAccess ||
		hasEntitiesAccess ||
		hasEntityTypesAccess ||
		hasRbacAccess ||
		hasAccessProfilesAccess;

	const childMatches = useChildMatches();
	if (!hasAnyGovernanceAccess) {
		return <NoPermissionView entity="governance" />;
	}
	// The enterprise build locks these pages while a usage sync runs; the open-source one renders them as they are.
	return <UsageSyncGovernanceLock>{childMatches.length === 0 ? <GovernancePage /> : <Outlet />}</UsageSyncGovernanceLock>;
}

export const Route = createFileRoute("/workspace/governance")({
	component: RouteComponent,
});