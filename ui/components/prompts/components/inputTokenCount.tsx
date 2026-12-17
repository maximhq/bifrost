import { getLocale } from "@/lib/i18n";
import type { Message } from "@/lib/message";
import { useGetModelParametersQuery } from "@/lib/store/apis/providersApi";
import { Loader2 } from "lucide-react";
import { useTranslation } from "react-i18next";
import { usePromptContext } from "../context";
import { useInputTokenCount } from "../hooks/useInputTokenCount";

export function InputTokenCount({ pending }: { pending?: Message }) {
	const { t } = useTranslation("config");
	const { messages, executionConfig, isStreaming, model } = usePromptContext();
	const count = useInputTokenCount(messages, pending, executionConfig, isStreaming);
	const { currentData } = useGetModelParametersQuery(model, { skip: !model });
	if (count === null) return null;
	if (count === "loading") return <Loader2 aria-hidden className="text-muted-foreground size-3 animate-spin" />;
	const limit = currentData?.max_input_tokens;
	const hasLimit = limit !== undefined && limit > 0;
	const value = count.toLocaleString(getLocale());
	return (
		<span
			className={`text-xs tabular-nums ${hasLimit && count > limit * 0.9 ? "text-amber-600 dark:text-amber-400" : "text-muted-foreground"}`}
		>
			{hasLimit
				? t("promptRepo.tokenCount.limit", { value, limit: limit.toLocaleString(getLocale()) })
				: t("promptRepo.tokenCount.estimate", { value, count })}
		</span>
	);
}