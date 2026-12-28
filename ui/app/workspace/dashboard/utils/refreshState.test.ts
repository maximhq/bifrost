import { describe, expect, it } from "vitest";
import { refreshStillRunning } from "./refreshState";

describe("refreshStillRunning", () => {
	it("keeps spinning while another query holds back the invalidation, before any dashboard refetch starts", () => {
		// RTK Query delays tag invalidation while any request is pending, so the dashboard refetches
		// have not started yet.
		expect(refreshStillRunning({ dashboardPending: false, anyPending: true, sawDashboardPending: false })).toBe(true);
	});

	it("keeps spinning while a dashboard refetch runs", () => {
		expect(refreshStillRunning({ dashboardPending: true, anyPending: true, sawDashboardPending: true })).toBe(true);
	});

	it("stops once the dashboard refetches settle, whatever unrelated polling is still pending", () => {
		expect(refreshStillRunning({ dashboardPending: false, anyPending: true, sawDashboardPending: true })).toBe(false);
	});

	it("stops when nothing is pending and nothing was refetched", () => {
		expect(refreshStillRunning({ dashboardPending: false, anyPending: false, sawDashboardPending: false })).toBe(false);
	});
});