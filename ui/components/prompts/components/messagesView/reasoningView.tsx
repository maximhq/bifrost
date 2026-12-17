import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { ChevronRight } from "lucide-react";
import { useTranslation } from "react-i18next";
import type { getReasoningParts } from "../../utils/reasoning";

export function ReasoningView({ text, encryptedOnly, isStreaming }: ReturnType<typeof getReasoningParts> & { isStreaming?: boolean }) {
	const { t } = useTranslation("config");
	if (!text && !encryptedOnly) return null;

	return (
		<div className="text-muted-foreground mb-2 space-y-1 text-xs">
			{text && (
				<Collapsible key={isStreaming ? "streaming" : "complete"} defaultOpen={!!isStreaming}>
					<CollapsibleTrigger
						data-testid="assistant-reasoning-toggle"
						className="hover:text-foreground flex cursor-pointer items-center gap-1 rounded-sm py-1 font-medium [&[data-state=open]>svg]:rotate-90"
					>
						<ChevronRight className="size-3.5 transition-transform" />
						{t("promptRepo.reasoning.title")}
					</CollapsibleTrigger>
					<CollapsibleContent className="ml-1.5 border-l pl-3 leading-relaxed wrap-anywhere whitespace-pre-wrap">{text}</CollapsibleContent>
				</Collapsible>
			)}
			{encryptedOnly && <p>{t("promptRepo.reasoning.encrypted")}</p>}
		</div>
	);
}