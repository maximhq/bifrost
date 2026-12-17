import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Form, FormControl, FormDescription, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form";
import { HeadersTable } from "@/components/ui/headersTable";
import { Input } from "@/components/ui/input";
import { RequestHeadersTextarea } from "@/components/ui/requestHeadersTextarea";
import { SecretVarInput } from "@/components/ui/secretVarInput";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import { otelFormSchema, type OtelFormSchema, type SecretVar } from "@/lib/types/schemas";
import { emptySecretVar, toSecretVarFormValue, toSecretVarMapFormValue } from "@/lib/utils/secretVarForm";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { zodResolver } from "@hookform/resolvers/zod";
import { ChevronDown, Plus, Trash2 } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import { useFieldArray, useForm, type Control, type Resolver, type UseFormReturn } from "react-hook-form";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";

// ProfileForm is a single profile's form shape, derived from the form schema.
type ProfileForm = OtelFormSchema["profiles"][number];

// StoredOtelProfile is one profile as persisted/returned by the API (headers are strings,
// SecretVar fields may be plain strings or full objects).
interface StoredOtelProfile {
	enabled?: boolean;
	traces_enabled?: boolean;
	service_name?: string;
	collector_url?: string | SecretVar;
	headers?: Record<string, string | SecretVar>;
	trace_headers?: Record<string, string | SecretVar>;
	metrics_headers?: Record<string, string | SecretVar>;
	trace_type?: "genai_extension" | "vercel" | "open_inference";
	protocol?: "http" | "grpc";
	tls_ca_cert?: string;
	insecure?: boolean;
	metrics_enabled?: boolean;
	overhead_breakdown_enabled?: boolean;
	virtual_key_labels_enabled?: boolean;
	user_labels_enabled?: boolean;
	metrics_endpoint?: string | SecretVar;
	metrics_push_interval?: number;
	custom_labels?: string[];
	export_timeout?: number;
	request_headers?: string[];
	included_attributes?: string[];
	excluded_attributes?: string[];
	disable_content_logging?: boolean;
	apply_trace_dimensions_to_child_spans?: boolean;
	export_raw_payloads?: boolean;
	group_traces_by_session?: boolean;
	disable_root_span_content?: boolean;
}

// StoredOtelConfig is either the canonical { profiles: [...] } wrapper or a legacy single
// profile object (no "profiles" key).
type StoredOtelConfig = (StoredOtelProfile & { profiles?: StoredOtelProfile[] }) | undefined;

interface OtelFormFragmentProps {
	currentConfig?: {
		enabled?: boolean;
		config?: StoredOtelConfig;
	};
	onSave: (config: OtelFormSchema) => Promise<void>;
	onDelete?: () => void;
	isDeleting?: boolean;
	isLoading?: boolean;
}

const getTraceTypeOptions = (
	t: TFunction<"observability">,
): {
	value: string;
	label: string;
	disabled?: boolean;
	disabledReason?: string;
}[] => [
	{ value: "genai_extension", label: t("connectors.otelGenAi") },
	{
		value: "vercel",
		label: t("connectors.vercelAiSdk"),
		disabled: true,
		disabledReason: t("connectors.comingSoon"),
	},
	{
		value: "open_inference",
		label: t("connectors.arizeOpenInference"),
		disabled: true,
		disabledReason: t("connectors.comingSoon"),
	},
];
const protocolOptions: {
	value: string;
	label: string;
	disabled?: boolean;
	disabledReason?: string;
}[] = [
	{ value: "http", label: "HTTP" },
	{ value: "grpc", label: "GRPC" },
];

// emptyProfile returns a fresh profile with the same defaults a newly created collector uses.
const emptyProfile = (): ProfileForm => ({
	enabled: true,
	traces_enabled: true,
	service_name: "bifrost",
	collector_url: emptySecretVar(),
	headers: {},
	trace_headers: {},
	metrics_headers: {},
	trace_type: "genai_extension",
	protocol: "http",
	tls_ca_cert: "",
	insecure: true,
	metrics_enabled: false,
	overhead_breakdown_enabled: false,
	virtual_key_labels_enabled: false,
	user_labels_enabled: false,
	metrics_endpoint: emptySecretVar(),
	metrics_push_interval: 15,
	custom_labels: [],
	request_headers: [],
	included_attributes: [],
	excluded_attributes: [],
	disable_content_logging: false,
	apply_trace_dimensions_to_child_spans: false,
	export_raw_payloads: false,
	group_traces_by_session: false,
	disable_root_span_content: false,
});

