import PageTitle from "@/components/pageTitle";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { SecretVarInput } from "@/components/ui/secretVarInput";
import { getErrorMessage, useForcePricingSyncMutation, useGetCoreConfigQuery, useUpdateCoreConfigMutation } from "@/lib/store";
import {
	DEFAULT_CAPABILITY_SCORES_SYNC_INTERVAL,
	DEFAULT_LIVE_MODELS_SYNC_INTERVAL,
	DefaultCoreConfig,
	LIVE_MODELS_SYNC_DISABLED,
	MIN_CAPABILITY_SCORES_SYNC_INTERVAL,
	MIN_LIVE_MODELS_SYNC_INTERVAL,
} from "@/lib/types/config";
import { SecretVar } from "@/lib/types/schemas";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { useEffect, useMemo } from "react";
import { Controller, useForm } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

interface ModelSettingsFormData {
	pricing_datasheet_url: string;
	pricing_sync_interval_hours: number;
	model_parameters_url: string;
	routing_chain_max_depth: number;
	/**
	 * Minutes rather than hours, unlike the pricing interval above: the useful
	 * range here starts well below an hour for anyone fronting a fast-moving
	 * upstream. 0 means the background refresh is off.
	 */
	live_models_sync_interval_minutes: number;
	/** Redacted as the server returns it; sent back unchanged, the server keeps the stored key. */
	artificial_analysis_api_key: SecretVar;
	capability_scores_sync_interval_hours: number;
}

const SECONDS_PER_MINUTE = 60;
const SECONDS_PER_HOUR = 3600;
const EMPTY_SECRET: SecretVar = { value: "", ref: "" };

/** Server seconds to form hours for the capability scores interval, unrounded so a save keeps the stored seconds. */
function toScoresHours(intervalSeconds: number | undefined): number {
	return (intervalSeconds ?? DEFAULT_CAPABILITY_SCORES_SYNC_INTERVAL) / SECONDS_PER_HOUR;
}

function sameSecret(a: SecretVar | undefined, b: SecretVar | undefined): boolean {
	return (a?.value ?? "") === (b?.value ?? "") && (a?.ref ?? "") === (b?.ref ?? "");
}

/** Server seconds to form minutes, falling back to the default when unset. */
function toSyncMinutes(intervalSeconds: number | undefined): number {
	if (intervalSeconds === LIVE_MODELS_SYNC_DISABLED) return 0;
	const effective = intervalSeconds ?? DEFAULT_LIVE_MODELS_SYNC_INTERVAL;
	return Math.round(effective / SECONDS_PER_MINUTE);
}

