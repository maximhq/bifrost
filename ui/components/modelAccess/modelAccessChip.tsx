import { TruncatedLabel } from "@/components/ui/truncatedLabel";
import { cn } from "@/lib/utils";
import { Regex } from "lucide-react";
import { useTranslation } from "react-i18next";
import { isRegexEntry, isWildcardEntry, regexEntryPattern } from "./utils";

// Above PopoverContent (z-[100]) so chip and option tooltips stay visible when the picker is open.
const CHIP_TOOLTIP_CLASS = "pointer-events-none z-[110] max-w-sm font-mono break-all";

interface ModelAccessChipLabelProps {
	entry: string;
	className?: string;
}

/**
 * The label shown for one list entry wherever entries are rendered as chips or
 * badges: "All Models" for the wildcard, the pattern in monospace with an icon
 * for a `regex:` entry, the plain name otherwise.
 */
export function ModelAccessChipLabel({ entry, className }: ModelAccessChipLabelProps) {
	const { t } = useTranslation();
	if (isRegexEntry(entry)) {
		const pattern = regexEntryPattern(entry);
		return (
			<span className={cn("inline-flex min-w-0 items-center gap-1 font-mono", className)} data-model-entry-kind="regex">
				<span className="inline-flex shrink-0 items-center" title={t("modelAccess.regexTitle")}>
					<Regex className="text-muted-foreground h-3 w-3" aria-hidden />
				</span>
				<TruncatedLabel
					tooltipSide="top"
					tooltipClassName={CHIP_TOOLTIP_CLASS}
					disableHoverableContent
					tooltip={
						<div className="flex flex-col gap-0.5">
							<span className="font-mono">{pattern}</span>
							<span className="text-muted-foreground text-[11px]">{t("modelAccess.regexTitle")}</span>
						</div>
					}
				>
					{pattern}
				</TruncatedLabel>
			</span>
		);
	}
	if (isWildcardEntry(entry)) {
		return <span className={className}>{t("modelAccess.allModels")}</span>;
	}
	return (
		<TruncatedLabel className={className} tooltipSide="top" tooltipClassName={CHIP_TOOLTIP_CLASS} disableHoverableContent>
			{entry}
		</TruncatedLabel>
	);
}