// Formats histogram buckets in the zone the server laid them out in: the zone the user picked,
// which logsApi sends as `timezone` with every time-bucketed request.
import { getLocale } from "@/lib/i18n";
import { getPreferredTimezone } from "@/lib/timezones";

const DAY_SECONDS = 86400;

const formatters = new Map<string, Intl.DateTimeFormat>();

function formatter(timeZone: string, options: Intl.DateTimeFormatOptions, locale: string = getLocale()): Intl.DateTimeFormat {
	const key = `${locale}|${timeZone}|${JSON.stringify(options)}`;
	let f = formatters.get(key);
	if (!f) {
		f = new Intl.DateTimeFormat(locale, { ...options, timeZone });
		formatters.set(key, f);
	}
	return f;
}

/** The zone histogram buckets are requested, laid out and labelled in. */
export function chartTimezone(): string {
	return getPreferredTimezone();
}

/** The zone's short name at a given instant, such as "EST" or "GMT+5:30". */
export function timezoneShortName(date: Date, timeZone: string = chartTimezone(), locale?: string): string {
	return (
		formatter(timeZone, { timeZoneName: "short" }, locale)
			.formatToParts(date)
			.find((p) => p.type === "timeZoneName")?.value ?? timeZone
	);
}

function isLocalMidnight(date: Date, timeZone: string): boolean {
	const parts = formatter(timeZone, { hour: "2-digit", minute: "2-digit", hourCycle: "h23" }).formatToParts(date);
	const hour = parts.find((p) => p.type === "hour")?.value;
	const minute = parts.find((p) => p.type === "minute")?.value;
	return hour === "00" && minute === "00";
}

/** Axis label for a bucket: the local date for day buckets, the local time otherwise. */
export function formatBucketTick(timestamp: string, bucketSizeSeconds: number, timeZone: string = chartTimezone()): string {
	const date = new Date(timestamp);
	if (bucketSizeSeconds >= DAY_SECONDS) {
		return formatter(timeZone, { month: "short", day: "numeric" }).format(date);
	}
	return formatter(timeZone, { hour: "2-digit", minute: "2-digit", hourCycle: "h23" }).format(date);
}

/** A bucket's start as a local date and time. */
export function formatBucketTime(timestamp: string, timeZone: string = chartTimezone()): string {
	return formatter(timeZone, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", hourCycle: "h23" }).format(
		new Date(timestamp),
	);
}

function zoneOffsetMs(ms: number, timeZone: string): number {
	const parts = formatter(timeZone, {
		year: "numeric",
		month: "numeric",
		day: "numeric",
		hour: "numeric",
		minute: "numeric",
		second: "numeric",
		hourCycle: "h23",
	}).formatToParts(new Date(ms));
	const get = (type: string) => Number(parts.find((p) => p.type === type)?.value ?? 0);
	return Date.UTC(get("year"), get("month") - 1, get("day"), get("hour"), get("minute"), get("second")) - Math.floor(ms / 1000) * 1000;
}

/**
 * The span the bucket at index covers inside the window, in milliseconds. A bucket ends where the
 * next one starts, and the last day bucket at the next local midnight, so a 23- or 25-hour DST day
 * keeps its real length; the first and last buckets are clipped to the window the chart was asked for.
 */
export function bucketSpan(
	buckets: ReadonlyArray<{ timestamp: string }>,
	index: number,
	bucketSizeSeconds: number,
	windowStart?: number,
	windowEnd?: number,
	timeZone: string = chartTimezone(),
): { start: number; end: number } {
	const bucketStart = new Date(buckets[index].timestamp).getTime();
	const next = buckets[index + 1];
	let end = next ? new Date(next.timestamp).getTime() : bucketStart + bucketSizeSeconds * 1000;
	if (!next && bucketSizeSeconds % DAY_SECONDS === 0) end += zoneOffsetMs(bucketStart, timeZone) - zoneOffsetMs(end, timeZone);
	let start = bucketStart;
	if (windowStart && windowStart * 1000 > start && windowStart * 1000 < end) start = windowStart * 1000;
	if (windowEnd && windowEnd * 1000 < end && windowEnd * 1000 > start) end = windowEnd * 1000;
	return { start, end };
}

/** Where a bucket range is read: the window it is clipped to, and the zone and language it is written in. */
export interface BucketRangeOptions {
	windowStart?: number;
	windowEnd?: number;
	timeZone?: string;
	locale?: string;
}

/**
 * Tooltip label for a bucket: the local days it covers when it spans whole days ("Nov 30", "Nov 30 –
 * Dec 2"), else its local start and end times, followed by the zone so it cannot be read as another.
 */
export function formatBucketRange(
	buckets: ReadonlyArray<{ timestamp: string }>,
	index: number,
	bucketSizeSeconds: number,
	{ windowStart, windowEnd, timeZone = chartTimezone(), locale }: BucketRangeOptions = {},
): string {
	if (!buckets[index]) return "";
	const { start, end } = bucketSpan(buckets, index, bucketSizeSeconds, windowStart, windowEnd, timeZone);
	const from = new Date(start);
	const to = new Date(end);
	const zone = timezoneShortName(from, timeZone, locale);
	if (bucketSizeSeconds >= DAY_SECONDS && isLocalMidnight(from, timeZone) && isLocalMidnight(to, timeZone)) {
		// The last day is the one before the exclusive end; a 25-hour day still ends on its own date.
		const lastDay = new Date(end - 1);
		const dates = formatter(timeZone, { weekday: "short", month: "short", day: "numeric" }, locale);
		const sameDay = dates.format(from) === dates.format(lastDay);
		return `${sameDay ? dates.format(from) : dates.formatRange(from, lastDay)} (${zone})`;
	}
	const times = formatter(timeZone, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", hourCycle: "h23" }, locale);
	return `${times.formatRange(from, to)} (${zone})`;
}