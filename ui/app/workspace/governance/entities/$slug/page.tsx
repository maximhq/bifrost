import { EntityListView } from "@/app/workspace/governance/views/entityListView";
import { IS_ENTERPRISE } from "@/lib/constants/config";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { useLocation, useNavigate, useParams } from "@tanstack/react-router";
import { useEffect, useState } from "react";

/** The org chart's params for a record list's: the same type, record, search and sort. */
function orgChartSearch(slug: string, { record, action, search, sort_by, order }: Record<string, unknown>) {
	return {
		list: slug,
		...(record ? { record: `${slug}:${record}` } : {}),
		...(action ? { action } : {}),
		...(search ? { q: search } : {}),
		...(sort_by ? { sort_by, order } : {}),
	};
}

/** The records of one type. Enterprise shows every type on the org chart, which needs a wide screen and its own permission; anyone without those gets the list. */
export default function GovernanceEntitiesPage() {
	const { slug } = useParams({ from: "/workspace/governance/entities/$slug" });
	// Read before the first render, since the redirect below cannot be taken back.
	const [isMobile] = useState(() => window.matchMedia("(max-width: 767px)").matches);
	// The address already holds the chart's params while the redirect is under way, so they are built once.
	const { search } = useLocation();
	const [chartSearch] = useState(() => orgChartSearch(slug, search as Record<string, unknown>));
	const canViewOrgChart = useRbac(RbacResource.OrgUnits, RbacOperation.View);
	const opensOnChart = IS_ENTERPRISE && canViewOrgChart && !isMobile;
	const navigate = useNavigate();
	// An effect rather than <Navigate>, which navigates again on every render while the redirect is under way.
	useEffect(() => {
		if (opensOnChart) navigate({ to: "/workspace/governance/org-chart", search: chartSearch, replace: true });
	}, [opensOnChart, chartSearch, navigate]);
	if (opensOnChart) return null;
	return (
		<div
			className="no-padding-parent mx-auto flex h-[calc(var(--app-content-viewport)_-_var(--app-bottom-padding))] w-full flex-col p-4"
			data-testid={`entities-view-${slug}`}
		>
			{/* Keyed by type so switching types starts from a clean list. */}
			<EntityListView key={slug} entityType={slug} />
		</div>
	);
}