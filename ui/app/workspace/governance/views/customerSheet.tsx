import { CalendarAlignmentNotice } from "@/components/calendarAlignmentNotice";
import { calendarWindowDurations, isMultiUnitDuration } from "@/lib/constants/governance";
import {
	AlertDialog,
	AlertDialogAction,
	AlertDialogCancel,
	AlertDialogContent,
	AlertDialogDescription,
	AlertDialogFooter,
	AlertDialogHeader,
	AlertDialogTitle,
} from "@/components/ui/alertDialog";
import { CopyableId } from "@/components/copyableId";
import { ExcludeCachedReadTokensToggle } from "@/components/excludeCachedReadTokensToggle";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import BudgetUsageResetDialog from "@/components/ui/budgetUsageResetDialog";
import { useBudgetUsageResetPrompt } from "@/hooks/useBudgetUsageResetPrompt";
import { IS_ENTERPRISE } from "@/lib/constants/config";
import { useEntityGovernanceProbe } from "@/lib/registries/entityGovernance";
import "@enterprise/lib/registrations/entityGovernance";
import MultiBudgetLines, { BudgetLineEntry } from "@/components/ui/multibudgets";
import NumberAndSelect from "@/components/ui/numberAndSelect";
import { Sheet, SheetContent, SheetDescription, SheetFooter, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Switch } from "@/components/ui/switch";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import { resetDurationOptions, supportsCalendarAlignment } from "@/lib/constants/governance";
import { getErrorMessage, useCreateCustomerMutation, useUpdateCustomerMutation } from "@/lib/store";
import { CreateBudgetRequest, CreateCustomerRequest, Customer, UpdateCustomerRequest } from "@/lib/types/governance";
import { excludeCachedReadTokensField } from "@/lib/utils/governance";
import { Validator } from "@/lib/utils/validation";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { deepEqual } from "@/lib/utils/deepEqual";
import { useEffect, useMemo, useState } from "react";
import { Trans, useTranslation } from "react-i18next";
import { toast } from "sonner";

interface CustomerSheetProps {
	open: boolean;
	onOpenChange: (open: boolean) => void;
	customer?: Customer | null;
	onSuccess?: () => void;
}

interface CustomerFormData {
	name: string;
	budgets: BudgetLineEntry[];
	tokenMaxLimit: number | undefined;
	tokenResetDuration: string;
	excludeCachedReadTokens: boolean;
	requestMaxLimit: number | undefined;
	requestResetDuration: string;
	calendarAligned: boolean;
	isDirty: boolean;
}

const createInitialState = (customer?: Customer | null): Omit<CustomerFormData, "isDirty"> => {
	return {
		name: customer?.name || "",
		budgets: (customer?.budgets ?? []).map((b) => ({
			id: b.id,
			max_limit: b.max_limit,
			reset_duration: b.reset_duration,
			reset_config: b.reset_config,
		})),
		tokenMaxLimit: customer?.rate_limit?.token_max_limit ?? undefined,
		tokenResetDuration: customer?.rate_limit?.token_reset_duration || "1h",
		excludeCachedReadTokens: customer?.rate_limit?.exclude_cached_read_tokens ?? false,
		requestMaxLimit: customer?.rate_limit?.request_max_limit ?? undefined,
		requestResetDuration: customer?.rate_limit?.request_reset_duration || "1h",
		calendarAligned: customer?.calendar_aligned ?? false,
	};
};

