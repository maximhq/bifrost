import { ContentLoggingSelect } from "@/components/contentLoggingSelect";
import type { ContentLoggingChoice } from "@/components/contentLoggingSelect.utils";
import { Label } from "@/components/ui/label";
import { entityTestIdPrefix } from "@/lib/utils/entityRbac";
import { useTranslation } from "react-i18next";

interface Props {
	entityType: string;
	typeName: string;
	value: ContentLoggingChoice;
	onValueChange: (choice: ContentLoggingChoice) => void;
	disabled?: boolean;
}

/** The content-logging choice of a record. Only types that hold people have one, so callers show it only for those. */
export function EntityContentLoggingField({ entityType, typeName, value, onValueChange, disabled }: Props) {
	const { t } = useTranslation("governance");
	const id = `${entityTestIdPrefix(entityType)}-content-logging`;
	const name = typeName.toLowerCase();
	return (
		<div className="space-y-2">
			<Label htmlFor={id}>{t("sheet.contentLogging")}</Label>
			<ContentLoggingSelect
				id={id}
				value={value}
				onValueChange={onValueChange}
				labels={{
					inherit: t("sheet.contentLoggingInherit"),
					off: t("sheet.contentLoggingOff", { name }),
					on: t("sheet.contentLoggingOn", { name }),
				}}
				testIdPrefix={id}
				disabled={disabled}
			/>
			<p className="text-muted-foreground text-xs">{t("sheet.contentLoggingHelp", { name })}</p>
		</div>
	);
}