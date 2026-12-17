import i18n from "@/lib/i18n";
import type { PricingOverrideMatchType } from "@/lib/types/governance";

// Match Go's strings.TrimSpace: U+0085 is whitespace but U+FEFF is literal.
export function trimPricingPattern(pattern: string): string {
	return pattern.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, "");
}

export function patternError(matchType: PricingOverrideMatchType, pattern: string): string | undefined {
	const trimmed = trimPricingPattern(pattern);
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