"use client";

import { useSyncExternalStore } from "react";
import { getLocalTimezone, getPreferredTimezone, getSupportedTimezones, setPreferredTimezone, subscribeTimezone } from "../timezones";

export { getSupportedTimezones };

/**
 * Hook that persists the user's preferred timezone in localStorage.
 *
 * Returns a `[timezone, setTimezone]` tuple. Defaults to the browser's
 * local timezone. Invalid stored values are silently replaced with the default.
 * Every caller shares one value, so a change in one picker reaches every page
 * that puts the zone in its query arguments.
 */
export function useTimezonePreference(): [string, (tz: string) => void] {
	const timezone = useSyncExternalStore(subscribeTimezone, getPreferredTimezone, getLocalTimezone);
	return [timezone, setPreferredTimezone];
}