// toProfileForm normalizes a stored profile into the SecretVar-based form representation.
const toProfileForm = (p?: StoredOtelProfile): ProfileForm => ({
	enabled: p?.enabled ?? true,
	traces_enabled: p?.traces_enabled ?? true,
	service_name: p?.service_name ?? "bifrost",
	collector_url: toSecretVarFormValue(p?.collector_url),
	headers: toSecretVarMapFormValue(p?.headers),
	trace_headers: toSecretVarMapFormValue(p?.trace_headers),
	metrics_headers: toSecretVarMapFormValue(p?.metrics_headers),
	trace_type: p?.trace_type ?? "genai_extension",
	protocol: p?.protocol ?? "http",
	tls_ca_cert: p?.tls_ca_cert ?? "",
	insecure: p?.insecure ?? true,
	metrics_enabled: p?.metrics_enabled ?? false,
	overhead_breakdown_enabled: p?.overhead_breakdown_enabled ?? false,
	virtual_key_labels_enabled: p?.virtual_key_labels_enabled ?? false,
	user_labels_enabled: p?.user_labels_enabled ?? false,
	metrics_endpoint: toSecretVarFormValue(p?.metrics_endpoint),
	metrics_push_interval: p?.metrics_push_interval ?? 15,
	custom_labels: p?.custom_labels ?? [],
	export_timeout: p?.export_timeout || undefined,
	request_headers: p?.request_headers ?? [],
	included_attributes: p?.included_attributes ?? [],
	excluded_attributes: p?.excluded_attributes ?? [],
	disable_content_logging: p?.disable_content_logging ?? false,
	apply_trace_dimensions_to_child_spans: p?.apply_trace_dimensions_to_child_spans ?? false,
	export_raw_payloads: p?.export_raw_payloads ?? false,
	group_traces_by_session: p?.group_traces_by_session ?? false,
	disable_root_span_content: p?.disable_root_span_content ?? false,
});

// buildDefaults handles both stored shapes: the { profiles: [...] } wrapper and the legacy
// single-object config. Always yields at least one profile.
const buildDefaults = (initial?: OtelFormFragmentProps["currentConfig"]): OtelFormSchema => {
	const cfg = initial?.config;
	let profiles: ProfileForm[];
	if (cfg && Array.isArray(cfg.profiles)) {
		profiles = cfg.profiles.map(toProfileForm);
	} else if (cfg && (cfg.collector_url || cfg.service_name || cfg.protocol || cfg.trace_type)) {
		// Legacy single-object config.
		profiles = [toProfileForm(cfg)];
	} else {
		profiles = [];
	}
	if (profiles.length === 0) profiles = [emptyProfile()];
	return { enabled: initial?.enabled ?? true, profiles };
};

