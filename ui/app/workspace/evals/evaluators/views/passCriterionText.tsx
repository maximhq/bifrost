import type { Criterion } from "@/lib/types/evals";
import { useTranslation } from "react-i18next";
import { criterionParts } from "./evaluatorUtils";

/** A pass rule in words and symbols, such as "score ≥ 0.8". */
export function PassCriterionText({ criterion, truncate = false }: { criterion: Criterion | undefined; truncate?: boolean }) {
	const { t } = useTranslation("config");
	if (!criterion) return <span className="text-muted-foreground">-</span>;
	const parts = criterionParts(criterion);
	const text = parts.isOneOf ? t("evals.criteria.scoreIsOneOf", { values: parts.value }) : t("evals.criteria.scoreCompare", parts);
	// In a fixed-width column the sentence is cut with an ellipsis and shown whole on hover.
	return (
		<span className={truncate ? "block truncate text-xs" : "text-xs whitespace-nowrap"} title={truncate ? text : undefined}>
			{text}
		</span>
	);
}