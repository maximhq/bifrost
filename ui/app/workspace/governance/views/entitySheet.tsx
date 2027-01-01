import { CalendarAlignmentNotice } from "@/components/calendarAlignmentNotice";
import { type ContentLoggingChoice, contentLoggingChoice, contentLoggingValue } from "@/components/contentLoggingSelect.utils";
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
import { EntityRecordSelector } from "@/components/entitySelectors/entityRecordSelector";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import BudgetUsageResetDialog from "@/components/ui/budgetUsageResetDialog";
import { useBudgetUsageResetPrompt } from "@/hooks/useBudgetUsageResetPrompt";
import { useEntityTypes } from "@/hooks/useEntityTypes";
import MultiBudgetLines, { BudgetLineEntry } from "@/components/ui/multibudgets";
import NumberAndSelect from "@/components/ui/numberAndSelect";
import { Sheet, SheetContent, SheetDescription, SheetFooter, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Switch } from "@/components/ui/switch";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import { resetDurationOptions, supportsCalendarAlignment } from "@/lib/constants/governance";
import { getErrorMessage } from "@/lib/store";
import { isSavedNotApplied } from "@/lib/store/apis/baseApi";
import { useLinkEntityMutation, useUnlinkEntityMutation, useUpdateEntityMutation } from "@/lib/store/apis/entitiesApi";
import type { EntityRecord, UpdateEntityRequest } from "@/lib/types/entities";
import type { CreateBudgetRequest } from "@/lib/types/governance";
import { entityRbacResource, entityRenameable, entityTestIdPrefix } from "@/lib/utils/entityRbac";
import { Validator } from "@/lib/utils/validation";
import { RbacOperation, useRbac } from "@enterprise/lib";
import { deepEqual } from "@/lib/utils/deepEqual";
import { useEffect, useMemo, useState } from "react";
import { Trans, useTranslation } from "react-i18next";
import { toast } from "sonner";
import { EntityContentLoggingField } from "./entityContentLoggingField";
import { parentChanges, parentIdsByType } from "./entityParents.utils";

interface EntitySheetProps {
	open: boolean;
	onOpenChange: (open: boolean) => void;
	entityType: string;
	typeName: string;
	record: EntityRecord;
	onSuccess?: () => void;
}

interface EntityFormData {
	name: string;
	budgets: BudgetLineEntry[];
	tokenMaxLimit: number | undefined;
	tokenResetDuration: string;
	requestMaxLimit: number | undefined;
	requestResetDuration: string;
	calendarAligned: boolean;
	contentLogging: ContentLoggingChoice;
	isDirty: boolean;
}

const createInitialState = (record?: EntityRecord | null): Omit<EntityFormData, "isDirty"> => {
	return {
		name: record?.name || "",
		budgets: (record?.budgets ?? []).map((b) => ({
			id: b.id,
			max_limit: b.max_limit,
			reset_duration: b.reset_duration,
			reset_config: b.reset_config,
		})),
		tokenMaxLimit: record?.rate_limit?.token_max_limit ?? undefined,
		tokenResetDuration: record?.rate_limit?.token_reset_duration || "1h",
		requestMaxLimit: record?.rate_limit?.request_max_limit ?? undefined,
		requestResetDuration: record?.rate_limit?.request_reset_duration || "1h",
		calendarAligned: record?.calendar_aligned ?? false,
		contentLogging: contentLoggingChoice(record?.disable_content_logging),
	};
};

