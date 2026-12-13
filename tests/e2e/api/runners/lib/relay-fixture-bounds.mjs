// The bounds the relay upstream fixture (../relay-upstream-fixture.mjs) puts on one request, and the
// URL its fetch helpers may reach. Pure functions, so the fixture's tests check them directly.

// DEFAULT_LIMITS are the fixture's bounds: the request body's size and the time it may take to
// arrive, every programmed wait, and every padding or blob size. Each sits well above what any case uses.
export const DEFAULT_LIMITS = Object.freeze({
	MAX_BODY_BYTES: 32 * 1024 * 1024,
	BODY_READ_MS: 60000,
	MAX_WAIT_MS: 30000,
	MAX_PAD_BYTES: 16 * 1024 * 1024,
});

// LOWERING_VARS name the environment variable that may lower each bound, for the fixture's own tests.
const LOWERING_VARS = {
	BODY_READ_MS: "RELAY_UPSTREAM_FIXTURE_BODY_READ_MS",
	MAX_WAIT_MS: "RELAY_UPSTREAM_FIXTURE_MAX_WAIT_MS",
	MAX_PAD_BYTES: "RELAY_UPSTREAM_FIXTURE_MAX_PAD_BYTES",
};

// fixtureLimits returns DEFAULT_LIMITS with each bound lowered to its LOWERING_VARS value in env
// when that is a positive number below the default; a variable never raises a bound.
export function fixtureLimits(env) {
	const limits = { ...DEFAULT_LIMITS };
	for (const [name, variable] of Object.entries(LOWERING_VARS)) {
		const v = bounded(env[variable], 0, DEFAULT_LIMITS[name]);
		if (v > 0) limits[name] = v;
	}
	return limits;
}

// NUMERIC_TEXT matches a decimal number written as text, as a query parameter carries one.
const NUMERIC_TEXT = /^\s*-?\d+(\.\d+)?\s*$/;

// bounded returns v as a number of at most max: max when it is larger, and fallback when v is not
// a positive number or numeric text. Any other JSON value, an object or array included, reads as
// fallback without being converted, so no conversion of caller data can throw.
export function bounded(v, fallback, max) {
	let n;
	if (typeof v === "number") n = v;
	else if (typeof v === "string" && NUMERIC_TEXT.test(v)) n = Number(v);
	else return fallback;
	if (!(n > 0)) return fallback;
	if (n > max) return max;
	return n;
}

// The host names a fetch helper may reach, each mapped to the host it is written as in the URL fetched.
const LOCAL_HOSTS = new Map([
	["localhost", "localhost"],
	["127.0.0.1", "127.0.0.1"],
	["[::1]", "[::1]"],
]);
const SCHEMES = new Map([
	["http:", "http"],
	["https:", "https"],
]);

// helperURL returns {target}, the URL a fetch helper may fetch for url, rebuilt from fixed scheme and
// host strings around url's port, path and query (so credentials and anything else in url are
// dropped), or {refused} saying why: url is not an absolute http(s) URL on a local host.
export function helperURL(url) {
	let given;
	try {
		given = new URL(url);
	} catch {
		return { refused: "url must be an absolute URL" };
	}
	const scheme = SCHEMES.get(given.protocol);
	if (!scheme) return { refused: "url must be an http(s) URL" };
	const hostname = LOCAL_HOSTS.get(given.hostname);
	// Checked on the given URL only; the helpers never follow a redirect, so it is the only target fetched.
	if (!hostname) return { refused: "url must point at a local gateway" };
	const port = given.port ? `:${Number(given.port)}` : "";
	// Joined as text, so a path that starts with // stays a path on this host.
	return { target: `${scheme}://${hostname}${port}${given.pathname}${given.search}` };
}
