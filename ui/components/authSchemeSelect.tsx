import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { cn } from "@/lib/utils";
import { AUTH_SCHEMES, type AuthSchemeChoice } from "@/lib/utils/authScheme";
import { useTranslation } from "react-i18next";

interface AuthSchemeSelectProps {
	value: AuthSchemeChoice;
	onValueChange: (scheme: AuthSchemeChoice) => void;
	disabled?: boolean;
	className?: string;
	"data-testid"?: string;
}

export function AuthSchemeSelect({ value, onValueChange, disabled, className, "data-testid": testId }: AuthSchemeSelectProps) {
	const { t } = useTranslation("common");
	return (
		<Select value={value} onValueChange={(v) => onValueChange(v as AuthSchemeChoice)} disabled={disabled}>
			<SelectTrigger
				size="sm"
				aria-label={t("authScheme.label")}
				className={cn("w-[92px] shrink-0 text-xs", className)}
				data-testid={testId}
			>
				<SelectValue />
			</SelectTrigger>
			<SelectContent>
				<SelectItem value="none">{t("authScheme.raw")}</SelectItem>
				{/* Scheme names are protocol tokens, so they are not translated. */}
				{AUTH_SCHEMES.map((scheme) => (
					<SelectItem key={scheme} value={scheme}>
						{scheme}
					</SelectItem>
				))}
			</SelectContent>
		</Select>
	);
}