export default function ModelSettingsView() {
	const { t } = useTranslation("config");
	const hasSettingsUpdateAccess = useRbac(RbacResource.Settings, RbacOperation.Update);
	const { data: bifrostConfig } = useGetCoreConfigQuery({ fromDB: true });
	const frameworkConfig = bifrostConfig?.framework_config;
	const clientConfig = bifrostConfig?.client_config;
	const [updateCoreConfig, { isLoading }] = useUpdateCoreConfigMutation();
	const [forcePricingSync, { isLoading: isForceSyncing }] = useForcePricingSyncMutation();

	const {
		control,
		register,
		handleSubmit,
		formState: { errors, isDirty },
		reset,
		watch,
	} = useForm<ModelSettingsFormData>({
		defaultValues: {
			pricing_datasheet_url: "",
			pricing_sync_interval_hours: 24,
			model_parameters_url: "",
			routing_chain_max_depth: DefaultCoreConfig.routing_chain_max_depth,
			live_models_sync_interval_minutes: DEFAULT_LIVE_MODELS_SYNC_INTERVAL / SECONDS_PER_MINUTE,
			artificial_analysis_api_key: EMPTY_SECRET,
			capability_scores_sync_interval_hours: DEFAULT_CAPABILITY_SCORES_SYNC_INTERVAL / SECONDS_PER_HOUR,
		},
	});

	const formValues = watch();

	useEffect(() => {
		if (!bifrostConfig || isDirty) return;
		reset({
			pricing_datasheet_url: frameworkConfig?.pricing_url || "",
			pricing_sync_interval_hours: Math.round((frameworkConfig?.pricing_sync_interval ?? 0) / 3600) || 24,
			model_parameters_url: frameworkConfig?.model_parameters_url || "",
			routing_chain_max_depth: clientConfig?.routing_chain_max_depth ?? DefaultCoreConfig.routing_chain_max_depth,
			live_models_sync_interval_minutes: toSyncMinutes(frameworkConfig?.live_models_sync_interval),
			artificial_analysis_api_key: frameworkConfig?.artificial_analysis_api_key ?? EMPTY_SECRET,
			capability_scores_sync_interval_hours: toScoresHours(frameworkConfig?.capability_scores_sync_interval),
		});
	}, [
		frameworkConfig?.pricing_url,
		frameworkConfig?.pricing_sync_interval,
		frameworkConfig?.model_parameters_url,
		frameworkConfig?.live_models_sync_interval,
		frameworkConfig?.artificial_analysis_api_key,
		frameworkConfig?.capability_scores_sync_interval,
		clientConfig?.routing_chain_max_depth,
		isDirty,
		reset,
	]);

	const hasChanges = useMemo(() => {
		if (!bifrostConfig || !isDirty) return false;
		const serverUrl = frameworkConfig?.pricing_url || "";
		const serverInterval = Math.round((frameworkConfig?.pricing_sync_interval ?? 0) / 3600);
		const serverModelParamsUrl = frameworkConfig?.model_parameters_url || "";
		const serverDepth = clientConfig?.routing_chain_max_depth ?? DefaultCoreConfig.routing_chain_max_depth;
		const serverLiveModelsMinutes = toSyncMinutes(frameworkConfig?.live_models_sync_interval);
		return (
			formValues.pricing_datasheet_url !== serverUrl ||
			formValues.pricing_sync_interval_hours !== serverInterval ||
			formValues.model_parameters_url !== serverModelParamsUrl ||
			formValues.routing_chain_max_depth !== serverDepth ||
			formValues.live_models_sync_interval_minutes !== serverLiveModelsMinutes ||
			!sameSecret(formValues.artificial_analysis_api_key, frameworkConfig?.artificial_analysis_api_key) ||
			formValues.capability_scores_sync_interval_hours !== toScoresHours(frameworkConfig?.capability_scores_sync_interval)
		);
	}, [bifrostConfig, frameworkConfig, clientConfig, formValues, isDirty]);

	const onSubmit = async (data: ModelSettingsFormData) => {
		try {
			await updateCoreConfig({
				...bifrostConfig!,
				framework_config: {
					...frameworkConfig,
					id: bifrostConfig?.framework_config.id || 0,
					pricing_url: data.pricing_datasheet_url,
					pricing_sync_interval: data.pricing_sync_interval_hours * 3600,
					model_parameters_url: data.model_parameters_url,
					live_models_sync_interval: data.live_models_sync_interval_minutes * SECONDS_PER_MINUTE,
					artificial_analysis_api_key: data.artificial_analysis_api_key,
					capability_scores_sync_interval: Math.round(data.capability_scores_sync_interval_hours * SECONDS_PER_HOUR),
				},
				client_config: {
					...clientConfig!,
					routing_chain_max_depth: data.routing_chain_max_depth,
				},
			}).unwrap();
			toast.success(t("modelSettings.toastSaved"));
			reset(data);
		} catch (error) {
			toast.error(getErrorMessage(error));
		}
	};

	const handleForceSync = async () => {
		try {
			await forcePricingSync().unwrap();
			toast.success(t("modelSettings.toastSynced"));
		} catch (error) {
			toast.error(getErrorMessage(error));
		}
	};

	return (
		<div className="mx-auto w-full max-w-7xl space-y-4" data-testid="model-settings-view">
			<form onSubmit={handleSubmit(onSubmit)} className="space-y-4">
				<PageTitle title={t("modelSettings.title")}>{t("modelSettings.description")}</PageTitle>

				<div className="space-y-4">
					<div className="space-y-2 rounded-sm border p-4">
						<div className="space-y-0.5">
							<Label htmlFor="pricing-datasheet-url">{t("modelSettings.pricingUrl")}</Label>
							<p className="text-muted-foreground text-sm">{t("modelSettings.pricingUrlHelp")}</p>
						</div>
						<Input
							id="pricing-datasheet-url"
							type="text"
							placeholder="https://example.com/pricing.json"
							data-testid="pricing-datasheet-url-input"
							{...register("pricing_datasheet_url", {
								validate: {
									checkIfValidUrl: (value) => {
										if (!value) return true;
										return value.startsWith("http://") || value.startsWith("https://") || t("modelSettings.urlScheme");
									},
								},
							})}
							className={errors.pricing_datasheet_url ? "border-destructive" : ""}
						/>
						{errors.pricing_datasheet_url && <p className="text-destructive text-sm">{errors.pricing_datasheet_url.message}</p>}
					</div>

					<div className="space-y-2 rounded-sm border p-4">
						<div className="space-y-0.5">
							<Label htmlFor="model-parameters-url">{t("modelSettings.modelParamsUrl")}</Label>
							<p className="text-muted-foreground text-sm">{t("modelSettings.modelParamsUrlHelp")}</p>
						</div>
						<Input
							id="model-parameters-url"
							type="text"
							placeholder="https://example.com/model-parameters.json"
							data-testid="model-parameters-url-input"
							{...register("model_parameters_url", {
								validate: {
									checkIfValidUrl: (value) => {
										if (!value) return true;
										return value.startsWith("http://") || value.startsWith("https://") || t("modelSettings.urlScheme");
									},
								},
							})}
							className={errors.model_parameters_url ? "border-destructive" : ""}
						/>
						{errors.model_parameters_url && <p className="text-destructive text-sm">{errors.model_parameters_url.message}</p>}
					</div>

					{/* Pricing Sync Interval */}
					<div className="space-y-2 rounded-sm border p-4">
						<div className="space-y-0.5">
							<Label htmlFor="pricing-sync-interval">{t("modelSettings.pricingSyncInterval")}</Label>
							<p className="text-muted-foreground text-sm">{t("modelSettings.pricingSyncIntervalHelp")}</p>
						</div>
						<Input
							id="pricing-sync-interval"
							type="number"
							data-testid="pricing-sync-interval-input"
							className={errors.pricing_sync_interval_hours ? "border-destructive" : ""}
							{...register("pricing_sync_interval_hours", {
								required: t("modelSettings.pricingSyncRequired"),
								min: { value: 1, message: t("modelSettings.pricingSyncMin") },
								max: { value: 8760, message: t("modelSettings.pricingSyncMax") },
								valueAsNumber: true,
							})}
						/>
						{errors.pricing_sync_interval_hours && <p className="text-destructive text-sm">{errors.pricing_sync_interval_hours.message}</p>}
					</div>

					{/* Model Discovery Interval */}
					<div className="space-y-2 rounded-sm border p-4">
						<div className="space-y-0.5">
							<Label htmlFor="live-models-sync-interval">{t("modelSettings.modelDiscoveryInterval")}</Label>
							<p className="text-muted-foreground text-sm">{t("modelSettings.modelDiscoveryIntervalHelp")}</p>
						</div>
						<Input
							id="live-models-sync-interval"
							type="number"
							data-testid="live-models-sync-interval-input"
							className={errors.live_models_sync_interval_minutes ? "border-destructive" : ""}
							{...register("live_models_sync_interval_minutes", {
								required: t("modelSettings.discoveryRequired"),
								validate: (value) => {
									if (value === 0) return true;
									if (value < MIN_LIVE_MODELS_SYNC_INTERVAL / SECONDS_PER_MINUTE) {
										return t("modelSettings.discoveryMin", { min: MIN_LIVE_MODELS_SYNC_INTERVAL / SECONDS_PER_MINUTE });
									}
									if (value > 1440) return t("modelSettings.discoveryMax");
									return true;
								},
								valueAsNumber: true,
							})}
						/>
						{errors.live_models_sync_interval_minutes && (
							<p className="text-destructive text-sm">{errors.live_models_sync_interval_minutes.message}</p>
						)}
						{formValues.live_models_sync_interval_minutes === 0 && !errors.live_models_sync_interval_minutes && (
							<p className="text-muted-foreground text-sm">{t("modelSettings.modelDiscoveryOffHelp")}</p>
						)}
					</div>

					{/* Capability scores */}
					<div className="space-y-2 rounded-sm border p-4">
						<div className="space-y-0.5">
							<Label htmlFor="artificial-analysis-api-key">{t("modelSettings.capabilityScoresKey")}</Label>
							<p className="text-muted-foreground text-sm">{t("modelSettings.capabilityScoresKeyHelp")}</p>
						</div>
						<Controller
							control={control}
							name="artificial_analysis_api_key"
							render={({ field }) => (
								<SecretVarInput
									id="artificial-analysis-api-key"
									data-testid="artificial-analysis-api-key-input"
									placeholder="env.ARTIFICIAL_ANALYSIS_API_KEY"
									value={field.value}
									onChange={field.onChange}
								/>
							)}
						/>
					</div>

					<div className="space-y-2 rounded-sm border p-4">
						<div className="space-y-0.5">
							<Label htmlFor="capability-scores-sync-interval">{t("modelSettings.capabilityScoresInterval")}</Label>
							<p className="text-muted-foreground text-sm">{t("modelSettings.capabilityScoresIntervalHelp")}</p>
						</div>
						<Input
							id="capability-scores-sync-interval"
							type="number"
							step="any"
							data-testid="capability-scores-sync-interval-input"
							className={errors.capability_scores_sync_interval_hours ? "border-destructive" : ""}
							{...register("capability_scores_sync_interval_hours", {
								required: t("modelSettings.capabilityScoresIntervalRequired"),
								min: { value: MIN_CAPABILITY_SCORES_SYNC_INTERVAL / SECONDS_PER_HOUR, message: t("modelSettings.pricingSyncMin") },
								max: { value: 8760, message: t("modelSettings.pricingSyncMax") },
								valueAsNumber: true,
							})}
						/>
						{errors.capability_scores_sync_interval_hours && (
							<p className="text-destructive text-sm">{errors.capability_scores_sync_interval_hours.message}</p>
						)}
					</div>

					<div className="flex items-center justify-between rounded-sm border p-4">
						<div className="space-y-0.5">
							<Label htmlFor="routing-chain-max-depth">{t("modelSettings.routingChainMaxDepth")}</Label>
							<p className="text-muted-foreground text-sm">{t("modelSettings.routingChainMaxDepthHelp")}</p>
						</div>
						<Input
							id="routing-chain-max-depth"
							type="number"
							className={`w-24 ${errors.routing_chain_max_depth ? "border-destructive" : ""}`}
							data-testid="routing-chain-max-depth-input"
							{...register("routing_chain_max_depth", {
								required: t("modelSettings.routingDepthRequired"),
								min: { value: 1, message: t("modelSettings.routingDepthMin") },
								max: { value: 100, message: t("modelSettings.routingDepthMax") },
								valueAsNumber: true,
							})}
						/>
					</div>
					{errors.routing_chain_max_depth && <p className="text-destructive text-sm">{errors.routing_chain_max_depth.message}</p>}
				</div>

				<div className="bg-card sticky bottom-0 flex justify-end gap-2 py-2">
					<Button
						variant="outline"
						type="button"
						onClick={handleForceSync}
						disabled={isForceSyncing || isLoading || hasChanges || !hasSettingsUpdateAccess}
						data-testid="pricing-force-sync-btn"
					>
						{isForceSyncing ? t("modelSettings.syncing") : t("modelSettings.forceSync")}
					</Button>
					<Button type="submit" disabled={!hasChanges || isLoading || !hasSettingsUpdateAccess} data-testid="model-settings-save-btn">
						{isLoading ? t("saving") : t("saveChanges")}
					</Button>
				</div>
			</form>
		</div>
	);
}