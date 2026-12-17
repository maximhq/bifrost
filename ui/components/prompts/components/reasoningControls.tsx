import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { useGetModelParametersQuery } from "@/lib/store/apis/providersApi";
import { useTranslation } from "react-i18next";
import { usePromptContext } from "../context";
import { readReasoning, showReasoningControls, updateReasoning } from "../utils/reasoning";

const fields = [
	{ id: "effort", options: ["none", "minimal", "low", "medium", "high", "xhigh", "max"] },
	{ id: "summary", options: ["auto", "concise", "detailed"] },
] as const;

export function ReasoningControls() {
	const { t } = useTranslation("config");
	const { model, modelParams, setModelParams } = usePromptContext();
	const { currentData } = useGetModelParametersQuery(model, { skip: !model });
	if (!showReasoningControls(modelParams, currentData?.supports_reasoning)) return null;

	const values = readReasoning(modelParams);
	return (
		<fieldset className="min-w-0 space-y-3" data-testid="settings-reasoning">
			<legend className="text-muted-foreground text-xs font-medium uppercase">{t("promptRepo.reasoning.title")}</legend>
			{fields.map(({ id, options }) => (
				<div key={id} className="flex flex-col gap-2">
					<Label htmlFor={`reasoning-${id}`} className="text-xs">
						{t(`promptRepo.reasoning.${id}`)}
					</Label>
					<Select
						value={values[id] ?? "default"}
						onValueChange={(value) => setModelParams((prev) => updateReasoning(prev, id, value === "default" ? undefined : value))}
					>
						<SelectTrigger id={`reasoning-${id}`} data-testid={`settings-reasoning-${id}`} className="w-full" size="sm">
							<SelectValue />
						</SelectTrigger>
						<SelectContent>
							<SelectItem value="default" data-testid={`settings-reasoning-${id}-default`}>
								{t("promptRepo.reasoning.default")}
							</SelectItem>
							{options.map((option) => (
								<SelectItem key={option} value={option} data-testid={`settings-reasoning-${id}-${option}`}>
									{t(`promptRepo.reasoning.${option}`)}
								</SelectItem>
							))}
						</SelectContent>
					</Select>
				</div>
			))}
		</fieldset>
	);
}