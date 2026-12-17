import { useTranslation } from "react-i18next";

export default function IncompleteNotice({ reason }: { reason?: string }) {
	const { t } = useTranslation("config");
	if (!reason) return null;
	let notice: string;
	switch (reason) {
		case "max_output_tokens":
			notice = t("promptRepo.outputLimitReached");
			break;
		case "content_filter":
			notice = t("promptRepo.contentFiltered");
			break;
		case "incomplete":
			notice = t("promptRepo.responseEndedEarly");
			break;
		default:
			notice = t("promptRepo.responseIncomplete", { reason });
	}
	return (
		<p role="status" className="text-muted-foreground py-1 text-xs">
			{notice}
		</p>
	);
}