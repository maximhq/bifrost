import i18n, { getLocale } from "@/lib/i18n";
export const COMPACT_NUMBER_FORMAT = {
	notation: "compact",
	compactDisplay: "short",
	maximumFractionDigits: 2,
} as const;

export function formatCompactNumber(value: number, maximumFractionDigits = 2): string {
	if (!Number.isFinite(value)) return "0";
	return new Intl.NumberFormat(getLocale(), {
		...COMPACT_NUMBER_FORMAT,
		maximumFractionDigits,
	}).format(value);
}

export function formatCurrencyNumber(value: number, maximumFractionDigits = 2): string {
	if (!Number.isFinite(value)) return "$0";
	if (value !== 0 && Math.abs(value) < 0.01) {
		return new Intl.NumberFormat(getLocale(), {
			style: "currency",
			currency: "USD",
			minimumFractionDigits: 4,
			maximumFractionDigits: 4,
		}).format(value);
	}
	return new Intl.NumberFormat(getLocale(), {
		...COMPACT_NUMBER_FORMAT,
		style: "currency",
		currency: "USD",
		maximumFractionDigits,
	}).format(value);
}

const TOKEN_PRICE_MULTIPLIER = 1_000_000;
export const DEFAULT_TOKEN_PRICE_MAX_FRACTION_DIGITS = 6;

/**
 * Formats a raw per-token cost into a dollar-denominated per-1M rate string.
 * Uses the "en-US" locale to maintain predictable formatting across host environments.
 *
 * @param cost Raw cost per token (e.g. 7.5e-8 for $0.075 / 1M).
 * @param maximumFractionDigits Maximum decimal places to display (defaults to 6).
 * @returns Formatted dollar price string.
 */
function formatTokenPriceValue(cost: number, maximumFractionDigits = DEFAULT_TOKEN_PRICE_MAX_FRACTION_DIGITS): string {
	return `$${(cost * TOKEN_PRICE_MULTIPLIER).toLocaleString("en-US", {
		minimumFractionDigits: 2,
		maximumFractionDigits,
	})}`;
}

/**
 * Formats a per-token price for compact tabular displays in the model catalog.
 * Returns "—" if the cost is missing or non-finite.
 *
 * @param cost Raw cost per token.
 * @param maximumFractionDigits Maximum decimal places to display (defaults to 6).
 * @returns Formatted compact price string.
 */
export function formatTokenPriceCompact(cost?: number, maximumFractionDigits = DEFAULT_TOKEN_PRICE_MAX_FRACTION_DIGITS): string {
	if (cost === undefined || cost === null || !Number.isFinite(cost)) return "—";
	return formatTokenPriceValue(cost, maximumFractionDigits);
}

/**
 * Formats a per-token price for full label displays (e.g. attribute drawer).
 * Appends " / 1M tokens" and returns "Not available" for missing or non-finite costs.
 *
 * @param cost Raw cost per token.
 * @param maximumFractionDigits Maximum decimal places to display (defaults to 6).
 * @returns Formatted full token price string.
 */
export function formatTokenPriceFull(cost?: number, maximumFractionDigits = DEFAULT_TOKEN_PRICE_MAX_FRACTION_DIGITS): string {
	if (cost === undefined || cost === null || !Number.isFinite(cost)) return i18n.t("pricing.notAvailable", { ns: "models" });
	return i18n.t("pricing.perMillionTokens", { ns: "models", price: formatTokenPriceValue(cost, maximumFractionDigits) });
}

/**
 * Formats a per-character price for full label displays (e.g. attribute drawer).
 * Appends " / 1M characters" and returns "Not available" for missing or non-finite costs.
 *
 * @param cost Raw cost per character.
 * @param maximumFractionDigits Maximum decimal places to display (defaults to 6).
 * @returns Formatted full character price string.
 */
export function formatCharacterPriceFull(cost?: number, maximumFractionDigits = DEFAULT_TOKEN_PRICE_MAX_FRACTION_DIGITS): string {
	if (cost === undefined || cost === null || !Number.isFinite(cost)) return i18n.t("pricing.notAvailable", { ns: "models" });
	return i18n.t("pricing.perMillionCharacters", { ns: "models", price: formatTokenPriceValue(cost, maximumFractionDigits) });
}
/**
 * Reads a number typed as the locale writes it: the locale's decimal mark, used once, reads as a
 * point, so "1,5" is 1.5 in German. Text in the plain "1.5" form still reads as a number, unless
 * its point is the locale's group separator ("1.500" in German), which is ambiguous. Anything
 * else, group separators included, gives NaN.
 */
export function parseLocaleNumber(text: string, locale: string): number {
	const trimmed = text.trim();
	if (trimmed === "") return Number.NaN;
	const decimal = new Intl.NumberFormat(locale).formatToParts(1.1).find((part) => part.type === "decimal")?.value ?? ".";
	// Where a point groups thousands, "1.500" is 1500 as the locale writes it and 1.5 as a plain
	// number: it is not read either way.
	const group = new Intl.NumberFormat(locale).formatToParts(1000000).find((part) => part.type === "group")?.value;
	if (group === "." && /^[+-]?\d{1,3}(\.\d{3})+$/.test(trimmed)) return Number.NaN;
	const plain = decimal !== "." && trimmed.split(decimal).length === 2 && !trimmed.includes(".") ? trimmed.replace(decimal, ".") : trimmed;
	// Number alone also reads hexadecimal, binary and "Infinity", which are not typed decimals.
	return DECIMAL_NUMBER.test(plain) ? Number(plain) : Number.NaN;
}

const DECIMAL_NUMBER = /^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$/;