import { afterEach, beforeEach, describe, expect, onTestFinished, test, vi } from "vitest";
import { getLocalTimezone, getPreferredTimezone, setPreferredTimezone, subscribeTimezone, TIMEZONE_STORAGE_KEY } from "./timezones";

// The store every timezone reader shares: subscribers hear about a change exactly when
// getPreferredTimezone starts returning something else.
describe("preferred timezone store", () => {
	let storage: Map<string, string>;
	let storageListeners: Array<(event: { key: string | null }) => void>;
	let failWrites: boolean;

	beforeEach(() => {
		storage = new Map();
		storageListeners = [];
		failWrites = false;
		vi.stubGlobal("localStorage", {
			getItem: (key: string) => storage.get(key) ?? null,
			setItem: (key: string, value: string) => {
				if (failWrites) throw new Error("QuotaExceededError");
				storage.set(key, value);
			},
			removeItem: (key: string) => storage.delete(key),
			clear: () => storage.clear(),
		});
		vi.stubGlobal("window", {
			addEventListener: (_: string, fn: (event: { key: string | null }) => void) => storageListeners.push(fn),
			removeEventListener: (_: string, fn: (event: { key: string | null }) => void) => {
				storageListeners = storageListeners.filter((l) => l !== fn);
			},
		});
	});

	afterEach(() => {
		failWrites = false;
		setPreferredTimezone(getLocalTimezone());
		vi.unstubAllGlobals();
	});

	test("a picked zone reaches subscribers and readers", () => {
		const listener = vi.fn();
		const unsubscribe = subscribeTimezone(listener);
		setPreferredTimezone("Europe/Paris");
		expect(listener).toHaveBeenCalled();
		expect(getPreferredTimezone()).toBe("Europe/Paris");
		unsubscribe();
	});

	test("a zone that cannot be stored still applies for this session", () => {
		failWrites = true;
		const listener = vi.fn();
		const unsubscribe = subscribeTimezone(listener);
		setPreferredTimezone("America/New_York");
		expect(listener).toHaveBeenCalled();
		expect(getPreferredTimezone()).toBe("America/New_York");
		unsubscribe();
	});

	test("a zone another tab stores replaces one this tab could not store", () => {
		failWrites = true;
		setPreferredTimezone("America/New_York");
		failWrites = false;
		const listener = vi.fn();
		const unsubscribe = subscribeTimezone(listener);
		storage.set(TIMEZONE_STORAGE_KEY, "Europe/Paris");
		for (const fn of storageListeners) fn({ key: TIMEZONE_STORAGE_KEY });
		expect(listener).toHaveBeenCalledTimes(1);
		expect(getPreferredTimezone()).toBe("Europe/Paris");
		unsubscribe();
	});

	test("a zone another tab stores while nothing is subscribed replaces one this tab could not store", () => {
		failWrites = true;
		setPreferredTimezone("America/New_York");
		storage.set(TIMEZONE_STORAGE_KEY, "Europe/Paris");
		expect(getPreferredTimezone()).toBe("Europe/Paris");
	});

	test("another tab clearing storage notifies subscribers", () => {
		storage.set(TIMEZONE_STORAGE_KEY, "Europe/Paris");
		const listener = vi.fn();
		const unsubscribe = subscribeTimezone(listener);
		storage.clear();
		for (const fn of storageListeners) fn({ key: null });
		expect(listener).toHaveBeenCalledTimes(1);
		expect(getPreferredTimezone()).toBe(getLocalTimezone());
		unsubscribe();
	});

	test("unrelated storage keys are ignored", () => {
		const listener = vi.fn();
		const unsubscribe = subscribeTimezone(listener);
		for (const fn of storageListeners) fn({ key: "bifrost.theme" });
		expect(listener).not.toHaveBeenCalled();
		unsubscribe();
	});

	test("one script builds a formatter once for each zone it reads", async () => {
		const built = vi.fn();
		const original = Intl.DateTimeFormat;
		const counting = (_: unknown, args: ConstructorParameters<typeof Intl.DateTimeFormat>) => {
			built();
			return new original(...args);
		};
		Intl.DateTimeFormat = new Proxy<typeof Intl.DateTimeFormat>(original, {
			construct: counting,
			apply: (target, _self, args: ConstructorParameters<typeof Intl.DateTimeFormat>) => counting(target, args),
		});
		onTestFinished(() => {
			Intl.DateTimeFormat = original;
		});
		// Let an answer kept by an earlier test expire.
		await Promise.resolve();
		for (let i = 0; i < 5; i++) getPreferredTimezone();
		expect(built).toHaveBeenCalledTimes(1);
		storage.set(TIMEZONE_STORAGE_KEY, "Asia/Tokyo");
		for (let i = 0; i < 5; i++) expect(getPreferredTimezone()).toBe("Asia/Tokyo");
		expect(built).toHaveBeenCalledTimes(2);

		// The local zone is read again by the next script, so a change of the system's zone shows up.
		storage.clear();
		await Promise.resolve();
		getPreferredTimezone();
		expect(built).toHaveBeenCalledTimes(3);
	});

	test("a stored value that is not a zone falls back to the local one", () => {
		storage.set(TIMEZONE_STORAGE_KEY, "Mars/Olympus");
		expect(getPreferredTimezone()).toBe(getLocalTimezone());
	});
});