import i18n from "@/lib/i18n";
import type { PricingOverrideMatchType } from "@/lib/types/governance";

// Match Go's strings.TrimSpace: U+0085 is whitespace but U+FEFF is literal.
const whiteSpace = /\p{White_Space}/u;

export function trimPricingPattern(pattern: string): string {
	let start = 0;
	let end = pattern.length;
	while (start < end && whiteSpace.test(pattern[start])) start++;
	while (end > start && whiteSpace.test(pattern[end - 1])) end--;
	return pattern.slice(start, end);
}

export function validatePricingPattern(matchType: PricingOverrideMatchType, rawPattern: string) {
	const pattern = trimPricingPattern(rawPattern);
	return { pattern, error: trimmedPatternError(matchType, pattern) };
}

export function patternError(matchType: PricingOverrideMatchType, pattern: string): string | undefined {
	return validatePricingPattern(matchType, pattern).error;
}

function trimmedPatternError(matchType: PricingOverrideMatchType, trimmed: string): string | undefined {
	if (!trimmed) return i18n.t("customPricing.patternRequired", { ns: "models" });

	if (matchType === "exact") {
		if (trimmed.includes("*")) return i18n.t("customPricing.exactNoStar", { ns: "models" });
		return undefined;
	}

	if (trimmed === "*") return undefined;

	const startsWithWildcard = trimmed.startsWith("*");
	const endsWithWildcard = trimmed.endsWith("*");
	const literal = trimmed.slice(startsWithWildcard ? 1 : 0, endsWithWildcard ? -1 : undefined);

	if (!startsWithWildcard && !endsWithWildcard) {
		return trimmed.includes("*")
			? i18n.t("customPricing.wildcardEdgesOnly", { ns: "models" })
			: i18n.t("customPricing.wildcardNeedsStar", { ns: "models" });
	}
	if (!literal) return i18n.t("customPricing.wildcardNeedsLiteral", { ns: "models" });
	if (literal.includes("*")) return i18n.t("customPricing.wildcardEdgesOnly", { ns: "models" });

	return undefined;
}