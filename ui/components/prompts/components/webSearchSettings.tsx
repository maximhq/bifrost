import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { useTranslation } from "react-i18next";
import { usePromptContext } from "../context";

export function WebSearchSettings() {
	const { t } = useTranslation("config");
	const { modelParams, setModelParams } = usePromptContext();
	const enabled = modelParams.web_search === true;
	function toggle(checked: boolean) {
		setModelParams((prev) => {
			const next = { ...prev };
			if (checked) next.web_search = true;
			else {
				delete next.web_search;
				delete next.web_search_options;
			}
			return next;
		});
	}
	function changeSize(size: string) {
		setModelParams((prev) => {
			const next = { ...prev };
			const options = { ...prev.web_search_options };
			if (size === "default") delete options.search_context_size;
			else options.search_context_size = size;
			if (Object.keys(options).length) next.web_search_options = options;
			else delete next.web_search_options;
			return next;
		});
	}
	return (
		<div className="flex flex-col gap-3">
			<div className="flex items-center justify-between">
				<Label htmlFor="prompt-web-search">{t("promptRepo.webSearch.label")}</Label>
				<Switch id="prompt-web-search" data-testid="prompt-web-search" checked={enabled} onCheckedChange={toggle} />
			</div>
			{enabled && (
				<div className="flex items-center justify-between gap-2">
					<Label htmlFor="prompt-search-size">{t("promptRepo.webSearch.size")}</Label>
					<Select value={modelParams.web_search_options?.search_context_size ?? "default"} onValueChange={changeSize}>
						<SelectTrigger id="prompt-search-size" data-testid="prompt-search-size" size="sm">
							<SelectValue />
						</SelectTrigger>
						<SelectContent>
							{(["default", "low", "medium", "high"] as const).map((size) => (
								<SelectItem key={size} value={size} data-testid={`prompt-search-size-${size}`}>
									{t(`promptRepo.webSearch.${size}`)}
								</SelectItem>
							))}
						</SelectContent>
					</Select>
				</div>
			)}
		</div>
	);
}