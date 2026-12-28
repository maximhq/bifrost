import { FieldLabel } from "@/app/workspace/complexity-router/views/formPrimitives";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { ModelSelector } from "@/components/ui/modelSelector";
import { ProviderSelector } from "@/components/ui/providerSelector";
import type { SafeguardsClassifier } from "@/lib/types/config";
import { useTranslation } from "react-i18next";

type Value = SafeguardsClassifier | null | undefined;

const emptyModel = { provider: "", model: "" };

// validThreshold accepts an unset threshold (the gateway default of 50) or a whole number from 1 to 100.
function validThreshold(threshold: number | null | undefined) {
	return threshold == null || (Number.isInteger(threshold) && threshold >= 1 && threshold <= 100);
}

// SafeguardThresholds are the client config's two review thresholds; null means 50.
export type SafeguardThresholds = { classifier?: number | null; reviewer?: number | null };

export function validThresholds(thresholds: SafeguardThresholds | undefined) {
	return !thresholds || (validThreshold(thresholds.classifier) && validThreshold(thresholds.reviewer));
}

export function completeClassifier(value: Value) {
	return !value || [value.classifier, value.reviewer].every(({ provider, model }) => /^[^/\s]+$/.test(provider) && /^\S+$/.test(model));
}

export function ClassifierFields({
	id,
	value,
	disabled,
	onChange,
	thresholds,
	onThresholdsChange,
}: {
	id: string;
	value: Value;
	disabled: boolean;
	onChange: (value: SafeguardsClassifier | null) => void;
	// The client-wide thresholds; omitted where only the models are set, as on a provider.
	thresholds?: SafeguardThresholds;
	onThresholdsChange?: (thresholds: SafeguardThresholds) => void;
}) {
	const { t } = useTranslation("config");
	function update(field: "classifier" | "reviewer", provider: string, model: string) {
		const next = { classifier: emptyModel, reviewer: emptyModel, ...value, [field]: { provider, model } };
		onChange(next.classifier.provider || next.reviewer.provider ? next : null);
	}
	function updateThreshold(field: "classifier" | "reviewer", text: string) {
		// An emptied field is null, so the save clears the stored threshold back to 50.
		onThresholdsChange?.({ ...thresholds, [field]: text.trim() === "" ? null : Number(text) });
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
			{thresholds && (
				<div className="grid gap-4 sm:grid-cols-2">
					{(["classifier", "reviewer"] as const).map((field) => {
						const inputId = `${id}-${field}-threshold`;
						return (
							<div key={field} className="space-y-2">
								<FieldLabel
									htmlFor={inputId}
									tooltip={t(field === "classifier" ? "clientSettings.classifierThresholdTip" : "clientSettings.reviewerThresholdTip")}
								>
									{t(field === "classifier" ? "clientSettings.classifierThreshold" : "clientSettings.reviewerThreshold")}
								</FieldLabel>
								<Input
									id={inputId}
									data-testid={inputId}
									type="number"
									inputMode="numeric"
									min={1}
									max={100}
									step={1}
									placeholder="50"
									className="font-mono"
									disabled={disabled}
									value={thresholds[field] ?? ""}
									onChange={(event) => updateThreshold(field, event.target.value)}
								/>
							</div>
						);
					})}
				</div>
			)}
			{!completeClassifier(value) && (
				<p role="status" className="text-muted-foreground text-sm">
					{t("clientSettings.incompleteClassifier")}
				</p>
			)}
			{!validThresholds(thresholds) && (
				<p role="status" className="text-muted-foreground text-sm">
					{t("clientSettings.invalidThreshold")}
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