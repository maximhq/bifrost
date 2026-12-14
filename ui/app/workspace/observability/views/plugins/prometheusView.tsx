import { getErrorMessage, useAppSelector, useUpdatePluginMutation } from "@/lib/store";
import { type SecretVar, PrometheusFormSchema } from "@/lib/types/schemas";
import { getExampleBaseUrl } from "@/lib/utils/port";
import { toOptionalSecretVarPayload } from "@/lib/utils/secretVarForm";
import { useMemo } from "react";
import { toast } from "sonner";
import { PrometheusFormFragment } from "../../fragments/prometheusFormFragment";
import { Trans, useTranslation } from "react-i18next";

interface PushGatewayConfig {
	enabled?: boolean;
	push_gateway_url?: string | SecretVar;
	job_name?: string;
	instance_id?: string;
	push_interval?: number;
	basic_auth?: {
		username?: string | SecretVar;
		password?: string | SecretVar;
	};
}

interface TelemetryConfig {
	metrics_enabled?: boolean;
	overhead_breakdown_enabled?: boolean;
	user_labels_enabled?: boolean;
	virtual_key_labels_enabled?: boolean;
	entity_label_types?: string[];
	push_gateway?: PushGatewayConfig;
}

interface PrometheusViewProps {
	onDelete?: () => void;
	isDeleting?: boolean;
}

export default function PrometheusView({ onDelete, isDeleting }: PrometheusViewProps) {
	const { t } = useTranslation("observability");
	const selectedPlugin = useAppSelector((state) => state.plugin.selectedPlugin);
	const currentConfig = useMemo(() => {
		const telemetryConfig = (selectedPlugin?.config as TelemetryConfig) ?? {};
		const pushGateway = telemetryConfig.push_gateway ?? {};
		const metricsEnabled = telemetryConfig.metrics_enabled ?? true;
		return {
			...pushGateway,
			metrics_enabled: metricsEnabled,
			overhead_breakdown_enabled: telemetryConfig.overhead_breakdown_enabled ?? false,
			user_labels_enabled: telemetryConfig.user_labels_enabled ?? false,
			virtual_key_labels_enabled: telemetryConfig.virtual_key_labels_enabled ?? false,
			entity_label_types: telemetryConfig.entity_label_types ?? [],
			push_gateway_enabled: pushGateway.enabled ?? false,
		};
	}, [selectedPlugin]);

	const [updatePlugin] = useUpdatePluginMutation();
	// Origin plus server.base_path, so the scrape target users copy is the one the proxy routes.
	const metricsEndpoint = `${getExampleBaseUrl()}/metrics`;

	const handlePrometheusConfigSave = (config: PrometheusFormSchema): Promise<void> => {
		return new Promise((resolve, reject) => {
			const pushGatewayConfig: PushGatewayConfig = {
				enabled: config.push_gateway_enabled,
				push_gateway_url: config.prometheus_config.push_gateway_url,
				job_name: config.prometheus_config.job_name,
				instance_id: config.prometheus_config.instance_id || undefined,
				push_interval: config.prometheus_config.push_interval,
			};

			const username = toOptionalSecretVarPayload(config.prometheus_config.basic_auth_username);
			const password = toOptionalSecretVarPayload(config.prometheus_config.basic_auth_password);
			if (username && password) {
				pushGatewayConfig.basic_auth = { username, password };
			}

			// Plugin stays loaded as long as the connector exists; the two inner
			// toggles independently control the /metrics endpoint and push gateway.
			updatePlugin({
				name: "telemetry",
				data: {
					enabled: true,
					config: {
						metrics_enabled: config.metrics_enabled,
						overhead_breakdown_enabled: config.overhead_breakdown_enabled,
						user_labels_enabled: config.user_labels_enabled,
						virtual_key_labels_enabled: config.virtual_key_labels_enabled,
						entity_label_types: config.entity_label_types,
						push_gateway: pushGatewayConfig,
					},
				},
			})
				.unwrap()
				.then(() => {
					resolve();
					toast.success(t("connectors.toast.prometheusUpdated"));
				})
				.catch((err) => {
					toast.error(t("connectors.toast.prometheusFailed"), {
						description: getErrorMessage(err),
					});
					reject(err);
				});
		});
	};

	return (
		<div className="flex w-full flex-col gap-4">
			<div className="flex w-full flex-col gap-3">
				<div className="text-muted-foreground mb-2 text-xs font-normal">
					<Trans t={t} i18nKey="connectors.prometheus.intro" components={{ code0: <code /> }} />
				</div>
				<PrometheusFormFragment
					onSave={handlePrometheusConfigSave}
					currentConfig={currentConfig}
					metricsEndpoint={metricsEndpoint}
					onDelete={onDelete}
					isDeleting={isDeleting}
				/>
			</div>
		</div>
	);
}