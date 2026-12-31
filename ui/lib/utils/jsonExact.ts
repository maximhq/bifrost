type RawJSON = { readonly rawJSON: string };
const jsonWithRaw = JSON as unknown as { rawJSON?: (text: string) => RawJSON };

/** Whether this browser can send a number's exact digits (JSON.rawJSON and the reviver's source text). */
export const exactJSONNumbers = typeof jsonWithRaw.rawJSON === "function";

/**
 * JSON.parse that keeps a number JSON would round (past 2^53, or written in more digits than a double
 * holds) as its exact digits; JSON.stringify writes them back unchanged. Without browser support it is
 * plain JSON.parse.
 */
export function parseJSONExact(text: string): unknown {
	if (!exactJSONNumbers) return JSON.parse(text);
	const reviver = (_key: string, value: unknown, context?: { source?: string }) =>
		typeof value === "number" && context?.source !== undefined && roundsWholeNumber(context.source)
			? jsonWithRaw.rawJSON!(context.source)
			: value;
	return JSON.parse(text, reviver as (key: string, value: unknown) => unknown);
}

/**
 * Whether a JSON number denotes a whole number that JSON.parse cannot hold exactly, in any spelling
 * (1.0, 1e3). Past 1e21 a number is written as a float anyway (1e300), so it is left alone.
 */
export function roundsWholeNumber(token: string): boolean {
	const m = /^(-?)(\d+)(?:\.(\d+))?(?:[eE]([+-]?\d+))?$/.exec(token);
	if (!m) return false;
	const [, sign, whole, frac = "", exp = "0"] = m;
	const digits = whole + frac;
	const shift = Number(exp) - frac.length;
	let exact: string;
	if (shift >= 0) {
		// A number typed in exponent form past 21 digits (1e300) is a float on purpose; one typed in full is checked.
		if (m[4] !== undefined && digits.replace(/^0+/, "").length + shift > 21) return false;
		exact = digits + "0".repeat(shift);
	} else {
		if (digits.length + shift <= 0) return false; // the point moves past every digit: below 1 (100e-4)
		if (!/^0*$/.test(digits.slice(digits.length + shift))) return false; // a fraction, not a whole number
		exact = digits.slice(0, digits.length + shift) || "0";
	}
	// Compared with the digits JSON writes out, not the double: 1000000000000000128 is exact but is sent as ...100.
	const sent = String(Number(token));
	// One that overflows to Infinity cannot be sent as typed either (a key written twice still reaches here).
	if (!Number.isFinite(Number(token))) return true;
	// A whole number that rounds to 1e21 or more is sent in exponent form (1e+21), so it changes too.
	if (/e/i.test(sent)) return true;
	return BigInt(sent) !== BigInt(sign + exact);
}