export default function CustomerSheet({ open, onOpenChange, customer, onSuccess }: CustomerSheetProps) {
	const isEditing = !!customer;
	// A customer funds itself with the budgets and rate limit edited here, unless something else
	// governs it - in builds that can attach one, an access profile. The two are alternatives, so a
	// governed customer gets its name field only, and the probe is asked before the fields are shown:
	// a customer that already holds limits of its own cannot be governed, so it skips the wait.
	const hasLegacyLimits = !!customer && ((customer.budgets?.length ?? 0) > 0 || !!customer.rate_limit);
	const governance = useEntityGovernanceProbe("customer", customer?.id ?? "", IS_ENTERPRISE && isEditing && open && !hasLegacyLimits);
	const editsLimits =
		!IS_ENTERPRISE || !isEditing || hasLegacyLimits || (!governance.isLoading && !governance.failed && !governance.governedBy);
	// The check failed, so whether the customer may hold limits of its own is unknown. The fields stay
	// hidden, and the sheet says why instead of looking like a customer with nothing to edit.
	const limitsCheckFailed = IS_ENTERPRISE && isEditing && !hasLegacyLimits && !!governance.failed;
	const { t } = useTranslation("governance");
	const { t: tCommon } = useTranslation("common");
	const [initialState, setInitialState] = useState<Omit<CustomerFormData, "isDirty">>(createInitialState(customer));
	const [formData, setFormData] = useState<CustomerFormData>({
		...createInitialState(customer),
		isDirty: false,
	});
	const [nameError, setNameError] = useState<string | null>(null);

	const [showCalendarAlignWarning, setShowCalendarAlignWarning] = useState(false);
	// Defers the save until the operator says whether to clear accumulated spend.
	const resetPrompt = useBudgetUsageResetPrompt<boolean>();

	const hasCreateAccess = useRbac(RbacResource.Customers, RbacOperation.Create);
	const hasUpdateAccess = useRbac(RbacResource.Customers, RbacOperation.Update);
	const hasPermission = isEditing ? hasUpdateAccess : hasCreateAccess;

	const [createCustomer, { isLoading: isCreating }] = useCreateCustomerMutation();
	const [updateCustomer, { isLoading: isUpdating }] = useUpdateCustomerMutation();
	const loading = isCreating || isUpdating;

	// Keyed on the customer *id*, not the object: the list behind this sheet is
	// polled, so an unchanged customer still arrives as a fresh object and an
	// identity-keyed reset would discard whatever the operator had typed.
	useEffect(() => {
		if (!open) return;
		const init = createInitialState(customer);
		setInitialState(init);
		setFormData({ ...init, isDirty: false });
		setNameError(null);
		// eslint-disable-next-line react-hooks/exhaustive-deps
	}, [open, customer?.id]);

	const handleCalendarAlignedChange = (checked: boolean) => {
		if (checked && isEditing && !initialState.calendarAligned) {
			setShowCalendarAlignWarning(true);
		} else {
			updateField("calendarAligned", checked);
		}
	};

	useEffect(() => {
		const currentData = {
			name: formData.name,
			budgets: formData.budgets,
			tokenMaxLimit: formData.tokenMaxLimit,
			tokenResetDuration: formData.tokenResetDuration,
			excludeCachedReadTokens: formData.excludeCachedReadTokens,
			requestMaxLimit: formData.requestMaxLimit,
			requestResetDuration: formData.requestResetDuration,
			calendarAligned: formData.calendarAligned,
		};
		setFormData((prev) => ({
			...prev,
			isDirty: !deepEqual(initialState, currentData),
		}));
	}, [
		formData.name,
		formData.budgets,
		formData.tokenMaxLimit,
		formData.tokenResetDuration,
		formData.excludeCachedReadTokens,
		formData.requestMaxLimit,
		formData.requestResetDuration,
		formData.calendarAligned,
		initialState,
	]);

	const canCalendarAlign = useMemo(() => {
		const hasAlignableBudget = formData.budgets.some(
			(b) =>
				b.max_limit !== undefined &&
				b.max_limit !== null &&
				(supportsCalendarAlignment(b.reset_duration) || isMultiUnitDuration(b.reset_duration)),
		);
		const hasAlignableRateLimit =
			(formData.tokenMaxLimit !== undefined &&
				formData.tokenMaxLimit !== null &&
				(supportsCalendarAlignment(formData.tokenResetDuration) || isMultiUnitDuration(formData.tokenResetDuration))) ||
			(formData.requestMaxLimit !== undefined &&
				formData.requestMaxLimit !== null &&
				(supportsCalendarAlignment(formData.requestResetDuration) || isMultiUnitDuration(formData.requestResetDuration)));
		return hasAlignableBudget || hasAlignableRateLimit;
	}, [formData.budgets, formData.tokenMaxLimit, formData.tokenResetDuration, formData.requestMaxLimit, formData.requestResetDuration]);

	// Reset calendarAligned when no duration supports alignment,
	// so a hidden toggle doesn't silently submit calendar_aligned: true.
	useEffect(() => {
		if (!formData.calendarAligned) return;
		if (!canCalendarAlign) {
			updateField("calendarAligned", false);
		}
	}, [canCalendarAlign, formData.calendarAligned]);

	const tokenMaxLimitNum = formData.tokenMaxLimit;
	const requestMaxLimitNum = formData.requestMaxLimit;

	const hasDuplicateDuration = useMemo(() => {
		const seen = new Set<string>();
		return formData.budgets
			.filter((b) => b.max_limit !== undefined && b.max_limit !== null)
			.some((b) => {
				if (seen.has(b.reset_duration)) return true;
				seen.add(b.reset_duration);
				return false;
			});
	}, [formData.budgets]);

	const validator = useMemo(
		() =>
			new Validator([
				Validator.required(formData.name.trim(), t("customers.nameRequired")),
				Validator.custom(formData.isDirty, t("sheet.noChanges")),
				// Limits are validated only while they are offered. A governed customer's fields are
				// hidden, and the form still carries whatever the customer already has - validating that
				// would block an unrelated rename behind a value the operator cannot reach.
				...(editsLimits
					? [
							Validator.custom(!hasDuplicateDuration, t("sheet.uniqueResetPeriod")),
							...(formData.budgets.some((b) => b.max_limit !== undefined && b.max_limit !== null && b.max_limit < 0.01)
								? [Validator.custom(false, t("sheet.budgetMaxLimit"))]
								: []),
							...(formData.tokenMaxLimit !== undefined && formData.tokenMaxLimit !== null
								? [
										Validator.minValue(tokenMaxLimitNum ?? 0, 1, t("sheet.tokenMaxLimit")),
										Validator.required(formData.tokenResetDuration, t("sheet.tokenResetRequired")),
									]
								: []),
							...(formData.requestMaxLimit !== undefined && formData.requestMaxLimit !== null
								? [
										Validator.minValue(requestMaxLimitNum ?? 0, 1, t("sheet.requestMaxLimit")),
										Validator.required(formData.requestResetDuration, t("sheet.requestResetRequired")),
									]
								: []),
						]
					: []),
			]),
		[editsLimits, formData, hasDuplicateDuration, tokenMaxLimitNum, requestMaxLimitNum, t],
	);

	const updateField = <K extends keyof CustomerFormData>(field: K, value: CustomerFormData[K]) => {
		if (field === "name") {
			setNameError(null);
		}
		setFormData((prev) => ({ ...prev, [field]: value }));
	};

	// A budget config change on an existing customer is when clearing accumulated
	// spend becomes a meaningful choice; creating one has no usage to reset.
	const budgetsChanged = () => {
		if (!isEditing || !customer) return false;
		const signature = (rows: { max_limit?: number | null; reset_duration?: string; reset_config?: { quarter_start_month?: number } }[]) =>
			[...rows]
				.map((r) => `${r.max_limit ?? ""}:${r.reset_duration ?? ""}:${r.reset_config?.quarter_start_month ?? ""}`)
				.sort()
				.join("|");
		const next = formData.budgets.filter((b) => b.max_limit !== undefined && b.max_limit !== null);
		return signature(next) !== signature(customer.budgets ?? []);
	};

	const handleSubmit = async (e: React.FormEvent) => {
		e.preventDefault();

		if (!validator.isValid()) {
			toast.error(validator.getFirstError());
			return;
		}

		if (editsLimits && budgetsChanged()) {
			resetPrompt.ask(true);
			return;
		}
		await saveCustomer(false);
	};

	const saveCustomer = async (resetBudgetUsage: boolean) => {
		const budgetRequests: CreateBudgetRequest[] = formData.budgets
			.filter((b) => b.max_limit !== undefined && b.max_limit !== null)
			.map((b) => ({ id: b.id, max_limit: b.max_limit!, reset_duration: b.reset_duration, reset_config: b.reset_config }));

		try {
			if (isEditing && customer && !editsLimits) {
				await updateCustomer({ customerId: customer.id, data: { name: formData.name } }).unwrap();
				toast.success(t("customers.updated"));
			} else if (isEditing && customer) {
				const updateData: UpdateCustomerRequest = {
					name: formData.name,
					calendar_aligned: formData.calendarAligned,
					budgets: budgetRequests,
					// Only sent when the operator explicitly chose to clear spend.
					reset_budget_usage: resetBudgetUsage || undefined,
				};

				const hadRateLimit = !!customer.rate_limit;
				const hasRateLimit =
					(tokenMaxLimitNum !== undefined && tokenMaxLimitNum !== null) ||
					(requestMaxLimitNum !== undefined && requestMaxLimitNum !== null);
				if (hasRateLimit) {
					updateData.rate_limit = {
						token_max_limit: tokenMaxLimitNum,
						token_reset_duration: tokenMaxLimitNum !== undefined && tokenMaxLimitNum !== null ? formData.tokenResetDuration : undefined,
						...excludeCachedReadTokensField(tokenMaxLimitNum, formData.excludeCachedReadTokens),
						request_max_limit: requestMaxLimitNum,
						request_reset_duration:
							requestMaxLimitNum !== undefined && requestMaxLimitNum !== null ? formData.requestResetDuration : undefined,
					};
				} else if (hadRateLimit) {
					updateData.rate_limit = {} as UpdateCustomerRequest["rate_limit"];
				}

				await updateCustomer({ customerId: customer.id, data: updateData }).unwrap();
				toast.success(t("customers.updated"));
			} else {
				const createData: CreateCustomerRequest = editsLimits
					? { name: formData.name, calendar_aligned: formData.calendarAligned, budgets: budgetRequests }
					: { name: formData.name };

				if (
					editsLimits &&
					((tokenMaxLimitNum !== undefined && tokenMaxLimitNum !== null) ||
						(requestMaxLimitNum !== undefined && requestMaxLimitNum !== null))
				) {
					createData.rate_limit = {
						token_max_limit: tokenMaxLimitNum,
						token_reset_duration: tokenMaxLimitNum !== undefined && tokenMaxLimitNum !== null ? formData.tokenResetDuration : undefined,
						...excludeCachedReadTokensField(tokenMaxLimitNum, formData.excludeCachedReadTokens),
						request_max_limit: requestMaxLimitNum,
						request_reset_duration:
							requestMaxLimitNum !== undefined && requestMaxLimitNum !== null ? formData.requestResetDuration : undefined,
					};
				}

				await createCustomer(createData).unwrap();
				toast.success(t("customers.created"));
			}

			onOpenChange(false);
			onSuccess?.();
		} catch (error: any) {
			// A 409 is a name clash only when the name could clash: on create, or on an edit that renames the
			// customer. Otherwise it is the route refusing limits on a customer governed another way (for
			// example a profile attached elsewhere since the sheet opened), which belongs in a toast, not
			// under the name field.
			const nameCouldClash = !isEditing || formData.name.trim() !== (customer?.name ?? "").trim();
			if (error?.status === 409 && nameCouldClash) {
				setNameError(getErrorMessage(error));
				return;
			}
			toast.error(getErrorMessage(error));
		}
	};

	const isSubmitDisabled = loading || !validator.isValid() || !hasPermission;

	const getTooltipMessage = () => {
		if (!hasPermission) return t("sheet.noPermission");
		if (loading) return t("sheet.saving");
		return validator.getFirstError() || t("sheet.fixValidation");
	};

	const showCalendarAlignToggle = canCalendarAlign;

	return (
		<Sheet open={open} onOpenChange={onOpenChange}>
			<SheetContent resizeKey="customer" className="max-w-[900px] p-0 pt-4 sm:max-w-2xl" data-testid="customer-dialog-content">
				<SheetHeader className="flex flex-col items-start px-0 py-4" headerClassName="mb-0 sticky -top-4 bg-card z-10 px-4 md:px-8">
					<SheetTitle className="flex items-center gap-2">
						{isEditing ? t("customers.sheet.editTitle") : t("customers.sheet.createTitle")}
						{customer?.id && <CopyableId id={customer.id} entityLabel="Customer" />}
					</SheetTitle>
					<SheetDescription>{isEditing ? t("customers.sheet.editDescription") : t("customers.sheet.createDescription")}</SheetDescription>
				</SheetHeader>

				<form onSubmit={handleSubmit} className="flex flex-1 flex-col">
					<div className="flex-1 px-4 py-4 md:px-8">
						<div className="space-y-6">
							<div className="space-y-4">
								<div className="space-y-2">
									<Label htmlFor="name">{t("customers.sheet.nameStar")}</Label>
									<Input
										id="name"
										data-testid="customer-name-input"
										placeholder={t("customers.sheet.namePlaceholder")}
										value={formData.name}
										maxLength={50}
										onChange={(e) => updateField("name", e.target.value)}
									/>
									{nameError && <p className="text-destructive text-sm">{nameError}</p>}
									<p className="text-muted-foreground text-sm">{t("customers.sheet.nameHelp")}</p>
								</div>
							</div>

							{editsLimits && (
								<>
									<MultiBudgetLines
										data-testid="customer-budgets"
										label={t("customers.sheet.budgetLimits")}
										lines={formData.budgets}
										onChange={(lines) => updateField("budgets", lines)}
									/>

									<NumberAndSelect
										id="tokenMaxLimit"
										dataTestId="customer-token-max-limit-input"
										label={t("sheet.maximumTokens")}
										value={formData.tokenMaxLimit}
										selectValue={formData.tokenResetDuration}
										onChangeNumber={(value) => updateField("tokenMaxLimit", value)}
										onChangeSelect={(value) => updateField("tokenResetDuration", value)}
										options={resetDurationOptions}
									/>
									{tokenMaxLimitNum !== undefined && tokenMaxLimitNum !== null && (
										<ExcludeCachedReadTokensToggle
											id="customer-exclude-cached-read-tokens-toggle"
											checked={formData.excludeCachedReadTokens}
											onCheckedChange={(checked) => updateField("excludeCachedReadTokens", checked)}
											data-testid="customer-exclude-cached-read-tokens-toggle"
										/>
									)}

									<NumberAndSelect
										id="requestMaxLimit"
										dataTestId="customer-request-max-limit-input"
										label={t("sheet.maximumRequests")}
										value={formData.requestMaxLimit}
										selectValue={formData.requestResetDuration}
										onChangeNumber={(value) => updateField("requestMaxLimit", value)}
										onChangeSelect={(value) => updateField("requestResetDuration", value)}
										options={resetDurationOptions}
									/>

									<CalendarAlignmentNotice
										enabled={formData.calendarAligned}
										durations={calendarWindowDurations([
											{
												budgets: formData.budgets,
												rate_limit: {
													token_max_limit: formData.tokenMaxLimit,
													token_reset_duration: formData.tokenResetDuration,
													request_max_limit: formData.requestMaxLimit,
													request_reset_duration: formData.requestResetDuration,
												},
											},
										])}
									/>
									{showCalendarAlignToggle && (
										<div className="flex items-center justify-between gap-4 rounded-md border px-3 py-2">
											<div className="space-y-0.5">
												<Label htmlFor="customer-calendar-aligned-toggle" className="text-sm font-normal">
													{t("sheet.alignToCalendar")}
												</Label>
												<p className="text-muted-foreground text-xs">{t("sheet.alignToCalendarHelp")}</p>
											</div>
											<Switch
												id="customer-calendar-aligned-toggle"
												checked={formData.calendarAligned}
												onCheckedChange={handleCalendarAlignedChange}
												data-testid="customer-calendar-aligned-toggle"
											/>
										</div>
									)}
								</>
							)}

							{limitsCheckFailed && (
								<div
									className="text-muted-foreground flex items-center justify-between gap-4 rounded-md border px-3 py-2 text-sm"
									data-testid="customer-limits-check-failed"
								>
									<p>{t("customers.sheet.limitsCheckFailed")}</p>
									{governance.retry && (
										<Button
											type="button"
											variant="outline"
											size="sm"
											onClick={governance.retry}
											data-testid="customer-limits-check-retry-btn"
										>
											{tCommon("retry")}
										</Button>
									)}
								</div>
							)}

							<AlertDialog open={showCalendarAlignWarning} onOpenChange={setShowCalendarAlignWarning}>
								<AlertDialogContent>
									<AlertDialogHeader>
										<AlertDialogTitle>{t("sheet.resetUsageTitle")}</AlertDialogTitle>
										<AlertDialogDescription>
											<Trans
												t={t}
												i18nKey="customers.sheet.calendarAlignHelp"
												components={{ bold0: <span className="font-semibold" />, bold1: <span className="font-semibold" /> }}
											/>
										</AlertDialogDescription>
									</AlertDialogHeader>
									<AlertDialogFooter>
										<AlertDialogCancel data-testid="customer-calendar-align-cancel-btn">{tCommon("cancel")}</AlertDialogCancel>
										<AlertDialogAction
											data-testid="customer-calendar-align-enable-btn"
											onClick={() => {
												updateField("calendarAligned", true);
												setShowCalendarAlignWarning(false);
											}}
										>
											{t("sheet.enableCalendarAlignment")}
										</AlertDialogAction>
									</AlertDialogFooter>
								</AlertDialogContent>
							</AlertDialog>
							<BudgetUsageResetDialog
								data-testid="customer-budget-reset-dialog"
								ownerLabel="customer"
								open={resetPrompt.isOpen}
								onOpenChange={resetPrompt.setOpen}
								onChoice={(resetUsage) => resetPrompt.resolve(() => saveCustomer(resetUsage))}
							/>
						</div>
					</div>

					<SheetFooter className="bg-card sticky bottom-0 flex-row justify-end gap-2 border-t px-4 py-4 md:px-6">
						<Button type="button" variant="outline" onClick={() => onOpenChange(false)} disabled={loading}>
							{tCommon("cancel")}
						</Button>
						<TooltipProvider>
							<Tooltip>
								<TooltipTrigger asChild>
									<span>
										<Button type="submit" disabled={isSubmitDisabled}>
											{loading ? t("sheet.saving") : isEditing ? t("customers.sheet.updateAction") : t("customers.sheet.createAction")}
										</Button>
									</span>
								</TooltipTrigger>
								{isSubmitDisabled && (
									<TooltipContent>
										<p>{getTooltipMessage()}</p>
									</TooltipContent>
								)}
							</Tooltip>
						</TooltipProvider>
					</SheetFooter>
				</form>
			</SheetContent>
		</Sheet>
	);
}