export function OtelFormFragment({
	currentConfig: initialConfig,
	onSave,
	onDelete,
	isDeleting = false,
	isLoading = false,
}: OtelFormFragmentProps) {
	const { t } = useTranslation("observability");
	const traceTypeOptions = useMemo(() => getTraceTypeOptions(t), [t]);
	const hasOtelAccess = useRbac(RbacResource.Observability, RbacOperation.Update);
	const [isSaving, setIsSaving] = useState(false);
	const [profileOpenState, setProfileOpenState] = useState<Record<number, boolean>>({});
	const form = useForm<OtelFormSchema, unknown, OtelFormSchema>({
		resolver: zodResolver(otelFormSchema) as Resolver<OtelFormSchema, unknown, OtelFormSchema>,
		mode: "onChange",
		reValidateMode: "onChange",
		defaultValues: buildDefaults(initialConfig),
	});

	const { fields, append, remove } = useFieldArray({
		control: form.control,
		name: "profiles",
	});

	const onSubmit = (data: OtelFormSchema) => {
		setIsSaving(true);
		onSave(data).finally(() => setIsSaving(false));
	};

	const handleProfileOpenChange = (index: number, open: boolean) => {
		setProfileOpenState((prev) => ({ ...prev, [index]: open }));
	};

	const handleAddProfile = () => {
		append(emptyProfile());
		setProfileOpenState((prev) => ({ ...prev, [fields.length]: true }));
	};

	const handleRemoveProfile = (index: number) => {
		remove(index);
		setProfileOpenState((prev) => {
			const next: Record<number, boolean> = {};
			for (const [key, value] of Object.entries(prev)) {
				const profileIndex = Number(key);
				if (profileIndex < index) {
					next[profileIndex] = value;
				} else if (profileIndex > index) {
					next[profileIndex - 1] = value;
				}
			}
			return next;
		});
	};

	useEffect(() => {
		form.reset(buildDefaults(initialConfig));
	}, [form, initialConfig]);

	return (
		<Form {...form}>
			<form onSubmit={form.handleSubmit(onSubmit)} className="space-y-6">
				<div className="flex flex-col gap-3">
					{fields.map((field, index) => (
						<OtelProfileSection
							key={field.id}
							form={form}
							control={form.control}
							index={index}
							hasOtelAccess={hasOtelAccess}
							canRemove={fields.length > 1}
							open={profileOpenState[index] ?? false}
							onOpenChange={(open) => handleProfileOpenChange(index, open)}
							onRemove={() => handleRemoveProfile(index)}
						/>
					))}
				</div>

				<Button
					type="button"
					variant="outline"
					size="sm"
					onClick={handleAddProfile}
					disabled={!hasOtelAccess}
					data-testid="otel-add-profile-btn"
				>
					<Plus className="size-4" /> {t("connectors.addProfile")}
				</Button>

				{/* Form Actions */}
				<div className="flex w-full flex-row items-center border-t pt-4">
					<FormField
						control={form.control}
						name="enabled"
						render={({ field }) => (
							<FormItem className="flex items-center gap-2 py-2">
								<FormLabel className="text-muted-foreground text-sm font-medium">{t("connectors.enabled")}</FormLabel>
								<FormControl>
									<Switch
										checked={field.value}
										onCheckedChange={field.onChange}
										disabled={!hasOtelAccess}
										data-testid="otel-connector-enable-toggle"
									/>
								</FormControl>
							</FormItem>
						)}
					/>
					<div className="ml-auto flex justify-end space-x-2 py-2">
						{onDelete && (
							<Button
								type="button"
								variant="outline"
								onClick={onDelete}
								disabled={isDeleting || !hasOtelAccess}
								data-testid="otel-connector-delete-btn"
								title={t("connectors.deleteConnector")}
								aria-label={t("connectors.deleteConnector")}
							>
								<Trash2 className="size-4" />
							</Button>
						)}
						<Button
							type="button"
							variant="outline"
							onClick={() => {
								form.reset(buildDefaults(initialConfig));
							}}
							disabled={!hasOtelAccess || isLoading || !form.formState.isDirty}
						>
							{t("connectors.reset")}
						</Button>
						<TooltipProvider>
							<Tooltip>
								<TooltipTrigger asChild>
									<Button type="submit" disabled={!hasOtelAccess || !form.formState.isDirty} isLoading={isSaving}>
										{t("connectors.saveOtel")}
									</Button>
								</TooltipTrigger>
								{!form.formState.isDirty && (
									<TooltipContent>
										<p>
											{!form.formState.isDirty && !form.formState.isValid
												? t("connectors.noChangesWithErrors")
												: !form.formState.isDirty
													? t("connectors.noChanges")
													: t("connectors.fixValidationErrors")}
										</p>
									</TooltipContent>
								)}
							</Tooltip>
						</TooltipProvider>
					</div>
				</div>
			</form>
		</Form>
	);
}

interface OtelProfileSectionProps {
	form: UseFormReturn<OtelFormSchema, unknown, OtelFormSchema>;
	control: Control<OtelFormSchema, unknown, OtelFormSchema>;
	index: number;
	hasOtelAccess: boolean;
	canRemove: boolean;
	open: boolean;
	onOpenChange: (open: boolean) => void;
	onRemove: () => void;
}

