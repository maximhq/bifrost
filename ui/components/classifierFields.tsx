import { Button } from "@/components/ui/button";
import { ModelSelector } from "@/components/ui/modelSelector";
import { ProviderSelector } from "@/components/ui/providerSelector";
import type { SafeguardsClassifier } from "@/lib/types/config";
import { useTranslation } from "react-i18next";

type Value = SafeguardsClassifier | null | undefined;

const emptyModel = { provider: "", model: "" };

export function completeClassifier(value: Value) {
	return !value || [value.classifier, value.reviewer].every(({ provider, model }) => /^[^/\s]+$/.test(provider) && /^\S+$/.test(model));
}

export function ClassifierFields({
	id,
	value,
	disabled,
	onChange,
}: {
	id: string;
	value: Value;
	disabled: boolean;
	onChange: (value: SafeguardsClassifier | null) => void;
}) {
	const { t } = useTranslation("config");
	function update(field: keyof SafeguardsClassifier, provider: string, model: string) {
		const next = { classifier: emptyModel, reviewer: emptyModel, ...value, [field]: { provider, model } };
		onChange(next.classifier.provider || next.reviewer.provider ? next : null);
	}

	return (
		<div className="space-y-4">
			{(["classifier", "reviewer"] as const).map((field) => {
				const { provider, model } = value?.[field] ?? emptyModel;
				const fieldId = `${id}-${field}`;
				return (
					<fieldset key={field} className="space-y-2">
						<legend id={fieldId + "-label"} className="text-sm font-medium">
							{t(field === "classifier" ? "clientSettings.classifierModel" : "clientSettings.reviewerModel")}
						</legend>
						<div className="grid gap-2 sm:grid-cols-2">
							<ProviderSelector
								data-testid={fieldId + "-provider"}
								ariaLabel={t("caching.selectProvider")}
								disabled={disabled}
								value={provider}
								onChange={(selected: string) => update(field, selected, "")}
							/>
							<ModelSelector
								data-testid={fieldId}
								ariaLabelledBy={fieldId + "-label"}
								provider={provider || undefined}
								classifierScore={field === "classifier"}
								classifierText={field === "reviewer"}
								allowCustomModel={field === "classifier"}
								disabled={disabled || !provider}
								value={model}
								onChange={(selected) => update(field, provider, selected)}
							/>
						</div>
					</fieldset>
				);
			})}
			{!completeClassifier(value) && (
				<p role="status" className="text-muted-foreground text-sm">
					{t("clientSettings.incompleteClassifier")}
				</p>
			)}
			{value && (
				<Button type="button" variant="outline" disabled={disabled} data-testid={id + "-clear"} onClick={() => onChange(null)}>
					{t("clientSettings.clearClassifier")}
				</Button>
			)}
		</div>
	);
}