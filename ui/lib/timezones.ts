export const FALLBACK_TIMEZONES = [
	"UTC",
	"America/New_York",
	"America/Chicago",
	"America/Denver",
	"America/Los_Angeles",
	"America/Anchorage",
	"Pacific/Honolulu",
	"Europe/London",
	"Europe/Paris",
	"Europe/Berlin",
	"Asia/Tokyo",
	"Asia/Shanghai",
	"Asia/Kolkata",
	"Asia/Dubai",
	"Australia/Sydney",
	"Pacific/Auckland",
];

/** Returns the full list of IANA timezone identifiers, or a curated fallback. */
export function getSupportedTimezones(): string[] {
	try {
		if (typeof Intl.supportedValuesOf === "function") {
			return Intl.supportedValuesOf("timeZone");
		}
	} catch {
		// Fallback for older runtimes
	}
	return FALLBACK_TIMEZONES;
}
export const TIMEZONE_STORAGE_KEY = "bifrost.timezone";

/** Returns the browser's local IANA timezone (e.g. "America/New_York"). */
export function getLocalTimezone(): string {
	return Intl.DateTimeFormat().resolvedOptions().timeZone;
}

/**
 * Returns the timezone the user picked in a date picker (persisted by
 * useTimezonePreference), or the browser's local zone when none is stored or
 * the stored value is not a known zone.
 *
 * Validity is checked with Intl rather than against getSupportedTimezones():
 * that list spells some zones by their legacy name (Asia/Calcutta) and omits
 * the current one (Asia/Kolkata), and the spelling can change across browser
 * updates. The name Intl resolves to is returned, which is the spelling the
 * picker's own option list uses.
 */
export function getPreferredTimezone(): string {
	const stored = readStoredTimezone();
	if (sessionTimezone && sessionTimezone.storedAtPick === stored) return sessionTimezone.zone;
	try {
		if (stored) return new Intl.DateTimeFormat(undefined, { timeZone: stored }).resolvedOptions().timeZone;
	} catch {
		// The stored value is not a timezone.
	}
	return getLocalTimezone();
}

function readStoredTimezone(): string | null {
	try {
		return localStorage.getItem(TIMEZONE_STORAGE_KEY);
	} catch {
		return null;
	}
}

const timezoneListeners = new Set<() => void>();
// The zone picked in this tab when localStorage refused it; it applies until storage changes.
let sessionTimezone: { zone: string; storedAtPick: string | null } | null = null;

/** Calls listener whenever the preferred timezone changes, in this tab or another. */
export function subscribeTimezone(listener: () => void): () => void {
	timezoneListeners.add(listener);
	const onStorage = (event: StorageEvent) => {
		// A null key is localStorage.clear() in another tab, which drops the stored zone too.
		if (event.key !== TIMEZONE_STORAGE_KEY && event.key !== null) return;
		// Another tab could write storage, so its zone replaces the one this tab kept in memory.
		sessionTimezone = null;
		listener();
	};
	window.addEventListener("storage", onStorage);
	return () => {
		timezoneListeners.delete(listener);
		window.removeEventListener("storage", onStorage);
	};
}

/** Stores the preferred timezone and tells every subscriber. */
export function setPreferredTimezone(tz: string): void {
	try {
		localStorage.setItem(TIMEZONE_STORAGE_KEY, tz);
		sessionTimezone = null;
	} catch {
		// localStorage unavailable: keep the zone for this tab only.
		sessionTimezone = { zone: tz, storedAtPick: readStoredTimezone() };
	}
	for (const listener of timezoneListeners) listener();
}