// OtelProfileSection renders one collapsible profile. The header stays visible when collapsed
// and surfaces the profile identity plus its enable toggle and remove control.
function OtelProfileSection({ form, control, index, hasOtelAccess, canRemove, open, onOpenChange, onRemove }: OtelProfileSectionProps) {
	const { t } = useTranslation("observability");
	const traceTypeOptions = getTraceTypeOptions(t);
	const base = `profiles.${index}` as const;
	const protocol = form.watch(`${base}.protocol`);
	const tracesEnabled = form.watch(`${base}.traces_enabled`);
	const metricsEnabled = form.watch(`${base}.metrics_enabled`);
	const insecure = form.watch(`${base}.insecure`);
	const enabled = form.watch(`${base}.enabled`);
	const serviceName = form.watch(`${base}.service_name`);
	const collectorUrl = form.watch(`${base}.collector_url`);

	const [activeTab, setActiveTab] = useState<"traces" | "metrics">("traces");

	// Surface which tab holds a validation error so it's findable without expanding every section.
	const profileErrors = form.formState.errors?.profiles?.[index];
	const hasError = Boolean(profileErrors);
	const tracesFields = ["traces_enabled", "collector_url", "trace_type", "request_headers"] as const;
	const metricsFields = ["metrics_endpoint", "metrics_push_interval"] as const;
	const hasTracesError = tracesFields.some((f) => Boolean(profileErrors?.[f]));
	const hasMetricsError = metricsFields.some((f) => Boolean(profileErrors?.[f]));

	const collectorPreview =
		typeof collectorUrl === "string"
			? collectorUrl
			: collectorUrl?.type === "env" || collectorUrl?.type === "vault"
				? collectorUrl.ref
				: collectorUrl?.value;

	return (
		<Collapsible open={open} onOpenChange={onOpenChange} className="rounded-sm border" data-testid={`otel-profile-${index}`}>
			<div className="flex flex-row items-center gap-2 px-4 py-3">
				<CollapsibleTrigger asChild>
					<button type="button" className="flex min-w-0 flex-1 items-center gap-2 text-left">
						<ChevronDown className={`size-4 shrink-0 transition-transform ${open ? "" : "-rotate-90"}`} />
						<div className="flex min-w-0 flex-col">
							<span className="flex items-center gap-2 truncate text-sm font-medium">
								{serviceName || t("connectors.otel.profileN", { n: index + 1 })}
								{!enabled && <Badge variant="secondary">{t("connectors.otel.disabled")}</Badge>}
								{enabled && !tracesEnabled && metricsEnabled && <Badge variant="secondary">{t("connectors.otel.metricsOnly")}</Badge>}
								{hasError && <Badge variant="destructive">{t("connectors.otel.error")}</Badge>}
							</span>
							{collectorPreview && <span className="text-muted-foreground truncate text-xs">{collectorPreview}</span>}
						</div>
					</button>
				</CollapsibleTrigger>

				<FormField
					control={control}
					name={`${base}.enabled`}
					render={({ field }) => (
						<FormItem className="flex items-center">
							<FormControl>
								<Switch
									checked={field.value}
									onCheckedChange={field.onChange}
									disabled={!hasOtelAccess}
									data-testid={`otel-profile-${index}-enable-toggle`}
									aria-label={t("connectors.enableProfile")}
								/>
							</FormControl>
						</FormItem>
					)}
				/>

				{canRemove && (
					<Button
						type="button"
						variant="ghost"
						size="icon"
						onClick={onRemove}
						disabled={!hasOtelAccess}
						data-testid={`otel-profile-${index}-remove-btn`}
						title={t("connectors.removeProfile")}
						aria-label={t("connectors.removeProfile")}
					>
						<Trash2 className="size-4" />
					</Button>
				)}
			</div>

			<CollapsibleContent className="border-t px-4 py-4">
				<div className="flex flex-col gap-4">
					{/* Common connection settings, shared by trace and metrics export */}
					<FormField
						control={control}
						name={`${base}.service_name`}
						render={({ field }) => (
							<FormItem className="w-full">
								<FormLabel>{t("connectors.otel.serviceName")}</FormLabel>
								<FormDescription>{t("connectors.otel.serviceNameHelp")}</FormDescription>
								<FormControl>
									<Input placeholder="bifrost" disabled={!hasOtelAccess} {...field} />
								</FormControl>
								<FormMessage />
							</FormItem>
						)}
					/>
					<FormField
						control={control}
						name={`${base}.protocol`}
						render={({ field }) => (
							<FormItem className="w-full max-w-xs">
								<FormLabel>{t("connectors.otel.protocol")}</FormLabel>
								<FormDescription>{t("connectors.otel.protocolHelp")}</FormDescription>
								<Select onValueChange={field.onChange} value={field.value} disabled={!hasOtelAccess}>
									<FormControl>
										<SelectTrigger className="w-full">
											<SelectValue placeholder={t("connectors.selectProtocol")} />
										</SelectTrigger>
									</FormControl>
									<SelectContent>
										{protocolOptions.map((option) => (
											<SelectItem key={option.value} value={option.value} disabled={option.disabled} disabledReason={option.disabledReason}>
												{option.label}
											</SelectItem>
										))}
									</SelectContent>
								</Select>
								<FormMessage />
							</FormItem>
						)}
					/>
					<FormField
						control={control}
						name={`${base}.export_timeout`}
						render={({ field }) => (
							<FormItem className="w-full max-w-xs">
								<FormLabel>{t("connectors.otel.exportTimeout")}</FormLabel>
								<FormControl>
									<Input
										type="number"
										min={1}
										max={60}
										disabled={!hasOtelAccess}
										{...field}
										value={field.value ?? ""}
										onChange={(e) => field.onChange(e.target.value === "" ? null : Number(e.target.value))}
										data-testid={`otel-profile-${index}-export-timeout`}
									/>
								</FormControl>
								<FormDescription>{t("connectors.otel.exportTimeoutHelp")}</FormDescription>
								<FormMessage />
							</FormItem>
						)}
					/>
					<FormField
						control={control}
						name={`${base}.headers`}
						render={({ field }) => (
							<FormItem className="w-full">
								<FormControl>
									<HeadersTable
										label={t("connectors.commonHeaders")}
										value={field.value || {}}
										onChange={field.onChange}
										disabled={!hasOtelAccess}
										useSecretVarInput
									/>
								</FormControl>
								<FormDescription>{t("connectors.otel.commonHeadersHelp")}</FormDescription>
								<FormMessage />
							</FormItem>
						)}
					/>
					{/* TLS Configuration */}
					<div className="flex flex-col gap-4">
						<FormField
							control={control}
							name={`${base}.insecure`}
							render={({ field }) => (
								<FormItem className="flex flex-row items-center gap-2">
									<div className="flex w-full flex-row items-center gap-2">
										<div className="flex flex-col gap-1">
											<FormLabel>{t("connectors.otel.insecureSkipTls")}</FormLabel>
											<FormDescription>{t("connectors.otel.insecureSkipTlsHelp")}</FormDescription>
										</div>
										<div className="ml-auto">
											<Switch
												checked={field.value}
												onCheckedChange={(checked) => {
													field.onChange(checked);
													if (checked) {
														form.setValue(`${base}.tls_ca_cert`, "");
													}
												}}
												disabled={!hasOtelAccess}
											/>
										</div>
									</div>
								</FormItem>
							)}
						/>
						{!insecure && (
							<FormField
								control={control}
								name={`${base}.tls_ca_cert`}
								render={({ field }) => (
									<FormItem className="w-full">
										<FormLabel>{t("connectors.otel.tlsCaCertPath")}</FormLabel>
										<FormDescription>{t("connectors.otel.tlsCaCertPathHelp")}</FormDescription>
										<FormControl>
											<Input placeholder="/path/to/ca.crt" disabled={!hasOtelAccess} {...field} />
										</FormControl>
										<FormMessage />
									</FormItem>
								)}
							/>
						)}
					</div>

					{/* Traces and Metrics tabs, each independently enable-able */}
					<Tabs value={activeTab} onValueChange={(v) => setActiveTab(v as "traces" | "metrics")} className="border-t pt-4">
						<TabsList className="gap-2">
							<TabsTrigger value="traces" className="px-2 py-1" data-testid={`otel-profile-${index}-tab-traces`}>
								{t("connectors.otel.traces")}
								{hasTracesError && (
									<Badge variant="destructive" className="ml-1.5 px-1 py-0 text-[10px] leading-none">
										!
									</Badge>
								)}
							</TabsTrigger>
							<TabsTrigger value="metrics" className="px-2 py-1" data-testid={`otel-profile-${index}-tab-metrics`}>
								{t("connectors.otel.metrics")}
								{hasMetricsError && (
									<Badge variant="destructive" className="ml-1.5 px-1 py-0 text-[10px] leading-none">
										!
									</Badge>
								)}
							</TabsTrigger>
						</TabsList>

						{/* Traces tab: exports spans to the OTLP collector */}
						<TabsContent value="traces" className="mt-2 space-y-4">
							<FormField
								control={control}
								name={`${base}.traces_enabled`}
								render={({ field }) => (
									<FormItem className="flex flex-row items-center gap-2">
										<div className="flex w-full flex-row items-center gap-2">
											<div className="flex flex-col gap-1">
												<h3 className="text-sm font-medium">{t("connectors.otel.enableTraceExport")}</h3>
												<p className="text-muted-foreground text-xs">{t("connectors.otel.enableTraceExportHelp")}</p>
											</div>
											<div className="ml-auto">
												<Switch
													checked={field.value}
													onCheckedChange={field.onChange}
													disabled={!hasOtelAccess}
													data-testid={`otel-profile-${index}-traces-enable-toggle`}
												/>
											</div>
										</div>
									</FormItem>
								)}
							/>

							{tracesEnabled && (
								<div className="flex flex-col gap-4">
									<FormField
										control={control}
										name={`${base}.collector_url`}
										render={({ field }) => (
											<FormItem className="w-full">
												<FormLabel>{t("connectors.otel.otlpCollectorUrl")}</FormLabel>
												<div className="text-muted-foreground text-xs">
													<code>{protocol === "http" ? "http(s)://<host>:<port>/v1/traces" : "<host>:<port>"}</code>
												</div>
												<FormControl>
													<SecretVarInput
														placeholder={t("valueOrEnvVar", {
															ns: "common",
															value:
																protocol === "http"
																	? "https://otel-collector.example.com:4318/v1/traces"
																	: "otel-collector.example.com:4317",
															env: "env.OTEL_COLLECTOR_URL",
														})}
														disabled={!hasOtelAccess}
														{...field}
													/>
												</FormControl>
												<FormMessage />
											</FormItem>
										)}
									/>
									<FormField
										control={control}
										name={`${base}.trace_headers`}
										render={({ field }) => (
											<FormItem className="w-full">
												<FormControl>
													<HeadersTable
														label={t("connectors.traceHeaders")}
														value={field.value || {}}
														onChange={field.onChange}
														disabled={!hasOtelAccess}
														useSecretVarInput
													/>
												</FormControl>
												<FormDescription>{t("connectors.otel.traceHeadersHelp")}</FormDescription>
												<FormMessage />
											</FormItem>
										)}
									/>
									<div className="flex flex-col gap-4 sm:flex-row sm:items-start">
										<FormField
											control={control}
											name={`${base}.trace_type`}
											render={({ field }) => (
												<FormItem className="w-full sm:flex-1">
													<FormLabel>{t("connectors.otel.format")}</FormLabel>
													<Select onValueChange={field.onChange} value={field.value ?? traceTypeOptions[0].value} disabled={!hasOtelAccess}>
														<FormControl>
															<SelectTrigger className="w-full">
																<SelectValue placeholder={t("connectors.selectTraceType")} />
															</SelectTrigger>
														</FormControl>
														<SelectContent>
															{traceTypeOptions.map((option) => (
																<SelectItem
																	key={option.value}
																	value={option.value}
																	disabled={option.disabled}
																	disabledReason={option.disabledReason}
																>
																	{option.label}
																</SelectItem>
															))}
														</SelectContent>
													</Select>
													<FormMessage />
												</FormItem>
											)}
										/>
									</div>
									<FormField
										control={control}
										name={`${base}.request_headers`}
										render={({ field }) => (
											<FormItem className="w-full">
												<FormLabel>
													{t("connectors.otel.requestHeaders")}{" "}
													<span className="text-muted-foreground font-normal">{t("connectors.otel.optional")}</span>
												</FormLabel>
												<FormDescription>{t("connectors.otel.requestHeadersHelp")}</FormDescription>
												<FormControl>
													<RequestHeadersTextarea
														className="h-24"
														placeholder="X-Tenant-ID, X-Request-Source, x-custom-*"
														disabled={!hasOtelAccess}
														value={field.value ?? []}
														onChange={field.onChange}
														data-testid={`request-headers-textarea-${index}`}
													/>
												</FormControl>
												<FormMessage />
											</FormItem>
										)}
									/>
									<FormField
										control={control}
										name={`${base}.included_attributes`}
										render={({ field }) => (
											<FormItem className="w-full">
												<FormLabel>
													{t("connectors.otel.includedAttributes")}{" "}
													<span className="text-muted-foreground font-normal">{t("connectors.otel.optional")}</span>
												</FormLabel>
												<FormDescription>{t("connectors.otel.includedAttributesHelp")}</FormDescription>
												<FormControl>
													<RequestHeadersTextarea
														className="h-20"
														placeholder="gen_ai.provider.name, gen_ai.request.*" // i18n-ignore: example attribute names
														disabled={!hasOtelAccess}
														value={field.value ?? []}
														onChange={field.onChange}
														data-testid={`otel-included-attributes-textarea-${index}`}
													/>
												</FormControl>
												<FormMessage />
											</FormItem>
										)}
									/>
									<FormField
										control={control}
										name={`${base}.excluded_attributes`}
										render={({ field }) => (
											<FormItem className="w-full">
												<FormLabel>
													{t("connectors.otel.excludedAttributes")}{" "}
													<span className="text-muted-foreground font-normal">{t("connectors.otel.optional")}</span>
												</FormLabel>
												<FormDescription>{t("connectors.otel.excludedAttributesHelp")}</FormDescription>
												<FormControl>
													<RequestHeadersTextarea
														className="h-20"
														placeholder="gen_ai.request.tools" // i18n-ignore: example attribute names
														disabled={!hasOtelAccess}
														value={field.value ?? []}
														onChange={field.onChange}
														data-testid={`otel-excluded-attributes-textarea-${index}`}
													/>
												</FormControl>
												<FormMessage />
											</FormItem>
										)}
									/>
									<FormField
										control={control}
										name={`${base}.disable_content_logging`}
										render={({ field }) => (
											<FormItem className="flex flex-row items-center justify-between">
												<div className="space-y-0.5">
													<FormLabel className="text-base">{t("connectors.otel.disableContentLogging")}</FormLabel>
													<FormDescription>{t("connectors.otel.disableContentLoggingHelp")}</FormDescription>
												</div>
												<FormControl>
													<Switch
														checked={field.value}
														onCheckedChange={field.onChange}
														disabled={!hasOtelAccess}
														data-testid={`otel-profile-${index}-disable-content-logging-toggle`}
													/>
												</FormControl>
											</FormItem>
										)}
									/>
									<FormField
										control={control}
										name={`${base}.export_raw_payloads`}
										render={({ field }) => (
											<FormItem className="flex flex-row items-center justify-between">
												<div className="space-y-0.5">
													<FormLabel className="text-base">{t("connectors.otel.exportRawPayloads")}</FormLabel>
													<FormDescription>{t("connectors.otel.exportRawPayloadsHelp")}</FormDescription>
												</div>
												<FormControl>
													<Switch
														checked={field.value}
														onCheckedChange={field.onChange}
														disabled={!hasOtelAccess || !tracesEnabled || form.watch(`${base}.disable_content_logging`)}
														data-testid={`otel-profile-${index}-export-raw-payloads-toggle`}
													/>
												</FormControl>
											</FormItem>
										)}
									/>
									<FormField
										control={control}
										name={`${base}.group_traces_by_session`}
										render={({ field }) => (
											<FormItem className="flex flex-row items-center justify-between">
												<div className="space-y-0.5">
													<FormLabel className="text-base">{t("connectors.otel.groupTracesBySession")}</FormLabel>
													<FormDescription>{t("connectors.otel.groupTracesBySessionHelp")}</FormDescription>
												</div>
												<FormControl>
													<Switch
														checked={field.value}
														onCheckedChange={field.onChange}
														disabled={!hasOtelAccess}
														data-testid={`otel-profile-${index}-group-traces-by-session-toggle`}
													/>
												</FormControl>
											</FormItem>
										)}
									/>
									<FormField
										control={control}
										name={`${base}.disable_root_span_content`}
										render={({ field }) => (
											<FormItem className="flex flex-row items-center justify-between">
												<div className="space-y-0.5">
													<FormLabel className="text-base">{t("connectors.otel.disableRootSpanContent")}</FormLabel>
													<FormDescription>{t("connectors.otel.disableRootSpanContentHelp")}</FormDescription>
												</div>
												<FormControl>
													<Switch
														checked={field.value}
														onCheckedChange={field.onChange}
														disabled={!hasOtelAccess}
														data-testid={`otel-profile-${index}-disable-root-span-content-toggle`}
													/>
												</FormControl>
											</FormItem>
										)}
									/>
									<FormField
										control={control}
										name={`${base}.apply_trace_dimensions_to_child_spans`}
										render={({ field }) => (
											<FormItem className="flex flex-row items-center justify-between">
												<div className="space-y-0.5">
													<FormLabel className="text-base">{t("connectors.otel.applyTraceDimensionsToChildSpans")}</FormLabel>
													<FormDescription>{t("connectors.otel.applyTraceDimensionsToChildSpansHelp")}</FormDescription>
												</div>
												<FormControl>
													<Switch
														checked={field.value}
														onCheckedChange={field.onChange}
														disabled={!hasOtelAccess}
														data-testid={`otel-profile-${index}-apply-trace-dimensions-to-child-spans-toggle`}
													/>
												</FormControl>
											</FormItem>
										)}
									/>
								</div>
							)}
						</TabsContent>

						{/* Metrics tab: pushes OTLP metrics to a collector */}
						<TabsContent value="metrics" className="mt-2 space-y-4">
							<FormField
								control={control}
								name={`${base}.metrics_enabled`}
								render={({ field }) => (
									<FormItem className="flex flex-row items-center gap-2">
										<div className="flex w-full flex-row items-center gap-2">
											<div className="flex flex-col gap-1">
												<h3 className="flex flex-row items-center gap-2 text-sm font-medium">
													{t("connectors.otel.enableMetricsExport")} <Badge variant="secondary">BETA</Badge>
												</h3>
												<p className="text-muted-foreground text-xs">{t("connectors.otel.enableMetricsExportHelp")}</p>
											</div>
											<div className="ml-auto">
												<Switch
													// First profile keeps the legacy testid for existing e2e coverage.
													data-testid={index === 0 ? "otel-metrics-export-toggle" : `otel-profile-${index}-metrics-export-toggle`}
													checked={field.value}
													onCheckedChange={field.onChange}
													disabled={!hasOtelAccess}
												/>
											</div>
										</div>
									</FormItem>
								)}
							/>

							<FormField
								control={control}
								name={`${base}.overhead_breakdown_enabled`}
								render={({ field }) => (
									<FormItem className="flex flex-row items-center gap-2">
										<div className="flex w-full flex-row items-center gap-2">
											<div className="flex flex-col gap-1">
												<h3 className="text-sm font-medium">{t("connectors.otel.overheadBreakdown")}</h3>
												<p className="text-muted-foreground text-xs">{t("connectors.otel.overheadBreakdownHelp")}</p>
											</div>
											<div className="ml-auto">
												<Switch
													aria-label={t("connectors.otel.enableOverheadBreakdown")}
													data-testid={index === 0 ? "otel-overhead-breakdown-toggle" : `otel-profile-${index}-overhead-breakdown-toggle`}
													checked={field.value}
													onCheckedChange={field.onChange}
													disabled={!hasOtelAccess}
												/>
											</div>
										</div>
									</FormItem>
								)}
							/>

							<FormField
								control={control}
								name={`${base}.virtual_key_labels_enabled`}
								render={({ field }) => (
									<FormItem className="flex flex-row items-center gap-2">
										<div className="flex w-full flex-row items-center gap-2">
											<div className="flex flex-col gap-1">
												<h3 className="text-sm font-medium">{t("connectors.prometheus.virtualKeyLabels")}</h3>
												<p className="text-muted-foreground text-xs">{t("connectors.otel.virtualKeyLabelsHelp")}</p>
											</div>
											<div className="ml-auto">
												<Switch
													aria-label={t("connectors.otel.enableVirtualKeyLabels")}
													data-testid={index === 0 ? "otel-virtual-key-labels-toggle" : `otel-profile-${index}-virtual-key-labels-toggle`}
													checked={field.value}
													onCheckedChange={field.onChange}
													disabled={!hasOtelAccess}
												/>
											</div>
										</div>
									</FormItem>
								)}
							/>

							<FormField
								control={control}
								name={`${base}.user_labels_enabled`}
								render={({ field }) => (
									<FormItem className="flex flex-row items-center gap-2">
										<div className="flex w-full flex-row items-center gap-2">
											<div className="flex flex-col gap-1">
												<h3 className="text-sm font-medium">{t("connectors.prometheus.userLabels")}</h3>
												<p className="text-muted-foreground text-xs">{t("connectors.otel.userLabelsHelp")}</p>
											</div>
											<div className="ml-auto">
												<Switch
													aria-label={t("connectors.otel.enableUserLabels")}
													data-testid={index === 0 ? "otel-user-labels-toggle" : `otel-profile-${index}-user-labels-toggle`}
													checked={field.value}
													onCheckedChange={field.onChange}
													disabled={!hasOtelAccess}
												/>
											</div>
										</div>
									</FormItem>
								)}
							/>

							{metricsEnabled && (
								<div className="border-muted flex flex-col gap-4">
									<FormField
										control={control}
										name={`${base}.metrics_endpoint`}
										render={({ field }) => (
											<FormItem className="w-full">
												<FormLabel>{t("connectors.otel.metricsEndpoint")}</FormLabel>
												<div className="text-muted-foreground text-xs">
													<code>{protocol === "http" ? "http(s)://<host>:<port>/v1/metrics" : "<host>:<port>"}</code>
												</div>
												<FormControl>
													<SecretVarInput
														placeholder={t("valueOrEnvVar", {
															ns: "common",
															value: protocol === "http" ? "https://otel-collector:4318/v1/metrics" : "otel-collector:4317",
															env: "env.OTEL_METRICS_ENDPOINT",
														})}
														disabled={!hasOtelAccess}
														{...field}
													/>
												</FormControl>
												<FormMessage />
											</FormItem>
										)}
									/>

									<FormField
										control={control}
										name={`${base}.metrics_headers`}
										render={({ field }) => (
											<FormItem className="w-full">
												<FormControl>
													<HeadersTable
														label={t("connectors.metricsHeaders")}
														value={field.value || {}}
														onChange={field.onChange}
														disabled={!hasOtelAccess}
														useSecretVarInput
													/>
												</FormControl>
												<FormDescription>{t("connectors.otel.metricsHeadersHelp")}</FormDescription>
												<FormMessage />
											</FormItem>
										)}
									/>

									<FormField
										control={control}
										name={`${base}.metrics_push_interval`}
										render={({ field }) => (
											<FormItem className="w-full max-w-xs">
												<FormLabel>{t("connectors.otel.pushInterval")}</FormLabel>
												<FormControl>
													<Input
														type="number"
														min={1}
														max={300}
														disabled={!hasOtelAccess}
														{...field}
														value={field.value ?? ""}
														onChange={(e) => field.onChange(e.target.value === "" ? null : Number(e.target.value))}
													/>
												</FormControl>
												<FormDescription>{t("connectors.otel.pushIntervalHelp")}</FormDescription>
												<FormMessage />
											</FormItem>
										)}
									/>

									<FormField
										control={control}
										name={`${base}.custom_labels`}
										render={({ field }) => (
											<FormItem className="w-full">
												<FormLabel>
													{t("connectors.otel.customLabels")}{" "}
													<span className="text-muted-foreground font-normal">{t("connectors.otel.optional")}</span>
												</FormLabel>
												<FormDescription>{t("connectors.otel.customLabelsHelp")}</FormDescription>
												<FormControl>
													<RequestHeadersTextarea
														className="h-20"
														placeholder="app_id, environment" // i18n-ignore: example label names
														disabled={!hasOtelAccess}
														value={field.value ?? []}
														onChange={field.onChange}
														data-testid={`otel-custom-labels-textarea-${index}`}
													/>
												</FormControl>
												<FormMessage />
											</FormItem>
										)}
									/>
								</div>
							)}
						</TabsContent>
					</Tabs>
				</div>
			</CollapsibleContent>
		</Collapsible>
	);
}