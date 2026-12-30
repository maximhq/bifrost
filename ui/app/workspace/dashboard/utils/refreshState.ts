export interface RefreshQueries {
	/** A dashboard query is pending. */
	dashboardPending: boolean;
	/** Any query at all is pending. */
	anyPending: boolean;
	/** A dashboard query has gone pending since Refresh was clicked. */
	sawDashboardPending: boolean;
}

/**
 * Whether the Refresh spinner should keep spinning. RTK Query holds a tag invalidation while any
 * request is pending, so until a dashboard refetch has started, any pending query may be holding
 * it back. Once one has started, only the dashboard's own queries count, so unrelated polling
 * cannot keep the spinner going.
 */
export function refreshStillRunning({ dashboardPending, anyPending, sawDashboardPending }: RefreshQueries): boolean {
	return dashboardPending || (!sawDashboardPending && anyPending);
}