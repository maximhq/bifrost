import type { RequestExtra } from "./executor";

export interface CacheControls {
	key: string;
	ttl: string;
	type: "" | "direct" | "semantic";
	threshold: string;
	noStore: boolean;
}
export const emptyCache: CacheControls = { key: "", ttl: "", type: "", threshold: "", noStore: false };

const units: Record<string, number> = { ns: 1, us: 1000, µs: 1000, μs: 1000, ms: 1e6, s: 1e9, m: 6e10, h: 36e11 };

// The gateway accepts whole seconds or a Go duration, bounded by signed 64-bit nanoseconds.
export function validTTL(value: string) {
	const duration = /^\+?\d+$/.test(value) ? value + "s" : value;
	const part = /(\d+(?:\.\d*)?|\.\d+)(ns|us|µs|μs|ms|s|m|h)/y;
	let offset = duration.startsWith("+") ? 1 : 0;
	let nanos = BigInt(0);
	while (offset < duration.length) {
		part.lastIndex = offset;
		const match = part.exec(duration);
		if (!match) return false;
		const [whole, fraction = ""] = match[1].split(".");
		const unit = BigInt(units[match[2]]);
		nanos += BigInt(whole) * unit + (BigInt(fraction.slice(0, 18).padEnd(18, "0")) * unit) / BigInt("1000000000000000000");
		offset = part.lastIndex;
	}
	return nanos > 0 && nanos <= BigInt("9223372036854775807");
}

export function gatewayRequest(rows: { provider: string; model: string }[], cache: CacheControls, enabled: boolean, required: string[]) {
	const fallbacks = rows
		.filter((row) => row.provider.trim() && row.model.trim())
		.map((row) => row.provider.trim() + "/" + row.model.trim());
	const headers: Record<string, string> = {};
	const ttl = cache.ttl.trim();
	const threshold = cache.type === "semantic" ? cache.threshold.trim() : "";
	const invalidTTL = !!ttl && !validTTL(ttl);
	const invalidThreshold =
		!!threshold && (!/^[+-]?(?:\d+\.?\d*|\.\d+)(?:e[+-]?\d+)?$/i.test(threshold) || Number(threshold) < 0 || Number(threshold) > 1);
	if (enabled) {
		if (cache.key.trim()) headers["x-bf-cache-key"] = cache.key.trim();
		if (ttl && !invalidTTL) headers["x-bf-cache-ttl"] = ttl.replace(/[μµ]s/g, "us");
		if (cache.type) headers["x-bf-cache-type"] = cache.type;
		if (threshold && !invalidThreshold) headers["x-bf-cache-threshold"] = threshold;
		if (cache.noStore) headers["x-bf-cache-no-store"] = "true";
		for (const name of required) delete headers[name.trim().toLowerCase()];
	}
	const extra: RequestExtra = {};
	if (fallbacks.length) extra.body = { fallbacks };
	if (Object.keys(headers).length) extra.headers = headers;
	return {
		extra: extra.body || extra.headers ? extra : undefined,
		count: fallbacks.length + Object.keys(headers).length,
		invalidTTL,
		invalidThreshold,
	};
}

const reserved = ["content-type", "authorization", "x-bf-api-key-id"];
const cacheHeaders = ["key", "ttl", "threshold", "type", "no-store"].map((field) => "x-bf-cache-" + field);

export function customRequestHeaders(rows: { name: string; value: string }[], required: string[]) {
	const used = new Set([...cacheHeaders, ...required.map((name) => name.trim().toLowerCase())]);
	const entries: [string, string][] = [];
	const errors = rows.map((row) => {
		const name = row.name.trim().toLowerCase();
		const value = row.value.trim();
		if (!name) return;
		if (reserved.includes(name)) return "reserved";
		if (used.has(name)) return "duplicate";
		if (!/^[!#$%&'*+.^_`|~0-9a-z-]+$/.test(name) || /[^\t\x20-\x7e\x80-\xff]/.test(value)) return "invalid";
		used.add(name);
		if (value) entries.push([name, value]);
	});
	return { headers: Object.fromEntries(entries), errors };
}