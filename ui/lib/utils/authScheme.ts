// Auth schemes offered as a one-click prefix for "Authorization" header
// fields, so callers can paste a bare token instead of typing "Bearer " (or
// "Basic ") every time. Pure text concatenation on a literal value: env/vault
// references resolve to the full header value at request time, so callers
// must not prefix them.
export const AUTH_SCHEMES = ["Bearer", "Basic"] as const;

export type AuthScheme = (typeof AUTH_SCHEMES)[number];
/** "none" is the Raw option: the value is sent exactly as typed. */
export type AuthSchemeChoice = AuthScheme | "none";

export function isAuthorizationHeader(key: string): boolean {
	return key.trim().toLowerCase() === "authorization";
}

export function detectAuthScheme(raw: string): AuthSchemeChoice {
	for (const scheme of AUTH_SCHEMES) {
		if (new RegExp(`^${scheme}\\s`, "i").test(raw)) return scheme;
	}
	return "none";
}

export function stripAuthScheme(raw: string): string {
	for (const scheme of AUTH_SCHEMES) {
		const re = new RegExp(`^${scheme}\\s+`, "i");
		if (re.test(raw)) return raw.replace(re, "");
	}
	return raw;
}

/** The header value for `token` under `scheme`. No token yields no value, so a bare "Bearer " is never stored. */
export function applyAuthScheme(scheme: AuthSchemeChoice, token: string): string {
	if (scheme === "none" || token.trim() === "") return token;
	return `${scheme} ${token}`;
}

/**
 * The scheme to show for `value`. The user's pick wins while the value still agrees with it, so typing
 * "Bearer " in Raw mode doesn't flip the selector mid-word, and an empty token keeps the picked scheme.
 * A value replaced from outside (reset, item switch) that contradicts the pick falls back to detection.
 */
export function resolveAuthScheme(value: string, picked: AuthSchemeChoice | undefined): AuthSchemeChoice {
	const detected = detectAuthScheme(value);
	if (picked === undefined) return detected;
	if (picked === "none" || value.trim() === "" || detected === picked) return picked;
	return detected;
}

/**
 * The scheme and header value after `token` is entered while `scheme` is shown. A token pasted with its
 * own scheme prefix while a scheme is selected adopts that scheme instead of doubling it. In Raw mode
 * nothing is detected, since the user chose to type the whole value.
 */
export function authValueFromToken(scheme: AuthSchemeChoice, token: string): { scheme: AuthSchemeChoice; value: string } {
	const pasted = scheme === "none" ? "none" : detectAuthScheme(token);
	if (pasted !== "none") return { scheme: pasted, value: applyAuthScheme(pasted, stripAuthScheme(token)) };
	return { scheme, value: applyAuthScheme(scheme, token) };
}