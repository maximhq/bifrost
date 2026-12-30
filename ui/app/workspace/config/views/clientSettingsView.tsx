import BetaBadge from "@/components/betaBadge";
import { LanguageSelect } from "@/components/language-switcher";
import PageTitle from "@/components/pageTitle";
import { Accordion, AccordionContent, AccordionItem, AccordionTrigger } from "@/components/ui/accordion";
import { Button } from "@/components/ui/button";
import { ClassifierFields, completeClassifier, validThresholds } from "@/components/classifierFields";
import { Input } from "@/components/ui/input";
import { SecretVarInput } from "@/components/ui/secretVarInput";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { getErrorMessage, useGetCoreConfigQuery, useGetDroppedRequestsQuery, useUpdateCoreConfigMutation } from "@/lib/store";
import { CoreConfig, DefaultCoreConfig, DefaultGlobalHeaderFilterConfig, GlobalHeaderFilterConfig } from "@/lib/types/config";
import { bifrostUrlSchema, openAPIUrlSchema, SecretVar } from "@/lib/types/schemas";
import { cn } from "@/lib/utils";
import { secretVarEquals } from "@/lib/utils/secretVarForm";
import LargePayloadSettingsFragment from "@enterprise/components/large-payload/largePayloadSettingsFragment";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { useGetLargePayloadConfigQuery, useUpdateLargePayloadConfigMutation } from "@enterprise/lib/store/apis/largePayloadApi";
import { DefaultLargePayloadConfig, LargePayloadConfig } from "@enterprise/lib/types/largePayload";
import { Info, Plus, X } from "lucide-react";
import { useCallback, useEffect, useMemo, useState } from "react";
import { Trans, useTranslation } from "react-i18next";
import { toast } from "sonner";
import UserAgentMappingsView from "./userAgentMappingsView";

// Security headers that cannot be configured in allowlist/denylist
// These headers are always blocked for security reasons regardless of configuration
const SECURITY_HEADERS = [
	"proxy-authorization",
	"cookie",
	"host",
	"content-length",
	"connection",
	"transfer-encoding",
	"x-api-key",
	"x-goog-api-key",
	"x-bf-api-key",
	"x-bf-vk",
];

// Helper to check if a header is a security header
function isSecurityHeader(header: string): boolean {
	const h = header.toLowerCase().trim();
	// Wildcard patterns are not literal security headers
	if (h.includes("*")) return false;
	return SECURITY_HEADERS.includes(h);
}

// Helper to compare header filter configs
function headerFilterConfigEqual(a?: GlobalHeaderFilterConfig, b?: GlobalHeaderFilterConfig): boolean {
	const aAllowlist = a?.allowlist || [];
	const bAllowlist = b?.allowlist || [];
	const aDenylist = a?.denylist || [];
	const bDenylist = b?.denylist || [];

	if (aAllowlist.length !== bAllowlist.length || aDenylist.length !== bDenylist.length) {
		return false;
	}

	return aAllowlist.every((v, i) => v === bAllowlist[i]) && aDenylist.every((v, i) => v === bDenylist[i]);
}

// Helper to compare large payload configs
function largePayloadConfigEqual(a: LargePayloadConfig, b: LargePayloadConfig): boolean {
	return (
		a.enabled === b.enabled &&
		a.request_threshold_bytes === b.request_threshold_bytes &&
		a.response_threshold_bytes === b.response_threshold_bytes &&
		a.prefetch_size_bytes === b.prefetch_size_bytes &&
		a.max_payload_bytes === b.max_payload_bytes &&
		a.truncated_log_bytes === b.truncated_log_bytes
	);
}

