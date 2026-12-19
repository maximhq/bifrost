import { useTranslation } from "react-i18next";

/** Shown under an assistant reply that is not valid JSON while a JSON schema output format is set. */
export function SchemaMismatchNotice() {
	const { t } = useTranslation("config");
	return <p className="text-muted-foreground mb-1 text-xs">{t("promptRepo.structuredOutput.warning")}</p>;
}