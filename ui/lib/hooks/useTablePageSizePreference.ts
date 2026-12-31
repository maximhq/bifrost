"use client";

import { useCallback, useEffect, useState } from "react";

/** Default fixed page-size options offered in a table's page-size dropdown. */
export const DEFAULT_PAGE_SIZE_OPTIONS = [10, 25, 50, 100, 200] as const;

/** Default page size used when no preference is stored. */
export const DEFAULT_PAGE_SIZE = 25;

/**
 * Synchronously reads a persisted page size from localStorage, returning
 * `defaultPageSize` when unavailable or not in `allowedSizes`.
 */
export function readTablePageSizePreference(
	storageKey: string,
	defaultPageSize: number = DEFAULT_PAGE_SIZE,
	allowedSizes: readonly number[] = DEFAULT_PAGE_SIZE_OPTIONS,
): number {
	if (typeof window === "undefined") {
		return defaultPageSize;
	}
	try {
		const stored = localStorage.getItem(storageKey);
		if (stored) {
			const parsed = Number(stored);
			// Only accept a stored value that is one of the offered options —
			// never trust an arbitrary integer as the query limit.
			if (allowedSizes.some((size) => size === parsed)) {
				return parsed;
			}
		}
	} catch {
		// localStorage unavailable (e.g. privacy mode) — keep default.
	}
	return defaultPageSize;
}

/**
 * Persists a table's preferred page size in localStorage under `storageKey`.
 *
 * Reusable across any table — pass a unique key per table (e.g.
 * "bifrost.logs.pageSize", "bifrost.mcpLogs.pageSize"). Returns a
 * `[pageSize, setPageSize, hydrated]` tuple. The value is sent as the `limit`
 * query param on the list request.
 *
 * Reads localStorage synchronously in the initial state on the client so
 * tables immediately start with the user's saved page size instead of fetching
 * the default limit and refetching after mount.
 */
export function useTablePageSizePreference(
	storageKey: string,
	defaultPageSize: number = DEFAULT_PAGE_SIZE,
	allowedSizes: readonly number[] = DEFAULT_PAGE_SIZE_OPTIONS,
): [number, (value: number) => void, boolean] {
	const [pageSize, setPageSizeState] = useState<number>(() => readTablePageSizePreference(storageKey, defaultPageSize, allowedSizes));
	const [hydrated, setHydrated] = useState(() => typeof window !== "undefined");

	// Re-sync if storageKey or allowedSizes changes dynamically.
	useEffect(() => {
		setPageSizeState(readTablePageSizePreference(storageKey, defaultPageSize, allowedSizes));
		setHydrated(true);
	}, [storageKey, defaultPageSize, allowedSizes]);

	const setPageSize = useCallback(
		(value: number) => {
			setPageSizeState(value);
			try {
				localStorage.setItem(storageKey, String(value));
			} catch {
				// localStorage unavailable — preference won't persist.
			}
		},
		[storageKey],
	);

	return [pageSize, setPageSize, hydrated];
}