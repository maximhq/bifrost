import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { useTranslation } from "react-i18next";

interface ExcludeCachedReadTokensToggleProps {
	id: string;
	checked: boolean;
	onCheckedChange: (checked: boolean) => void;
	"data-testid"?: string;
}

// ExcludeCachedReadTokensToggle is the rate limit's exclude_cached_read_tokens switch, shared by
// every editor that sets a token limit (virtual key, team, customer, model limit and provider). The
// flag only changes what a token limit charges, so editors render it next to the maximum tokens
// field once a maximum is set.
export function ExcludeCachedReadTokensToggle({ id, checked, onCheckedChange, "data-testid": testId }: ExcludeCachedReadTokensToggleProps) {
	const { t } = useTranslation("common");
	const descriptionId = `${id}-description`;
	return (
		<div className="flex items-center justify-between gap-4 rounded-md border px-3 py-2">
			<div className="space-y-0.5">
				<Label htmlFor={id} className="text-sm font-normal">
					{t("rateLimit.excludeCachedReadTokens")}
				</Label>
				<p id={descriptionId} className="text-muted-foreground text-xs">
					{t("rateLimit.excludeCachedReadTokensHelp")}
				</p>
			</div>
			<Switch id={id} aria-describedby={descriptionId} checked={checked} onCheckedChange={onCheckedChange} data-testid={testId} />
		</div>
	);
}