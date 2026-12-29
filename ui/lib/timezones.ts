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

// Charts ask for the zone several times per bucket, and each answer needs a new formatter, which is slow to build.
// The answer is kept only until the current script has run: the operating system's zone can change while the page is open.
let localTimezone: string | null = null;

/** Returns the browser's local IANA timezone (e.g. "America/New_York"). */
export function getLocalTimezone(): string {
	if (localTimezone === null) {
		localTimezone = Intl.DateTimeFormat().resolvedOptions().timeZone;
		queueMicrotask(() => {
			localTimezone = null;
		});
	}
	return localTimezone;
}

// The name Intl resolves each stored zone to, or null for one it does not know.
const resolvedTimezones = new Map<string, string | null>();

function resolveTimezone(name: string): string | null {
	let resolved = resolvedTimezones.get(name);
	if (resolved === undefined) {
		try {
			resolved = new Intl.DateTimeFormat(undefined, { timeZone: name }).resolvedOptions().timeZone;
		} catch {
			resolved = null;
		}
		resolvedTimezones.set(name, resolved);
	}
	return resolved;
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
	return (stored && resolveTimezone(stored)) || getLocalTimezone();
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