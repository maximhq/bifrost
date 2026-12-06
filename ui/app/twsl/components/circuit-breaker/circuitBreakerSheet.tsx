import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { ModelSelector } from "@/components/ui/modelSelector";
import { ProviderSelector } from "@/components/ui/providerSelector";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Switch } from "@/components/ui/switch";
import { getCircuitBreakerStore, type CircuitBreakerStore } from "@/lib/registries/circuitBreaker";
import { getErrorMessage } from "@/lib/store";
import {
	CircuitBreakerOperator,
	CircuitBreakerPolicy,
	CircuitBreakerPolicyRequest,
	cooldownToDurationString,
} from "@/lib/types/circuitBreaker";
import { zodResolver } from "@hookform/resolvers/zod";
import { Plus, Trash2 } from "lucide-react";
import { useEffect, useMemo } from "react";
import { Controller, useFieldArray, useForm } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import { z } from "zod";

type SignalMode = "exists" | "equals" | "contains";

interface SignalFormValue {
	mode: SignalMode;
	header_name: string;
	match_value: string;
}

interface PolicyFormValue {
	name: string;
	enabled: boolean;
	primary_provider: string;
	primary_model: string;
	fallback_provider: string;
	fallback_model: string;
	primary_key_ids: string;
	operator: CircuitBreakerOperator;
	signals: SignalFormValue[];
	default_cooldown: string;
	cooldown_header: string;
}

const formDefaults = (policy: CircuitBreakerPolicy | null): PolicyFormValue => ({
	name: policy?.name ?? "",
	enabled: policy?.enabled ?? true,
	primary_provider: policy?.primary_provider ?? "",
	primary_model: policy?.primary_model ?? "",
	fallback_provider: policy?.fallback_provider ?? "",
	fallback_model: policy?.fallback_model ?? "",
	primary_key_ids: policy?.primary_key_ids?.join(", ") ?? "",
	operator: policy?.condition.operator ?? "OR",
	signals: policy?.condition.signals.length
		? policy.condition.signals.map((signal) => ({
				mode: (signal.header_value !== undefined ? "equals" : signal.header_contains !== undefined ? "contains" : "exists") as SignalMode,
				header_name: signal.header_name,
				match_value: signal.header_value ?? signal.header_contains ?? "",
			}))
		: [{ mode: "exists", header_name: "", match_value: "" }],
	default_cooldown: cooldownToDurationString(policy?.default_cooldown),
	cooldown_header: policy?.cooldown_header ?? "",
});

const toRequest = (data: PolicyFormValue): CircuitBreakerPolicyRequest => ({
	name: data.name.trim(),
	enabled: data.enabled,
	primary_provider: data.primary_provider.trim(),
	primary_model: data.primary_model.trim(),
	fallback_provider: data.fallback_provider.trim(),
	fallback_model: data.fallback_model.trim(),
	primary_key_ids: data.primary_key_ids
		.split(/[,\s]+/)
		.map((id) => id.trim())
		.filter(Boolean),
	condition: {
		operator: data.operator,
		signals: data.signals.map((signal) => ({
			source: "response_header",
			header_name: signal.header_name.trim(),
			...(signal.mode === "equals"
				? { header_value: signal.match_value.trim() }
				: signal.mode === "contains"
					? { header_contains: signal.match_value.trim() }
					: {}),
		})),
	},
	default_cooldown: data.default_cooldown.trim() || "30s",
	cooldown_header: data.cooldown_header.trim() || undefined,
});

interface CircuitBreakerSheetProps {
	open: boolean;
	// null creates a new policy; otherwise the given policy is edited in place.
	policy: CircuitBreakerPolicy | null;
	onClose: () => void;
}

export function CircuitBreakerSheet({ open, policy, onClose }: CircuitBreakerSheetProps) {
	const store = getCircuitBreakerStore();
	return store ? <CircuitBreakerSheetWithStore store={store} open={open} policy={policy} onClose={onClose} /> : null;
}