export default function ClientSettingsView() {
	const { t } = useTranslation("config");
	const { t: tCommon } = useTranslation("common");
	const hasSettingsUpdateAccess = useRbac(RbacResource.Settings, RbacOperation.Update);
	const [droppedRequests, setDroppedRequests] = useState<number>(0);
	const { data: droppedRequestsData } = useGetDroppedRequestsQuery();
	const { data: bifrostConfig, isLoading: isCoreConfigLoading } = useGetCoreConfigQuery({ fromDB: true });
	const config = bifrostConfig?.client_config;
	const [updateCoreConfig, { isLoading: isSavingCoreConfig }] = useUpdateCoreConfigMutation();
	const [localConfig, setLocalConfig] = useState<CoreConfig>(DefaultCoreConfig);
	// openapi_url lives in the framework config; it is edited here with the client config.
	const storedOpenAPIURL = bifrostConfig?.framework_config?.openapi_url ?? "";
	const [openAPIURL, setOpenAPIURL] = useState(storedOpenAPIURL);

	// Large payload config state
	const { data: serverLargePayloadConfig, isLoading: isLargePayloadConfigLoading } = useGetLargePayloadConfigQuery();
	const [updateLargePayloadConfig, { isLoading: isSavingLargePayload }] = useUpdateLargePayloadConfigMutation();
	const [localLargePayloadConfig, setLocalLargePayloadConfig] = useState<LargePayloadConfig>(DefaultLargePayloadConfig);

	const isQueriesLoading = isCoreConfigLoading || isLargePayloadConfigLoading;
	const isLoading = isSavingCoreConfig || isSavingLargePayload;

	useEffect(() => {
		if (droppedRequestsData) {
			setDroppedRequests(droppedRequestsData.dropped_requests);
		}
	}, [droppedRequestsData]);

	useEffect(() => {
		if (config) {
			setLocalConfig({
				...config,
				header_filter_config: config.header_filter_config || DefaultGlobalHeaderFilterConfig,
			});
		}
	}, [config]);

	useEffect(() => {
		setOpenAPIURL(storedOpenAPIURL);
	}, [storedOpenAPIURL]);

	useEffect(() => {
		if (serverLargePayloadConfig) {
			setLocalLargePayloadConfig(serverLargePayloadConfig);
		}
	}, [serverLargePayloadConfig]);

	const hasCoreConfigChanges = useMemo(() => {
		if (!config) return false;
		return (
			localConfig.drop_excess_requests !== config.drop_excess_requests ||
			localConfig.disable_db_pings_in_health !== config.disable_db_pings_in_health ||
			localConfig.dump_errors_in_console_logs !== config.dump_errors_in_console_logs ||
			!!localConfig.disable_bifrost_user_agent !== !!config.disable_bifrost_user_agent ||
			localConfig.async_job_result_ttl !== config.async_job_result_ttl ||
			JSON.stringify(localConfig.safeguards_classifier ?? null) !== JSON.stringify(config.safeguards_classifier ?? null) ||
			(localConfig.safeguards_classifier_threshold ?? null) !== (config.safeguards_classifier_threshold ?? null) ||
			(localConfig.safeguards_reviewer_threshold ?? null) !== (config.safeguards_reviewer_threshold ?? null) ||
			(localConfig.extra_fields_placement ?? "body") !== (config.extra_fields_placement ?? "body") ||
			!secretVarEquals(localConfig.bifrost_url, config.bifrost_url) ||
			openAPIURL.trim() !== storedOpenAPIURL ||
			!headerFilterConfigEqual(localConfig.header_filter_config, config.header_filter_config)
		);
	}, [config, localConfig, openAPIURL, storedOpenAPIURL]);

	const hasLargePayloadChanges = useMemo(() => {
		const baseline = serverLargePayloadConfig ?? DefaultLargePayloadConfig;
		return !largePayloadConfigEqual(localLargePayloadConfig, baseline);
	}, [serverLargePayloadConfig, localLargePayloadConfig]);

	const hasChanges = hasCoreConfigChanges || hasLargePayloadChanges;

	// Detect security headers in allowlist/denylist
	const invalidSecurityHeaders = useMemo(() => {
		const allowlist = localConfig.header_filter_config?.allowlist || [];
		const denylist = localConfig.header_filter_config?.denylist || [];
		const invalidInAllowlist = allowlist.filter((h) => h && isSecurityHeader(h));
		const invalidInDenylist = denylist.filter((h) => h && isSecurityHeader(h));
		return [...new Set([...invalidInAllowlist, ...invalidInDenylist])];
	}, [localConfig.header_filter_config]);

	const hasSecurityHeaderError = invalidSecurityHeaders.length > 0;

	// Checked on every render, not memoized, so a message follows a language switch.
	const bifrostURLCheck = localConfig.bifrost_url ? bifrostUrlSchema.safeParse(localConfig.bifrost_url) : undefined;
	const bifrostURLError = bifrostURLCheck && !bifrostURLCheck.success ? bifrostURLCheck.error.issues[0]?.message : undefined;
	const openAPIURLCheck = openAPIUrlSchema.safeParse(openAPIURL);
	const openAPIURLError = openAPIURLCheck.success ? undefined : openAPIURLCheck.error.issues[0]?.message;
	const hasURLError = !!bifrostURLError || !!openAPIURLError;

	const handleConfigChange = useCallback((field: keyof CoreConfig, value: boolean | number | string[] | GlobalHeaderFilterConfig) => {
		setLocalConfig((prev) => ({ ...prev, [field]: value }));
	}, []);

	const handleLargePayloadConfigChange = useCallback((newConfig: LargePayloadConfig) => {
		setLocalLargePayloadConfig(newConfig);
	}, []);

	const handleSave = useCallback(async () => {
		// Defense in depth - don't save if security headers are present
		if (hasSecurityHeaderError) {
			return;
		}
		// The errors are shown beside their inputs.
		if (hasURLError) {
			return;
		}

		// Validate large payload config if it has changes
		if (hasLargePayloadChanges) {
			const minBytes = 1024;
			if (
				localLargePayloadConfig.request_threshold_bytes < minBytes ||
				localLargePayloadConfig.response_threshold_bytes < minBytes ||
				localLargePayloadConfig.prefetch_size_bytes < minBytes ||
				localLargePayloadConfig.max_payload_bytes < minBytes ||
				localLargePayloadConfig.truncated_log_bytes < minBytes
			) {
				toast.error(t("clientSettings.toastMinBytes"));
				return;
			}
			if (localLargePayloadConfig.max_payload_bytes < localLargePayloadConfig.request_threshold_bytes) {
				toast.error(t("clientSettings.toastMaxVsRequest"));
				return;
			}
			if (localLargePayloadConfig.max_payload_bytes < localLargePayloadConfig.response_threshold_bytes) {
				toast.error(t("clientSettings.toastMaxVsResponse"));
				return;
			}
		}

		let coreConfigSaved = false;
		let largePayloadSaved = false;
		// Turning large payload optimization on or off applies at the next restart; its sizes apply at once.
		const largePayloadToggled = localLargePayloadConfig.enabled !== (serverLargePayloadConfig ?? DefaultLargePayloadConfig).enabled;

		// Save core config if changed
		if (hasCoreConfigChanges) {
			if (!bifrostConfig) {
				toast.error(t("configNotLoadedRefresh"));
				return;
			}
			// Clean up empty strings from header filter config
			const cleanedConfig = {
				...localConfig,
				header_filter_config: {
					allowlist: (localConfig.header_filter_config?.allowlist || []).filter((h) => h && h.trim().length > 0),
					denylist: (localConfig.header_filter_config?.denylist || []).filter((h) => h && h.trim().length > 0),
				},
			};

			try {
				await updateCoreConfig({
					...bifrostConfig!,
					client_config: cleanedConfig,
					framework_config: { ...bifrostConfig.framework_config, openapi_url: openAPIURL.trim() },
				}).unwrap();
				coreConfigSaved = true;
			} catch (error) {
				toast.error(
					t("clientSettings.toastSaveClientFailed", {
						error: getErrorMessage(error),
					}),
				);
			}
		}

		// Save large payload config if changed
		if (hasLargePayloadChanges) {
			try {
				await updateLargePayloadConfig(localLargePayloadConfig).unwrap();
				largePayloadSaved = true;
			} catch (error) {
				toast.error(
					t("clientSettings.toastSaveLargePayloadFailed", {
						error: getErrorMessage(error),
					}),
				);
			}
		}

		if (coreConfigSaved || largePayloadSaved) {
			if (largePayloadSaved && largePayloadToggled) {
				toast.success(t("clientSettings.toastSavedWithRestart"));
			} else {
				toast.success(t("clientSettings.toastSaved"));
			}
		}
	}, [
		bifrostConfig,
		hasSecurityHeaderError,
		hasURLError,
		hasCoreConfigChanges,
		hasLargePayloadChanges,
		localConfig,
		localLargePayloadConfig,
		openAPIURL,
		serverLargePayloadConfig,
		t,
		updateCoreConfig,
		updateLargePayloadConfig,
	]);

	// Header filter list handlers
	const handleAddAllowlistHeader = useCallback(() => {
		setLocalConfig((prev) => ({
			...prev,
			header_filter_config: {
				...prev.header_filter_config,
				allowlist: [...(prev.header_filter_config?.allowlist || []), ""],
			},
		}));
	}, []);

	const handleRemoveAllowlistHeader = useCallback((index: number) => {
		setLocalConfig((prev) => ({
			...prev,
			header_filter_config: {
				...prev.header_filter_config,
				allowlist: (prev.header_filter_config?.allowlist || []).filter((_, i) => i !== index),
			},
		}));
	}, []);

	const handleAllowlistChange = useCallback((index: number, value: string) => {
		const lowerValue = value.toLowerCase();
		setLocalConfig((prev) => ({
			...prev,
			header_filter_config: {
				...prev.header_filter_config,
				allowlist: (prev.header_filter_config?.allowlist || []).map((h, i) => (i === index ? lowerValue : h)),
			},
		}));
	}, []);

	const handleAddDenylistHeader = useCallback(() => {
		setLocalConfig((prev) => ({
			...prev,
			header_filter_config: {
				...prev.header_filter_config,
				denylist: [...(prev.header_filter_config?.denylist || []), ""],
			},
		}));
	}, []);

	const handleRemoveDenylistHeader = useCallback((index: number) => {
		setLocalConfig((prev) => ({
			...prev,
			header_filter_config: {
				...prev.header_filter_config,
				denylist: (prev.header_filter_config?.denylist || []).filter((_, i) => i !== index),
			},
		}));
	}, []);

	const handleDenylistChange = useCallback((index: number, value: string) => {
		const lowerValue = value.toLowerCase();
		setLocalConfig((prev) => ({
			...prev,
			header_filter_config: {
				...prev.header_filter_config,
				denylist: (prev.header_filter_config?.denylist || []).map((h, i) => (i === index ? lowerValue : h)),
			},
		}));
	}, []);

	return (
		<div className="mx-auto w-full max-w-4xl space-y-6">
			<PageTitle title={t("clientSettings.title")}>{t("clientSettings.description")}</PageTitle>

			<div className="space-y-4">
				{/* Language: per-browser preference, applied immediately (not part of Save) */}
				<div className="flex flex-col items-start gap-2 sm:flex-row sm:items-center sm:justify-between">
					<div className="space-y-0.5">
						<label htmlFor="client-settings-language" className="flex items-center gap-2 text-sm font-medium">
							{tCommon("language")}
							<BetaBadge />
						</label>
						<p className="text-muted-foreground text-sm">{t("clientSettings.languageHelp")}</p>
					</div>
					<LanguageSelect id="client-settings-language" />
				</div>

				{/* Drop Excess Requests */}
				<div className="flex items-center justify-between space-x-2">
					<div className="space-y-0.5">
						<label htmlFor="drop-excess-requests" className="text-sm font-medium">
							{t("clientSettings.dropExcessRequests")}
						</label>
						<p className="text-muted-foreground text-sm">
							{t("clientSettings.dropExcessRequestsHelp")}{" "}
							{localConfig.drop_excess_requests && droppedRequests > 0 ? (
								<span>
									{t("clientSettings.droppedRequests", {
										count: droppedRequests,
									})}
								</span>
							) : (
								<></>
							)}
						</p>
					</div>
					<Switch
						id="drop-excess-requests"
						size="md"
						checked={localConfig.drop_excess_requests}
						onCheckedChange={(checked) => handleConfigChange("drop_excess_requests", checked)}
						disabled={!hasSettingsUpdateAccess}
					/>
				</div>

				{/* Disable DB Pings in Health */}
				<div className="flex items-center justify-between space-x-2">
					<div className="space-y-0.5">
						<label htmlFor="disable-db-pings-in-health" className="text-sm font-medium">
							{t("clientSettings.disableDbPings")}
						</label>
						<p className="text-muted-foreground text-sm">{t("clientSettings.disableDbPingsHelp")}</p>
					</div>
					<Switch
						id="disable-db-pings-in-health"
						size="md"
						checked={localConfig.disable_db_pings_in_health}
						onCheckedChange={(checked) => handleConfigChange("disable_db_pings_in_health", checked)}
						disabled={!hasSettingsUpdateAccess}
					/>
				</div>

				{/* Dump Errors in Console Logs */}
				<div className="flex items-center justify-between space-x-2">
					<div className="space-y-0.5">
						<label htmlFor="dump-errors-in-console-logs" className="text-sm font-medium">
							{t("clientSettings.dumpErrors")}
						</label>
						<p className="text-muted-foreground text-sm">{t("clientSettings.dumpErrorsHelp")}</p>
					</div>
					<Switch
						id="dump-errors-in-console-logs"
						data-testid="client-settings-dump-errors-switch"
						size="md"
						checked={localConfig.dump_errors_in_console_logs}
						onCheckedChange={(checked) => handleConfigChange("dump_errors_in_console_logs", checked)}
						disabled={!hasSettingsUpdateAccess}
					/>
				</div>
				<ClassifierFields
					id="client-settings"
					value={localConfig.safeguards_classifier}
					disabled={!hasSettingsUpdateAccess}
					onChange={(value) => setLocalConfig((prev) => ({ ...prev, safeguards_classifier: value }))}
					thresholds={{ classifier: localConfig.safeguards_classifier_threshold, reviewer: localConfig.safeguards_reviewer_threshold }}
					onThresholdsChange={({ classifier, reviewer }) =>
						setLocalConfig((prev) => ({ ...prev, safeguards_classifier_threshold: classifier, safeguards_reviewer_threshold: reviewer }))
					}
				/>

				{/* Bifrost User-Agent */}
				<div className="flex items-center justify-between space-x-2">
					<div className="space-y-0.5">
						<label htmlFor="bifrost-user-agent" className="text-sm font-medium">
							{t("clientSettings.bifrostUserAgent")}
						</label>
						<p className="text-muted-foreground text-sm">
							<Trans t={t} i18nKey="clientSettings.bifrostUserAgentHelp" shouldUnescape components={{ code: <code /> }} />
						</p>
					</div>
					<Switch
						id="bifrost-user-agent"
						data-testid="client-settings-bifrost-user-agent-switch"
						size="md"
						checked={!localConfig.disable_bifrost_user_agent}
						onCheckedChange={(checked) => handleConfigChange("disable_bifrost_user_agent", !checked)}
						disabled={!hasSettingsUpdateAccess}
					/>
				</div>
				{/* Extra Fields Placement */}
				<div className="flex flex-col items-start gap-2 sm:flex-row sm:items-center sm:justify-between">
					<div className="space-y-0.5">
						<label htmlFor="extra-fields-placement" className="text-sm font-medium">
							{t("clientSettings.extraFieldsPlacement")}
						</label>
						<p className="text-muted-foreground text-sm">
							<Trans t={t} i18nKey="clientSettings.extraFieldsPlacementHelp" components={{ b: <b /> }} />
						</p>
						{(localConfig.extra_fields_placement ?? "body") === "headers" && (
							<p className="text-muted-foreground text-sm" data-testid="client-settings-extra-fields-placement-dropped-note">
								{t("clientSettings.extraFieldsPlacementDroppedNote")}
							</p>
						)}
					</div>
					<Select
						value={localConfig.extra_fields_placement ?? "body"}
						onValueChange={(value) =>
							setLocalConfig((prev) => ({ ...prev, extra_fields_placement: value as CoreConfig["extra_fields_placement"] }))
						}
						disabled={!hasSettingsUpdateAccess}
					>
						<SelectTrigger
							id="extra-fields-placement"
							data-testid="client-settings-extra-fields-placement-select"
							className="w-full shrink-0 sm:w-[140px]"
						>
							<SelectValue />
						</SelectTrigger>
						<SelectContent>
							<SelectItem value="body" data-testid="client-settings-extra-fields-placement-option-body">
								{t("clientSettings.extraFieldsBody")}
							</SelectItem>
							<SelectItem value="headers" data-testid="client-settings-extra-fields-placement-option-headers">
								{t("clientSettings.extraFieldsHeaders")}
							</SelectItem>
						</SelectContent>
					</Select>
				</div>

				{/* Async Job Result TTL */}
				<div className="flex flex-col items-start gap-2 sm:flex-row sm:items-center sm:justify-between">
					<div className="space-y-0.5">
						<label htmlFor="async-job-result-ttl" className="text-sm font-medium">
							{t("clientSettings.asyncJobTtl")}
						</label>
						<p className="text-muted-foreground text-sm">{t("clientSettings.asyncJobTtlHelp")}</p>
					</div>
					<Input
						id="async-job-result-ttl"
						type="number"
						min={1}
						className="w-32 shrink-0"
						value={localConfig.async_job_result_ttl}
						onChange={(e) => handleConfigChange("async_job_result_ttl", parseInt(e.target.value) || 0)}
						disabled={!hasSettingsUpdateAccess}
						data-testid="client-settings-async-job-result-ttl-input"
					/>
				</div>
			</div>

			{/* Bifrost URL */}
			<div className="space-y-2 rounded-sm border p-4" data-testid="client-settings-bifrost-url">
				<label htmlFor="bifrost-url" className="text-sm font-medium">
					{t("clientSettings.bifrostUrl")}
				</label>
				<p className="text-muted-foreground text-sm">
					<Trans t={t} i18nKey="clientSettings.bifrostUrlHelp" components={{ code0: <code className="text-xs" /> }} />
				</p>
				<SecretVarInput
					id="bifrost-url"
					data-testid="client-settings-bifrost-url-input"
					placeholder={t("clientSettings.bifrostUrlPlaceholder")}
					value={localConfig.bifrost_url}
					onChange={(value: SecretVar) => setLocalConfig((prev) => ({ ...prev, bifrost_url: value }))}
					disabled={!hasSettingsUpdateAccess}
					aria-invalid={!!bifrostURLError}
					aria-describedby={bifrostURLError ? "bifrost-url-error" : undefined}
				/>
				{bifrostURLError && (
					<p id="bifrost-url-error" className="text-destructive text-sm" data-testid="client-settings-bifrost-url-error">
						{bifrostURLError}
					</p>
				)}
			</div>

			{/* OpenAPI URL: the spec /v1/mcp builds its tools from (framework config) */}
			<div className="space-y-2 rounded-sm border p-4" data-testid="client-settings-openapi-url">
				<label htmlFor="openapi-url" className="text-sm font-medium">
					{t("clientSettings.openapiUrl")}
				</label>
				<p className="text-muted-foreground text-sm">
					<Trans t={t} i18nKey="clientSettings.openapiUrlHelp" components={{ code0: <code className="text-xs" /> }} />
				</p>
				<Input
					id="openapi-url"
					data-testid="client-settings-openapi-url-input"
					placeholder={t("clientSettings.openapiUrlPlaceholder")}
					value={openAPIURL}
					onChange={(e) => setOpenAPIURL(e.target.value)}
					disabled={!hasSettingsUpdateAccess}
					aria-invalid={!!openAPIURLError}
					aria-describedby={openAPIURLError ? "openapi-url-error" : undefined}
				/>
				{openAPIURLError && (
					<p id="openapi-url-error" className="text-destructive text-sm" data-testid="client-settings-openapi-url-error">
						{openAPIURLError}
					</p>
				)}
			</div>

			<UserAgentMappingsView disabled={isLoading || !hasSettingsUpdateAccess} />

			{/* Header Filter Section */}
			<div className="space-y-4">
				<div>
					<h3 className="text-lg font-semibold tracking-tight">{t("clientSettings.headerForwarding")}</h3>
					<p className="text-muted-foreground text-sm">{t("clientSettings.headerForwardingHelp")}</p>
				</div>

				<Accordion type="multiple" className="w-full rounded-sm border px-4">
					<AccordionItem value="about-extra-headers">
						<AccordionTrigger>
							<span className="flex items-center gap-2">
								<Info className="h-4 w-4" />
								{t("clientSettings.aboutHeaderForwarding")}
							</span>
						</AccordionTrigger>
						<AccordionContent className="space-y-3">
							<div>
								<p className="mb-2 font-medium">{t("clientSettings.twoWays")}</p>
								<ul className="text-muted-foreground list-inside list-disc space-y-1 text-sm">
									<li>
										<Trans
											t={t}
											i18nKey="clientSettings.prefixedHeaders"
											components={{
												span0: <span className="font-medium" />,
												code1: <code className="bg-muted rounded px-1 py-0.5 font-mono text-xs" />,
												code2: <code className="bg-muted rounded px-1 py-0.5 font-mono text-xs" />,
												code3: <code className="bg-muted rounded px-1 py-0.5 font-mono text-xs" />,
											}}
										/>
									</li>
									<li>
										<Trans
											t={t}
											i18nKey="clientSettings.directHeaders"
											components={{
												span0: <span className="font-medium" />,
												code1: <code className="bg-muted rounded px-1 py-0.5 font-mono text-xs" />,
											}}
										/>
									</li>
								</ul>
							</div>
							<div>
								<p className="mb-2 font-medium">{t("clientSettings.howListsWork")}</p>
								<ul className="text-muted-foreground list-inside list-disc space-y-1 text-sm">
									<li>
										<Trans
											t={t}
											i18nKey="clientSettings.emptyAllowlist"
											components={{
												span0: <span className="font-medium" />,
												code1: <code className="bg-muted rounded px-1 py-0.5 font-mono text-xs" />,
											}}
										/>
									</li>
									<li>
										<Trans t={t} i18nKey="clientSettings.configuredAllowlist" components={{ span0: <span className="font-medium" /> }} />
									</li>
									<li>
										<Trans t={t} i18nKey="clientSettings.denylistRules" components={{ span0: <span className="font-medium" /> }} />
									</li>
									<li>
										<Trans
											t={t}
											i18nKey="clientSettings.wildcardRules"
											components={{
												span0: <span className="font-medium" />,
												code1: <code className="bg-muted rounded px-1 py-0.5 font-mono text-xs" />,
												code2: <code className="bg-muted rounded px-1 py-0.5 font-mono text-xs" />,
												code3: <code className="bg-muted rounded px-1 py-0.5 font-mono text-xs" />,
												code4: <code className="bg-muted rounded px-1 py-0.5 font-mono text-xs" />,
											}}
										/>
									</li>
								</ul>
							</div>
							<div>
								<p className="mb-2 font-medium">{t("clientSettings.important")}</p>
								<ul className="text-muted-foreground list-inside list-disc space-y-1 text-sm">
									<li>
										<Trans
											t={t}
											i18nKey="clientSettings.headerNames"
											components={{
												span0: <span className="font-medium" />,
												code1: <code className="bg-muted rounded px-1 py-0.5 font-mono text-xs" />,
											}}
										/>
									</li>
									<li>
										<Trans
											t={t}
											i18nKey="clientSettings.allowlistExample"
											components={{
												code0: <code className="bg-muted rounded px-1 py-0.5 font-mono text-xs" />,
												code1: <code className="bg-muted rounded px-1 py-0.5 font-mono text-xs" />,
												code2: <code className="bg-muted rounded px-1 py-0.5 font-mono text-xs" />,
											}}
										/>
									</li>
								</ul>
							</div>
						</AccordionContent>
					</AccordionItem>

					<AccordionItem value="security-note">
						<AccordionTrigger>
							<span className="flex items-center gap-2">
								<Info className="h-4 w-4" />
								{t("clientSettings.securityNote")}
							</span>
						</AccordionTrigger>
						<AccordionContent>
							<p className="text-sm">{t("clientSettings.securityNoteBody")}</p>
							<p className="text-muted-foreground mt-1 font-mono text-xs">{SECURITY_HEADERS.join(", ")}</p>
						</AccordionContent>
					</AccordionItem>
				</Accordion>

				{/* Allowlist Section */}
				<div className="space-y-3">
					<div className="space-y-1">
						<h4 className="text-sm font-medium">{t("clientSettings.allowlist")}</h4>
						<p className="text-muted-foreground text-xs">
							<Trans
								t={t}
								i18nKey="clientSettings.allowlistHelp"
								components={{
									code0: <code className="bg-muted rounded px-1 font-mono" />,
								}}
							/>
						</p>
					</div>

					<div className="space-y-2">
						{(localConfig.header_filter_config?.allowlist || []).map((header, index) => (
							<div key={index} className="flex items-center gap-2">
								<Input
									placeholder={t("clientSettings.allowlistPlaceholder")}
									data-testid="header-filter-allowlist-input"
									className={cn(
										"font-mono lowercase",
										isSecurityHeader(header) &&
											"border-destructive focus:border-destructive focus-visible:border-destructive focus-visible:ring-destructive/50",
									)}
									value={header}
									onChange={(e) => handleAllowlistChange(index, e.target.value)}
									disabled={!hasSettingsUpdateAccess}
								/>
								<Button
									type="button"
									variant="ghost"
									size="icon"
									onClick={() => handleRemoveAllowlistHeader(index)}
									className="text-muted-foreground hover:text-destructive"
									disabled={!hasSettingsUpdateAccess}
								>
									<X className="h-4 w-4" />
								</Button>
							</div>
						))}
						<Button type="button" variant="outline" size="sm" onClick={handleAddAllowlistHeader} disabled={!hasSettingsUpdateAccess}>
							<Plus className="mr-2 h-4 w-4" />
							{t("addHeader")}
						</Button>
					</div>
				</div>

				{/* Denylist Section */}
				<div className="space-y-3">
					<div className="space-y-1">
						<h4 className="text-sm font-medium">{t("clientSettings.denylist")}</h4>
						<p className="text-muted-foreground text-xs">
							<Trans
								t={t}
								i18nKey="clientSettings.denylistHelp"
								components={{
									code0: <code className="bg-muted rounded px-1 font-mono" />,
								}}
							/>
						</p>
					</div>

					<div className="space-y-2">
						{(localConfig.header_filter_config?.denylist || []).map((header, index) => (
							<div key={index} className="flex items-center gap-2">
								<Input
									placeholder={t("clientSettings.denylistPlaceholder")}
									data-testid="header-filter-denylist-input"
									className={cn(
										"font-mono lowercase",
										isSecurityHeader(header) &&
											"border-destructive focus:border-destructive focus-visible:border-destructive focus-visible:ring-destructive/50",
									)}
									value={header}
									onChange={(e) => handleDenylistChange(index, e.target.value)}
									disabled={!hasSettingsUpdateAccess}
								/>
								<Button
									type="button"
									variant="ghost"
									size="icon"
									onClick={() => handleRemoveDenylistHeader(index)}
									className="text-muted-foreground hover:text-destructive"
									disabled={!hasSettingsUpdateAccess}
								>
									<X className="h-4 w-4" />
								</Button>
							</div>
						))}
						<Button type="button" variant="outline" size="sm" onClick={handleAddDenylistHeader} disabled={!hasSettingsUpdateAccess}>
							<Plus className="mr-2 h-4 w-4" />
							{t("addHeader")}
						</Button>
					</div>
				</div>
			</div>

			{/* Large Payload Optimization - Enterprise only */}
			<LargePayloadSettingsFragment
				config={localLargePayloadConfig}
				onConfigChange={handleLargePayloadConfigChange}
				controlsDisabled={isLoading || !hasSettingsUpdateAccess}
			/>

			<div className="bg-card sticky bottom-0 flex justify-end py-2">
				{hasSecurityHeaderError ? (
					<Tooltip>
						<TooltipTrigger asChild>
							<span>
								<Button disabled>{isLoading ? t("saving") : t("saveChanges")}</Button>
							</span>
						</TooltipTrigger>
						<TooltipContent>
							{t("clientSettings.removeSecurityHeader", {
								count: invalidSecurityHeaders.length,
								headers: invalidSecurityHeaders.join(", "),
							})}
						</TooltipContent>
					</Tooltip>
				) : (
					<Button
						onClick={handleSave}
						disabled={
							!completeClassifier(localConfig.safeguards_classifier) ||
							!validThresholds({
								classifier: localConfig.safeguards_classifier_threshold,
								reviewer: localConfig.safeguards_reviewer_threshold,
							}) ||
							!hasChanges ||
							hasURLError ||
							isLoading ||
							isQueriesLoading ||
							!hasSettingsUpdateAccess
						}
						data-testid="client-settings-save-btn"
					>
						{isLoading ? t("saving") : t("saveChanges")}
					</Button>
				)}
			</div>
		</div>
	);
}