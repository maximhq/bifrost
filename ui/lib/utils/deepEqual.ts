/**
 * Structural equality for plain JSON-like values: primitives, arrays, plain objects and dates.
 *
 * Primitives compare with SameValueZero (NaN equals NaN, 0 equals -0) and never coerce types.
 * Arrays compare by length and every position, holes included (a hole reads as `undefined`).
 * Objects compare by own enumerable keys in any order; a missing key is not equal to a key
 * holding `undefined`. An array never equals an object. Dates compare by time value. This
 * matches lodash.isequal for these shapes; it does not handle cycles, maps, sets or typed
 * arrays.
 */
export function deepEqual(a: unknown, b: unknown): boolean {
	if (a === b || (Number.isNaN(a) && Number.isNaN(b))) {
		return true;
	}
	if (typeof a !== "object" || typeof b !== "object" || a === null || b === null) {
		return false;
	}
	if (Array.isArray(a) || Array.isArray(b)) {
		if (!Array.isArray(a) || !Array.isArray(b) || a.length !== b.length) {
			return false;
		}
		for (let index = 0; index < a.length; index++) {
			if (!deepEqual(a[index], b[index])) {
				return false;
			}
		}
		return true;
	}
	if (a instanceof Date || b instanceof Date) {
		return a instanceof Date && b instanceof Date && deepEqual(a.getTime(), b.getTime());
	}
	if (Object.getPrototypeOf(a) !== Object.getPrototypeOf(b)) {
		return false;
	}
	const aRecord = a as Record<string, unknown>;
	const bRecord = b as Record<string, unknown>;
	const aKeys = Object.keys(aRecord);
	if (aKeys.length !== Object.keys(bRecord).length) {
		return false;
	}
	return aKeys.every((key) => Object.prototype.hasOwnProperty.call(bRecord, key) && deepEqual(aRecord[key], bRecord[key]));
}