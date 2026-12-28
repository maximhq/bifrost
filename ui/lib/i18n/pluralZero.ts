type Catalog = Record<string, unknown>;

/**
 * Gives every plural message without a `_zero` form its `_other` text for a count of zero.
 *
 * For a language whose CLDR rules put 0 in the singular ("0 arquivo") but whose speakers count it
 * in the plural ("0 arquivos"). i18next looks up `_zero` before the plural category when the count
 * is 0, so a catalog only needs its own `_zero` for a message that says something else.
 */
export function withPluralZero(catalog: Catalog): Catalog {
	const entries = Object.entries(catalog).map(([key, value]): [string, unknown] => [key, isCatalog(value) ? withPluralZero(value) : value]);
	const zeroForms = entries
		.filter(([key]) => key.endsWith("_other"))
		.map(([key, value]): [string, unknown] => [key.replace(/other$/, "zero"), value]);
	// The catalog's own entries come last, so its own `_zero` text wins.
	return Object.fromEntries([...zeroForms, ...entries]);
}

function isCatalog(value: unknown): value is Catalog {
	return typeof value === "object" && value !== null && !Array.isArray(value);
}