function CircuitBreakerSheetWithStore({ store, open, policy, onClose }: CircuitBreakerSheetProps & { store: CircuitBreakerStore }) {
	const { t } = useTranslation("twsl");
	const { t: tCommon } = useTranslation("common");
	const isEditing = !!policy;
	const useCreatePolicyMutation = store.useCreateCircuitBreakerPolicyMutation;
	const useUpdatePolicyMutation = store.useUpdateCircuitBreakerPolicyMutation;
	const [createPolicy, { isLoading: isCreating }] = useCreatePolicyMutation();
	const [updatePolicy, { isLoading: isUpdating }] = useUpdatePolicyMutation();
	const isSaving = isCreating || isUpdating;

	const schema = useMemo(
		() =>
			z.object({
				name: z.string().trim().min(1, t("circuitBreaker.sheet.nameRequired")),
				enabled: z.boolean(),
				primary_provider: z.string().min(1, t("circuitBreaker.sheet.providerRequired")),
				primary_model: z.string().min(1, t("circuitBreaker.sheet.modelRequired")),
				fallback_provider: z.string().min(1, t("circuitBreaker.sheet.providerRequired")),
				fallback_model: z.string().min(1, t("circuitBreaker.sheet.modelRequired")),
				primary_key_ids: z.string(),
				operator: z.enum(["OR", "AND"]),
				signals: z
					.array(
						z
							.object({
								mode: z.enum(["exists", "equals", "contains"]),
								header_name: z.string().trim().min(1, t("circuitBreaker.sheet.headerNameRequired")),
								match_value: z.string(),
							})
							.superRefine((signal, ctx) => {
								if (signal.mode !== "exists" && !signal.match_value.trim()) {
									ctx.addIssue({
										code: "custom",
										path: ["match_value"],
										message: t("circuitBreaker.sheet.matchValueRequired"),
									});
								}
							}),
					)
					.min(1, t("circuitBreaker.sheet.signalRequired")),
				default_cooldown: z
					.string()
					.trim()
					.regex(/^(\d+(ns|us|µs|ms|s|m|h))+$/, t("circuitBreaker.sheet.cooldownInvalid")),
				cooldown_header: z.string(),
			}),
		[t],
	);

	const {
		control,
		register,
		handleSubmit,
		reset,
		watch,
		formState: { errors, isDirty },
	} = useForm<PolicyFormValue>({
		resolver: zodResolver(schema),
		defaultValues: formDefaults(null),
	});
	const { fields, append, remove } = useFieldArray({ control, name: "signals" });

	useEffect(() => {
		if (!open) return;
		reset(formDefaults(policy));
	}, [open, policy, reset]);

	const onSubmit = async (data: PolicyFormValue) => {
		try {
			const request = toRequest(data);
			if (isEditing && policy) {
				await updatePolicy({ name: policy.name, data: request }).unwrap();
				toast.success(t("circuitBreaker.updated"));
			} else {
				await createPolicy(request).unwrap();
				toast.success(t("circuitBreaker.created"));
			}
			onClose();
		} catch (err) {
			toast.error(getErrorMessage(err));
		}
	};

	return (
		<Sheet open={open} onOpenChange={(next) => !next && onClose()}>
			<SheetContent
				resizeKey="circuit-breaker"
				className="flex w-full flex-col overflow-x-hidden px-0"
				data-testid="circuit-breaker-sheet-content"
			>
				<SheetHeader className="flex flex-col items-start pt-8" headerClassName="px-4 md:px-6">
					<SheetTitle>{isEditing ? policy?.name : t("circuitBreaker.sheet.addTitle")}</SheetTitle>
					<SheetDescription>
						{isEditing ? t("circuitBreaker.sheet.editDescription") : t("circuitBreaker.sheet.addDescription")}
					</SheetDescription>
				</SheetHeader>

				<form onSubmit={handleSubmit(onSubmit)} className="flex min-h-0 flex-1 flex-col">
					<div className="flex-1 space-y-5 overflow-y-auto px-4 md:px-8">
						<div className="space-y-2">
							<Label htmlFor="circuit-breaker-name">{t("circuitBreaker.sheet.name")}</Label>
							<Input
								id="circuit-breaker-name"
								placeholder={t("circuitBreaker.sheet.namePlaceholder")}
								readOnly={isEditing}
								data-testid="circuit-breaker-name-input"
								{...register("name")}
								className={errors.name ? "border-destructive" : ""}
							/>
							{errors.name && <p className="text-destructive text-sm">{errors.name.message}</p>}
						</div>

						<div className="flex items-center justify-between gap-4 rounded-md border px-3 py-2">
							<div className="space-y-0.5">
								<Label htmlFor="circuit-breaker-enabled" className="text-sm font-normal">
									{t("circuitBreaker.enabled")}
								</Label>
								<p className="text-muted-foreground text-xs">{t("circuitBreaker.sheet.enabledHelp")}</p>
							</div>
							<Controller
								control={control}
								name="enabled"
								render={({ field }) => (
									<Switch
										id="circuit-breaker-enabled"
										checked={field.value}
										onCheckedChange={field.onChange}
										data-testid="circuit-breaker-enabled-switch"
									/>
								)}
							/>
						</div>

						<div className="space-y-3 rounded-md border p-4">
							<h3 className="text-sm font-medium">{t("circuitBreaker.sheet.primary")}</h3>
							<div className="space-y-2">
								<Label htmlFor="circuit-breaker-primary-provider">{t("circuitBreaker.sheet.primaryProvider")}</Label>
								<Controller
									control={control}
									name="primary_provider"
									render={({ field }) => (
										<ProviderSelector
											inputId="circuit-breaker-primary-provider"
											data-testid="circuit-breaker-primary-provider-select"
											value={field.value}
											onChange={field.onChange}
										/>
									)}
								/>
								{errors.primary_provider && <p className="text-destructive text-sm">{errors.primary_provider.message}</p>}
							</div>
							<div className="space-y-2">
								<Label htmlFor="circuit-breaker-primary-model">{t("circuitBreaker.sheet.primaryModel")}</Label>
								<Controller
									control={control}
									name="primary_model"
									render={({ field }) => (
										<ModelSelector
											inputId="circuit-breaker-primary-model"
											data-testid="circuit-breaker-primary-model-select"
											provider={watch("primary_provider") || undefined}
											value={field.value}
											onChange={field.onChange}
											allowCustomModel
										/>
									)}
								/>
								{errors.primary_model && <p className="text-destructive text-sm">{errors.primary_model.message}</p>}
							</div>
							<div className="space-y-2">
								<Label htmlFor="circuit-breaker-key-ids">{t("circuitBreaker.sheet.keyIds")}</Label>
								<Input id="circuit-breaker-key-ids" data-testid="circuit-breaker-key-ids-input" {...register("primary_key_ids")} />
								<p className="text-muted-foreground text-xs">{t("circuitBreaker.sheet.keyIdsHelp")}</p>
							</div>
						</div>

						<div className="space-y-3 rounded-md border p-4">
							<h3 className="text-sm font-medium">{t("circuitBreaker.sheet.fallback")}</h3>
							<div className="space-y-2">
								<Label htmlFor="circuit-breaker-fallback-provider">{t("circuitBreaker.sheet.fallbackProvider")}</Label>
								<Controller
									control={control}
									name="fallback_provider"
									render={({ field }) => (
										<ProviderSelector
											inputId="circuit-breaker-fallback-provider"
											data-testid="circuit-breaker-fallback-provider-select"
											value={field.value}
											onChange={field.onChange}
										/>
									)}
								/>
								{errors.fallback_provider && <p className="text-destructive text-sm">{errors.fallback_provider.message}</p>}
							</div>
							<div className="space-y-2">
								<Label htmlFor="circuit-breaker-fallback-model">{t("circuitBreaker.sheet.fallbackModel")}</Label>
								<Controller
									control={control}
									name="fallback_model"
									render={({ field }) => (
										<ModelSelector
											inputId="circuit-breaker-fallback-model"
											data-testid="circuit-breaker-fallback-model-select"
											provider={watch("fallback_provider") || undefined}
											value={field.value}
											onChange={field.onChange}
											allowCustomModel
										/>
									)}
								/>
								{errors.fallback_model && <p className="text-destructive text-sm">{errors.fallback_model.message}</p>}
							</div>
						</div>

						<div className="space-y-3 rounded-md border p-4">
							<h3 className="text-sm font-medium">{t("circuitBreaker.sheet.condition")}</h3>
							<div className="space-y-2">
								<Label htmlFor="circuit-breaker-operator">{t("circuitBreaker.sheet.operator")}</Label>
								<Controller
									control={control}
									name="operator"
									render={({ field }) => (
										<Select value={field.value} onValueChange={(v) => field.onChange(v as CircuitBreakerOperator)}>
											<SelectTrigger id="circuit-breaker-operator" data-testid="circuit-breaker-operator-select">
												<SelectValue />
											</SelectTrigger>
											<SelectContent>
												<SelectItem value="OR">OR</SelectItem>
												<SelectItem value="AND">AND</SelectItem>
											</SelectContent>
										</Select>
									)}
								/>
								<p className="text-muted-foreground text-xs">{t("circuitBreaker.sheet.operatorHelp")}</p>
							</div>

							<div className="space-y-2">
								<div className="flex items-center justify-between">
									<Label>{t("circuitBreaker.sheet.signals")}</Label>
									<Button
										type="button"
										variant="outline"
										size="sm"
										onClick={() => append({ mode: "exists", header_name: "", match_value: "" })}
										data-testid="circuit-breaker-add-signal-btn"
									>
										<Plus className="mr-1 h-3 w-3" />
										{t("circuitBreaker.sheet.addSignal")}
									</Button>
								</div>
								<p className="text-muted-foreground text-xs">{t("circuitBreaker.sheet.signalsHelp")}</p>
								{fields.map((field, index) => (
									<div key={field.id} className="space-y-2 rounded-md border p-3">
										<div className="flex items-start gap-2">
											<div className="flex-1 space-y-2">
												<Label htmlFor={`circuit-breaker-header-${index}`}>{t("circuitBreaker.sheet.headerName")}</Label>
												<Input
													id={`circuit-breaker-header-${index}`}
													placeholder={t("circuitBreaker.sheet.headerNamePlaceholder")}
													data-testid={`circuit-breaker-signal-${index}-header-input`}
													{...register(`signals.${index}.header_name`)}
												/>
												{errors.signals?.[index]?.header_name && (
													<p className="text-destructive text-sm">{errors.signals[index]?.header_name?.message}</p>
												)}
											</div>
											<Button
												type="button"
												variant="ghost"
												size="icon"
												aria-label={t("circuitBreaker.sheet.removeSignal")}
												onClick={() => remove(index)}
												data-testid={`circuit-breaker-signal-${index}-remove-btn`}
											>
												<Trash2 className="h-4 w-4" />
											</Button>
										</div>
										<div className="space-y-2">
											<Label htmlFor={`circuit-breaker-mode-${index}`}>{t("circuitBreaker.sheet.matchMode")}</Label>
											<Controller
												control={control}
												name={`signals.${index}.mode`}
												render={({ field: modeField }) => (
													<Select value={modeField.value} onValueChange={(v) => modeField.onChange(v as SignalMode)}>
														<SelectTrigger id={`circuit-breaker-mode-${index}`} data-testid={`circuit-breaker-signal-${index}-mode-select`}>
															<SelectValue />
														</SelectTrigger>
														<SelectContent>
															<SelectItem value="exists">{t("circuitBreaker.sheet.matchExists")}</SelectItem>
															<SelectItem value="equals">{t("circuitBreaker.sheet.matchEquals")}</SelectItem>
															<SelectItem value="contains">{t("circuitBreaker.sheet.matchContains")}</SelectItem>
														</SelectContent>
													</Select>
												)}
											/>
										</div>
										{watch(`signals.${index}.mode`) !== "exists" && (
											<Controller
												control={control}
												name={`signals.${index}.match_value`}
												render={({ field: valueField }) => (
													<div className="space-y-2">
														<Label htmlFor={`circuit-breaker-value-${index}`}>{t("circuitBreaker.sheet.matchValue")}</Label>
														<Input
															id={`circuit-breaker-value-${index}`}
															placeholder={t("circuitBreaker.sheet.matchValuePlaceholder")}
															data-testid={`circuit-breaker-signal-${index}-value-input`}
															value={valueField.value}
															onChange={valueField.onChange}
														/>
														{errors.signals?.[index]?.match_value && (
															<p className="text-destructive text-sm">{errors.signals[index]?.match_value?.message}</p>
														)}
													</div>
												)}
											/>
										)}
									</div>
								))}
								{errors.signals?.message && <p className="text-destructive text-sm">{errors.signals.message}</p>}
							</div>
						</div>

						<div className="space-y-3 rounded-md border p-4">
							<h3 className="text-sm font-medium">{t("circuitBreaker.sheet.cooldown")}</h3>
							<div className="space-y-2">
								<Label htmlFor="circuit-breaker-cooldown">{t("circuitBreaker.sheet.cooldown")}</Label>
								<Input
									id="circuit-breaker-cooldown"
									placeholder={t("circuitBreaker.sheet.cooldownPlaceholder")}
									data-testid="circuit-breaker-cooldown-input"
									{...register("default_cooldown")}
									className={errors.default_cooldown ? "border-destructive" : ""}
								/>
								<p className="text-muted-foreground text-xs">{t("circuitBreaker.sheet.cooldownHelp")}</p>
								{errors.default_cooldown && <p className="text-destructive text-sm">{errors.default_cooldown.message}</p>}
							</div>
							<div className="space-y-2">
								<Label htmlFor="circuit-breaker-cooldown-header">{t("circuitBreaker.sheet.cooldownHeader")}</Label>
								<Input
									id="circuit-breaker-cooldown-header"
									placeholder={t("circuitBreaker.sheet.cooldownHeaderPlaceholder")}
									data-testid="circuit-breaker-cooldown-header-input"
									{...register("cooldown_header")}
								/>
								<p className="text-muted-foreground text-xs">{t("circuitBreaker.sheet.cooldownHeaderHelp")}</p>
							</div>
						</div>
					</div>

					<div className="dark:bg-card border-border border-t bg-white px-4 py-4 md:px-8">
						<div className="flex justify-end gap-2">
							<Button type="button" variant="outline" onClick={onClose} disabled={isSaving} data-testid="circuit-breaker-cancel-btn">
								{tCommon("cancel")}
							</Button>
							<Button type="submit" disabled={isSaving || (!isDirty && isEditing)} data-testid="circuit-breaker-save-btn">
								{isSaving
									? t("circuitBreaker.sheet.saving")
									: isEditing
										? t("circuitBreaker.sheet.update")
										: t("circuitBreaker.sheet.create")}
							</Button>
						</div>
					</div>
				</form>
			</SheetContent>
		</Sheet>
	);
}