// Edits a record's name and the limits it funds itself with. Builds without access profiles use it
// as the record's detail; a record is created by name first and gets its limits here.
export default function EntitySheet({ open, onOpenChange, entityType, typeName, record, onSuccess }: EntitySheetProps) {
	const renameable = entityRenameable(entityType);
	const { types, typeOf } = useEntityTypes();
	const parentTypes = types.filter((type) => (type.member_types ?? []).includes(entityType));
	const holdsPeople = typeOf(entityType)?.attachment === "users";
	const prefix = entityTestIdPrefix(entityType);
	const { t } = useTranslation("governance");
	const { t: tCommon } = useTranslation("common");
	const [initialState, setInitialState] = useState<Omit<EntityFormData, "isDirty">>(createInitialState(record));
	const [formData, setFormData] = useState<EntityFormData>({
		...createInitialState(record),
		isDirty: false,
	});
	const [nameError, setNameError] = useState<string | null>(null);
	// Parents are links, saved through their own routes rather than on the record.
	const [initialParents, setInitialParents] = useState(() => parentIdsByType(record));
	const [parents, setParents] = useState(initialParents);
	const parentsDirty = !deepEqual(initialParents, parents);

	const [showCalendarAlignWarning, setShowCalendarAlignWarning] = useState(false);
	// Defers the save until the operator says whether to clear accumulated spend.
	const resetPrompt = useBudgetUsageResetPrompt<boolean>();

	const hasPermission = useRbac(entityRbacResource(entityType), RbacOperation.Update);
	const [updateEntity, { isLoading: updating }] = useUpdateEntityMutation();
	const [linkEntity, { isLoading: linking }] = useLinkEntityMutation();
	const [unlinkEntity, { isLoading: unlinking }] = useUnlinkEntityMutation();
	const loading = updating || linking || unlinking;

	// Keyed on the record *id*, not the object: the list behind this sheet is
	// polled, so an unchanged record still arrives as a fresh object and an
	// identity-keyed reset would discard whatever the operator had typed.
	useEffect(() => {
		if (!open) return;
		const init = createInitialState(record);
		setInitialState(init);
		setFormData({ ...init, isDirty: false });
		setNameError(null);
		setInitialParents(parentIdsByType(record));
		setParents(parentIdsByType(record));
		// eslint-disable-next-line react-hooks/exhaustive-deps
	}, [open, record?.id]);

	const handleCalendarAlignedChange = (checked: boolean) => {
		if (checked && !initialState.calendarAligned) {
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
			requestMaxLimit: formData.requestMaxLimit,
			requestResetDuration: formData.requestResetDuration,
			calendarAligned: formData.calendarAligned,
			contentLogging: formData.contentLogging,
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
		formData.requestMaxLimit,
		formData.requestResetDuration,
		formData.calendarAligned,
		formData.contentLogging,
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
				Validator.required(formData.name.trim(), t("entities.nameRequired")),
				Validator.custom(formData.isDirty || parentsDirty, t("sheet.noChanges")),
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
			]),
		[formData, parentsDirty, hasDuplicateDuration, tokenMaxLimitNum, requestMaxLimitNum, t],
	);

	const updateField = <K extends keyof EntityFormData>(field: K, value: EntityFormData[K]) => {
		if (field === "name") {
			setNameError(null);
		}
		setFormData((prev) => ({ ...prev, [field]: value }));
	};

	// A budget config change is when clearing accumulated spend becomes a meaningful choice.
	const budgetsChanged = () => {
		const signature = (rows: { max_limit?: number | null; reset_duration?: string; reset_config?: { quarter_start_month?: number } }[]) =>
			[...rows]
				.map((r) => `${r.max_limit ?? ""}:${r.reset_duration ?? ""}:${r.reset_config?.quarter_start_month ?? ""}`)
				.sort()
				.join("|");
		const next = formData.budgets.filter((b) => b.max_limit !== undefined && b.max_limit !== null);
		return signature(next) !== signature(record.budgets ?? []);
	};

	const handleSubmit = async (e: React.FormEvent) => {
		e.preventDefault();

		if (!validator.isValid()) {
			toast.error(validator.getFirstError());
			return;
		}

		if (budgetsChanged()) {
			resetPrompt.ask(true);
			return;
		}
		await saveRecord(false);
	};

	const saveRecord = async (resetBudgetUsage: boolean) => {
		const budgetRequests: CreateBudgetRequest[] = formData.budgets
			.filter((b) => b.max_limit !== undefined && b.max_limit !== null)
			.map((b) => ({ id: b.id, max_limit: b.max_limit!, reset_duration: b.reset_duration, reset_config: b.reset_config }));

		try {
			const updateData: UpdateEntityRequest = {
				entityType,
				entityId: record.id,
				...(renameable && formData.name.trim() !== record.name ? { name: formData.name.trim() } : {}),
				calendar_aligned: formData.calendarAligned,
				// The API refuses a content-logging decision on types that hold other records.
				...(holdsPeople ? { disable_content_logging: contentLoggingValue(formData.contentLogging) } : {}),
				budgets: budgetRequests,
				// Only sent when the operator explicitly chose to clear spend.
				reset_budget_usage: resetBudgetUsage || undefined,
			};
			const hasRateLimit =
				(tokenMaxLimitNum !== undefined && tokenMaxLimitNum !== null) || (requestMaxLimitNum !== undefined && requestMaxLimitNum !== null);
			if (hasRateLimit) {
				updateData.rate_limit = {
					token_max_limit: tokenMaxLimitNum,
					token_reset_duration: tokenMaxLimitNum !== undefined && tokenMaxLimitNum !== null ? formData.tokenResetDuration : undefined,
					request_max_limit: requestMaxLimitNum,
					request_reset_duration:
						requestMaxLimitNum !== undefined && requestMaxLimitNum !== null ? formData.requestResetDuration : undefined,
				};
			} else if (record.rate_limit) {
				// Naming neither maximum removes the rate limit.
				updateData.rate_limit = { token_max_limit: null, request_max_limit: null };
			}
			// A write that saved but did not load yet must not stop the ones after it; it is reported once all ran.
			let notApplied: unknown;
			const save = async (write: () => Promise<unknown>) => {
				try {
					await write();
				} catch (error) {
					if (!isSavedNotApplied(error)) throw error;
					notApplied = error;
				}
			};
			if (formData.isDirty) await save(() => updateEntity(updateData).unwrap());
			if (parentsDirty) {
				const { link, unlink } = parentChanges(record, initialParents, parents);
				const ref = { entityType, entityId: record.id };
				for (const { type, id } of unlink) await save(() => unlinkEntity({ ...ref, parentType: type, parentId: id }).unwrap());
				for (const { type, id, primary } of link) {
					await save(() => linkEntity({ ...ref, parent_type: type, parent_id: id, is_primary: primary }).unwrap());
				}
			}
			if (notApplied) throw notApplied;
			toast.success(t("entities.updated", { name: formData.name.trim() }));
			onOpenChange(false);
			onSuccess?.();
		} catch (error: any) {
			if (isSavedNotApplied(error)) {
				toast.warning(getErrorMessage(error));
				onOpenChange(false);
				onSuccess?.();
				return;
			}
			// A 409 is a name clash only on a rename; otherwise it is the route refusing limits, a toast.
			const nameCouldClash = formData.name.trim() !== (record?.name ?? "").trim();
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
			<SheetContent className="max-w-[900px] p-0 pt-4 sm:max-w-2xl" resizeKey={entityType} data-testid={`${prefix}-detail-sheet`}>
				<SheetHeader className="flex flex-col items-start px-0 py-4" headerClassName="mb-0 sticky -top-4 bg-card z-10 px-4 md:px-8">
					<SheetTitle className="flex items-center gap-2">
						{t("entities.detailTitle", { name: typeName })}
						<CopyableId id={record.id} entityLabel={typeName} />
					</SheetTitle>
					<SheetDescription>{t("entities.detailDescription", { name: typeName.toLowerCase() })}</SheetDescription>
				</SheetHeader>

				<form onSubmit={handleSubmit} className="flex flex-1 flex-col">
					<div className="flex-1 px-4 py-4 md:px-8">
						<div className="space-y-6">
							<div className="space-y-4">
								<div className="space-y-2">
									<Label htmlFor="name">{t("entities.nameLabel")}</Label>
									<Input
										id="name"
										data-testid={`${prefix}-name-input`}
										placeholder={t("entities.namePlaceholder", { name: typeName })}
										value={formData.name}
										maxLength={50}
										disabled={!renameable}
										onChange={(e) => updateField("name", e.target.value)}
									/>
									{nameError && <p className="text-destructive text-sm">{nameError}</p>}
								</div>
							</div>

							{parentTypes.map((parentType) => (
								<div key={parentType.slug} className="space-y-2" data-testid={`${prefix}-parent-${parentType.slug}-selector`}>
									<Label>{parentType.name}</Label>
									<EntityRecordSelector
										entityType={parentType.slug}
										multiple
										value={parents[parentType.slug] ?? []}
										onChange={(ids) => setParents((prev) => ({ ...prev, [parentType.slug]: ids }))}
										fallbackOptions={(record.parents ?? [])
											.filter((parent) => parent.entity_type === parentType.slug)
											.map((parent) => ({ value: parent.id, label: parent.name || parent.id }))}
										disabled={!hasPermission || loading}
									/>
									<p className="text-muted-foreground text-xs">
										{t("entities.parentHelp", { parent: parentType.name.toLowerCase(), name: typeName.toLowerCase() })}
									</p>
								</div>
							))}

							<>
								<MultiBudgetLines
									data-testid={`${prefix}-budgets`}
									label={t("entities.budgetLimits")}
									lines={formData.budgets}
									onChange={(lines) => updateField("budgets", lines)}
								/>

								<NumberAndSelect
									id="tokenMaxLimit"
									dataTestId={`${prefix}-token-max-limit-input`}
									label={t("sheet.maximumTokens")}
									value={formData.tokenMaxLimit}
									selectValue={formData.tokenResetDuration}
									onChangeNumber={(value) => updateField("tokenMaxLimit", value)}
									onChangeSelect={(value) => updateField("tokenResetDuration", value)}
									options={resetDurationOptions}
								/>

								<NumberAndSelect
									id="requestMaxLimit"
									dataTestId={`${prefix}-request-max-limit-input`}
									label={t("sheet.maximumRequests")}
									value={formData.requestMaxLimit}
									selectValue={formData.requestResetDuration}
									onChangeNumber={(value) => updateField("requestMaxLimit", value)}
									onChangeSelect={(value) => updateField("requestResetDuration", value)}
									options={resetDurationOptions}
								/>

								{holdsPeople && (
									<EntityContentLoggingField
										entityType={entityType}
										typeName={typeName}
										value={formData.contentLogging}
										onValueChange={(choice) => updateField("contentLogging", choice)}
									/>
								)}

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
											<Label htmlFor={`${prefix}-calendar-aligned-toggle`} className="text-sm font-normal">
												{t("sheet.alignToCalendar")}
											</Label>
											<p className="text-muted-foreground text-xs">{t("sheet.alignToCalendarHelp")}</p>
										</div>
										<Switch
											id={`${prefix}-calendar-aligned-toggle`}
											checked={formData.calendarAligned}
											onCheckedChange={handleCalendarAlignedChange}
											data-testid={`${prefix}-calendar-aligned-toggle`}
										/>
									</div>
								)}
							</>

							<AlertDialog open={showCalendarAlignWarning} onOpenChange={setShowCalendarAlignWarning}>
								<AlertDialogContent>
									<AlertDialogHeader>
										<AlertDialogTitle>{t("sheet.resetUsageTitle")}</AlertDialogTitle>
										<AlertDialogDescription>
											<Trans
												t={t}
												i18nKey="entities.calendarAlignHelp"
												components={{ bold0: <span className="font-semibold" />, bold1: <span className="font-semibold" /> }}
											/>
										</AlertDialogDescription>
									</AlertDialogHeader>
									<AlertDialogFooter>
										<AlertDialogCancel data-testid={`${prefix}-calendar-align-cancel-btn`}>{tCommon("cancel")}</AlertDialogCancel>
										<AlertDialogAction
											data-testid={`${prefix}-calendar-align-enable-btn`}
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
								data-testid={`${prefix}-budget-reset-dialog`}
								ownerLabel={typeName.toLowerCase()}
								open={resetPrompt.isOpen}
								onOpenChange={resetPrompt.setOpen}
								onChoice={(resetUsage) => resetPrompt.resolve(() => saveRecord(resetUsage))}
							/>
						</div>
					</div>

					<SheetFooter className="bg-card sticky bottom-0 flex-row justify-end gap-2 border-t px-4 py-4 md:px-8">
						<Button type="button" variant="outline" onClick={() => onOpenChange(false)} disabled={loading}>
							{tCommon("cancel")}
						</Button>
						<TooltipProvider>
							<Tooltip>
								<TooltipTrigger asChild>
									<span>
										<Button type="submit" disabled={isSubmitDisabled} data-testid={`${prefix}-save-btn`}>
											{loading ? t("sheet.saving") : t("entities.save")}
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