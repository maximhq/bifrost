import { describe, expect, test } from "vitest";
import { bucketSpan, formatBucketRange, formatBucketTick, timezoneShortName } from "./bucketTime";

const NY = "America/New_York";
const unix = (iso: string) => Date.parse(iso) / 1000;
const days = (...isos: string[]) => isos.map((timestamp) => ({ timestamp }));
// ICU separates a range with thin spaces; compare with plain ones.
const plain = (s: string) => s.replace(/\s/g, " ");

describe("formatBucketRange", () => {
	// New York days as the server lays them out: each starts at local midnight.
	const nyDays = days("2026-11-29T05:00:00Z", "2026-11-30T05:00:00Z", "2026-12-01T05:00:00Z");

	test("names the local day and zone of a day bucket", () => {
		expect(plain(formatBucketRange(nyDays, 1, 86400, { timeZone: NY }))).toBe("Mon, Nov 30 (EST)");
		expect(formatBucketTick(nyDays[1].timestamp, 86400, NY)).toBe("Nov 30");
	});

	test("a UTC-midnight day reads as that UTC date, never the evening before", () => {
		const utcDays = days("2026-11-29T00:00:00Z", "2026-11-30T00:00:00Z", "2026-12-01T00:00:00Z");
		expect(plain(formatBucketRange(utcDays, 1, 86400, { timeZone: "UTC" }))).toBe("Mon, Nov 30 (UTC)");
		expect(formatBucketTick(utcDays[1].timestamp, 86400, "UTC")).toBe("Nov 30");
	});

	test("a first bucket cut by the window shows the times it covers", () => {
		const start = unix("2026-11-29T19:00:00Z"); // 14:00 New York
		expect(plain(formatBucketRange(nyDays, 0, 86400, { windowStart: start, timeZone: NY }))).toBe("Nov 29, 14:00 – Nov 30, 00:00 (EST)");
	});

	test("the last bucket ends at the window end", () => {
		const end = unix("2026-12-01T15:30:00Z");
		expect(plain(formatBucketRange(nyDays, 2, 86400, { windowEnd: end, timeZone: NY }))).toBe("Dec 1, 00:00 – 10:30 (EST)");
	});

	test("a 25-hour day when clocks go back is still one day", () => {
		const dst = days("2026-11-01T04:00:00Z", "2026-11-02T05:00:00Z");
		expect(bucketSpan(dst, 0, 86400)).toEqual({ start: Date.parse("2026-11-01T04:00:00Z"), end: Date.parse("2026-11-02T05:00:00Z") });
		expect(plain(formatBucketRange(dst, 0, 86400, { timeZone: NY }))).toBe("Sun, Nov 1 (EDT)");
	});

	test("a 25-hour day that is the last bucket ends at the next local midnight", () => {
		const last = days("2026-11-01T04:00:00Z");
		expect(bucketSpan(last, 0, 86400, undefined, undefined, NY).end).toBe(Date.parse("2026-11-02T05:00:00Z"));
		expect(plain(formatBucketRange(last, 0, 86400, { timeZone: NY }))).toBe("Sun, Nov 1 (EDT)");
		const end = unix("2026-11-02T04:30:00Z"); // 23:30 New York
		expect(plain(formatBucketRange(last, 0, 86400, { windowEnd: end, timeZone: NY }))).toBe("Nov 1, 00:00 – 23:30 (EDT)");
	});

	test("multi-day buckets list their first and last day", () => {
		const threeDay = days("2026-11-30T05:00:00Z", "2026-12-03T05:00:00Z");
		expect(plain(formatBucketRange(threeDay, 0, 3 * 86400, { timeZone: NY }))).toBe("Mon, Nov 30 – Wed, Dec 2 (EST)");
	});

	test("hourly buckets in a half-hour zone show local hours", () => {
		const hours = days("2026-11-29T18:30:00Z", "2026-11-29T19:30:00Z");
		expect(plain(formatBucketRange(hours, 0, 3600, { timeZone: "Asia/Kolkata" }))).toBe("Nov 30, 00:00 – 01:00 (GMT+5:30)");
		expect(formatBucketTick(hours[0].timestamp, 3600, "Asia/Kolkata")).toBe("00:00");
	});

	test("zone names follow DST", () => {
		expect(timezoneShortName(new Date("2026-07-01T12:00:00Z"), NY)).toBe("EDT");
		expect(timezoneShortName(new Date("2026-12-01T12:00:00Z"), NY)).toBe("EST");
	});
});