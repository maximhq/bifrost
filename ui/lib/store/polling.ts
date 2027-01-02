/** Polling options for a query. */
export function pollWhileVisible(pollingInterval: number) {
	return { pollingInterval, skipPollingIfUnfocused: true, refetchOnFocus: pollingInterval > 0 } as const;
}