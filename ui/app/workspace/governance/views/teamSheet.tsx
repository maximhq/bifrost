import { CalendarAlignmentNotice } from "@/components/calendarAlignmentNotice";
import { calendarWindowDurations, isMultiUnitDuration } from "@/lib/constants/governance";
import { CustomerSelector } from "@/components/entitySelectors/customerSelector";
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
import { ContentLoggingSelect } from "@/components/contentLoggingSelect";
import { ExcludeCachedReadTokensToggle } from "@/components/excludeCachedReadTokensToggle";
import { type ContentLoggingChoice, contentLoggingChoice, contentLoggingValue } from "@/components/contentLoggingSelect.utils";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import NumberAndSelect from "@/components/ui/numberAndSelect";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Switch } from "@/components/ui/switch";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import BudgetUsageResetDialog from "@/components/ui/budgetUsageResetDialog";
import { useBudgetUsageResetPrompt } from "@/hooks/useBudgetUsageResetPrompt";
import QuarterStartSelect from "@/components/ui/quarterStartSelect";
import { budgetResetDurationOptions, resetDurationOptions, supportsCalendarAlignment } from "@/lib/constants/governance";
import { getErrorMessage, useCreateTeamMutation, useUpdateTeamMutation } from "@/lib/store";
import { CreateTeamRequest, Team, UpdateTeamRequest } from "@/lib/types/governance";
import { budgetSignature, excludeCachedReadTokensField, formatCurrency } from "@/lib/utils/governance";
import { Validator } from "@/lib/utils/validation";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { formatDistanceToNow } from "date-fns";
import { dateFnsLocale } from "@/lib/i18n/dateLocale";
import { deepEqual } from "@/lib/utils/deepEqual";
import { useEffect, useMemo, useRef, useState } from "react";
import { Trans, useTranslation } from "react-i18next";
import { toast } from "sonner";
import { v4 as uuid } from "uuid";
import { getLocale } from "@/lib/i18n";

interface TeamSheetProps {
	team?: Team | null;
	onSave: () => void;
	onCancel: () => void;
}

// One editable budget row; teams own multiple, each keyed by reset_duration
// on the wire. The client-side `id` is stable across re-renders and equals
// the persisted budget's id for existing rows, or a fresh UUID for new ones —
// used as the React key and for matching against `team.budgets` when we need
// to distinguish "already persisted" from "just added in the form".
interface TeamBudgetRow {
	id: string;
	maxLimit: number | undefined;
	resetDuration: string;
	/** Fiscal quarter definition; only meaningful when resetDuration is quarterly. */
	resetConfig?: { quarter_start_month?: number };
}

interface TeamFormData {
	name: string;
	customerId: string;
	// Multi-budget: each row has a unique reset_duration on submit
	budgets: TeamBudgetRow[];
	// Rate Limit
	tokenMaxLimit: number | undefined;
	tokenResetDuration: string;
	excludeCachedReadTokens: boolean;
	requestMaxLimit: number | undefined;
	requestResetDuration: string;
	// Team-wide: applies to all team budgets and the team rate limit
	calendarAligned: boolean;
	contentLogging: ContentLoggingChoice;
	isDirty: boolean;
}

// Helper function to create initial state
const createInitialState = (team?: Team | null): Omit<TeamFormData, "isDirty"> => {
	return {
		name: team?.name || "",
		customerId: team?.customer_id || "",
		budgets:
			team?.budgets?.map((b) => ({
				id: b.id,
				maxLimit: b.max_limit,
				resetDuration: b.reset_duration,
				resetConfig: b.reset_config,
			})) ?? [],
		// Rate Limit
		tokenMaxLimit: team?.rate_limit?.token_max_limit ?? undefined,
		tokenResetDuration: team?.rate_limit?.token_reset_duration || "1h",
		excludeCachedReadTokens: team?.rate_limit?.exclude_cached_read_tokens ?? false,
		requestMaxLimit: team?.rate_limit?.request_max_limit ?? undefined,
		requestResetDuration: team?.rate_limit?.request_reset_duration || "1h",
		calendarAligned: team?.calendar_aligned ?? false,
		contentLogging: contentLoggingChoice(team?.disable_content_logging),
	};
};

export default function TeamSheet({ team, onSave, onCancel }: TeamSheetProps) {
	const { t, i18n } = useTranslation("governance");
	const { t: tCommon } = useTranslation("common");
	const isEditing = !!team;
	const [initialState, setInitialState] = useState<Omit<TeamFormData, "isDirty">>(createInitialState(team));
	const [formData, setFormData] = useState<TeamFormData>({
		...initialState,
		isDirty: false,
	});
	const [nameError, setNameError] = useState<string | null>(null);

	// Keyed on the team *id*, not the object: this sheet is fed from a polled
	// list, so an unchanged team still arrives as a fresh object every few
	// seconds and an identity-keyed reset would discard in-progress edits.
	const seededTeamIdRef = useRef<string | null | undefined>(undefined);
	useEffect(() => {
		const teamId = team?.id ?? null;
		if (seededTeamIdRef.current === teamId) return;
		seededTeamIdRef.current = teamId;
		const nextInitial = createInitialState(team);
		setInitialState(nextInitial);
		setFormData({ ...nextInitial, isDirty: false });
		setNameError(null);
		setShowCalendarAlignWarning(false);
	}, [team]);

	const hasCreateAccess = useRbac(RbacResource.Teams, RbacOperation.Create);
	const hasUpdateAccess = useRbac(RbacResource.Teams, RbacOperation.Update);
	const hasPermission = isEditing ? hasUpdateAccess : hasCreateAccess;

	// RTK Query hooks
	const [createTeam, { isLoading: isCreating }] = useCreateTeamMutation();
	const [updateTeam, { isLoading: isUpdating }] = useUpdateTeamMutation();
	const loading = isCreating || isUpdating;

	// Team-wide calendar-align toggle: confirmation only fires on the off→on
	// transition for an existing team (mirrors the VK sheet behavior).
	const [showCalendarAlignWarning, setShowCalendarAlignWarning] = useState(false);
	// Defers the save until the operator says whether to clear accumulated spend.
	// The payload is a marker rather than the form data: this sheet keeps its own
	// formData state, which the save reads directly.
	const resetPrompt = useBudgetUsageResetPrompt<boolean>();

	const updateBudgetRow = (idx: number, patch: Partial<TeamBudgetRow>) => {
		setFormData((prev) => {
			const next = prev.budgets.map((row, i) => (i === idx ? { ...row, ...patch } : row));
			return { ...prev, budgets: next };
		});
	};

	const addBudgetRow = () => {
		setFormData((prev) => ({
			...prev,
			budgets: [
				...prev.budgets,
				{
					id: uuid(),
					maxLimit: undefined,
					resetDuration: "1M",
				},
			],
		}));
	};

	const removeBudgetRow = (idx: number) => {
		setFormData((prev) => ({
			...prev,
			budgets: prev.budgets.filter((_, i) => i !== idx),
		}));
	};

	// Whether anything on the form can align to a calendar: a filled budget or rate limit on a window
	// with a calendar boundary. The toggle is shown only then.
	const canCalendarAlign = useMemo(() => {
		const hasAlignableBudget = formData.budgets.some(
			(b) =>
				b.maxLimit !== undefined &&
				b.maxLimit !== null &&
				(supportsCalendarAlignment(b.resetDuration) || isMultiUnitDuration(b.resetDuration)),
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

	// With nothing left that can align, the team is not calendar aligned in any meaningful sense, so
	// the hidden toggle is turned off rather than left to submit calendar_aligned: true - the same as
	// the customer and virtual key sheets do.
	useEffect(() => {
		if (formData.calendarAligned && !canCalendarAlign) {
			updateField("calendarAligned", false);
		}
		// eslint-disable-next-line react-hooks/exhaustive-deps
	}, [canCalendarAlign, formData.calendarAligned]);

	const handleCalendarAlignedChange = (checked: boolean) => {
		// Warn only on the persisted false→true transition. Toggling off then
		// back on within the same edit session doesn't reset on save (the backend
		// snap also runs only on the persisted transition), so no warning needed.
		if (checked && isEditing && !initialState.calendarAligned) {
			setShowCalendarAlignWarning(true);
		} else {
			updateField("calendarAligned", checked);
		}
	};

	// Track isDirty state
	useEffect(() => {
		const currentData: Omit<TeamFormData, "isDirty"> = {
			name: formData.name,
			customerId: formData.customerId,
			budgets: formData.budgets,
			tokenMaxLimit: formData.tokenMaxLimit,
			tokenResetDuration: formData.tokenResetDuration,
			excludeCachedReadTokens: formData.excludeCachedReadTokens,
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
		formData.customerId,
		formData.budgets,
		formData.tokenMaxLimit,
		formData.tokenResetDuration,
		formData.excludeCachedReadTokens,
		formData.requestMaxLimit,
		formData.requestResetDuration,
		formData.calendarAligned,
		formData.contentLogging,
		initialState,
	]);

	const tokenMaxLimitNum = formData.tokenMaxLimit;
	const requestMaxLimitNum = formData.requestMaxLimit;

	// Validation
	const validator = useMemo(() => {
		// Per-row budget validation plus cross-row uniqueness on reset_duration.
		const budgetValidators = formData.budgets.flatMap((row, idx) => {
			if (row.maxLimit === undefined || row.maxLimit === null) return [];
			return [
				Validator.minValue(row.maxLimit, 0.01, t("sheet.budgetNMaxLimit", { n: idx + 1 })),
				Validator.required(row.resetDuration, t("sheet.budgetNResetRequired", { n: idx + 1 })),
			];
		});
		const populatedDurations = formData.budgets.filter((r) => r.maxLimit !== undefined && r.maxLimit !== null).map((r) => r.resetDuration);
		const uniqueDurations = new Set(populatedDurations).size;

		return new Validator([
			Validator.required(formData.name.trim(), t("teams.nameRequired")),
			Validator.custom(formData.isDirty, t("sheet.noChanges")),
			...budgetValidators,
			Validator.custom(uniqueDurations === populatedDurations.length, t("sheet.distinctResetDuration")),

			// Rate limit validation - token limits
			...(formData.tokenMaxLimit !== undefined && formData.tokenMaxLimit !== null
				? [
						Validator.minValue(tokenMaxLimitNum || 0, 1, t("sheet.tokenMaxLimit")),
						Validator.required(formData.tokenResetDuration, t("sheet.tokenResetRequired")),
					]
				: []),

			// Rate limit validation - request limits
			...(formData.requestMaxLimit !== undefined && formData.requestMaxLimit !== null
				? [
						Validator.minValue(requestMaxLimitNum || 0, 1, t("sheet.requestMaxLimit")),
						Validator.required(formData.requestResetDuration, t("sheet.requestResetRequired")),
					]
				: []),
		]);
	}, [formData, tokenMaxLimitNum, requestMaxLimitNum, t]);

	const updateField = <K extends keyof TeamFormData>(field: K, value: TeamFormData[K]) => {
		if (field === "name") {
			setNameError(null);
		}
		setFormData((prev) => ({ ...prev, [field]: value }));
	};

	// Whether this save changes budget configuration on an existing team, which is
	// when clearing accumulated spend is a meaningful choice. Creating a team has
	// no usage to reset, and a save that leaves budgets alone should not ask.
	// Compared without ids on purpose: form rows carry none while persisted rows do,
	// so including them would report a change on every save. The shared signature
	// folds in the fiscal quarter, which a limit-and-duration comparison misses -
	// moving Q1 from April to July reschedules the reset without touching either.
	const budgetsChanged = () => {
		if (!isEditing || !team) return false;
		const next = formData.budgets
			.filter((r) => r.maxLimit !== undefined && r.maxLimit !== null)
			.map((r) => ({ max_limit: r.maxLimit, reset_duration: r.resetDuration, reset_config: r.resetConfig }));
		const current = (team.budgets ?? []).map((b) => ({
			max_limit: b.max_limit ?? undefined,
			reset_duration: b.reset_duration,
			reset_config: b.reset_config,
		}));
		return budgetSignature(next) !== budgetSignature(current);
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
		await saveTeam(false);
	};

	const saveTeam = async (resetBudgetUsage: boolean) => {
		// Serialize budget rows whose max_limit was filled in — rows left blank
		// are silently dropped (the backend treats the slice as authoritative).
		const submittableBudgets = formData.budgets
			.filter((r) => r.maxLimit !== undefined && r.maxLimit !== null)
			.map((r) => ({
				id: team?.budgets?.some((budget) => budget.id === r.id) ? r.id : undefined,
				max_limit: r.maxLimit as number,
				reset_duration: r.resetDuration,
				// Only quarterly windows may carry a quarter definition; the API rejects it elsewhere.
				reset_config: r.resetDuration.endsWith("Q") ? r.resetConfig : undefined,
			}));

		try {
			if (isEditing && team) {
				// Update existing team
				const updateData: UpdateTeamRequest = {
					name: formData.name,
					customer_id: formData.customerId || undefined,
					// Always send: backend treats `budgets` as a full replacement.
					budgets: submittableBudgets,
					// Team-wide setting that governs both team budgets and the team rate limit.
					calendar_aligned: formData.calendarAligned,
					// Only sent when the operator explicitly chose to clear spend.
					reset_budget_usage: resetBudgetUsage || undefined,
					// Always sent: null clears a decision back to inherit.
					disable_content_logging: contentLoggingValue(formData.contentLogging),
				};

				// Detect rate limit changes using had/has pattern
				const hadRateLimit = !!team.rate_limit;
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
					updateData.rate_limit = {} as UpdateTeamRequest["rate_limit"];
				}

				await updateTeam({ teamId: team.id, data: updateData }).unwrap();
				toast.success(t("teams.updated"));
			} else {
				// Create new team
				const createData: CreateTeamRequest = {
					name: formData.name,
					customer_id: formData.customerId || undefined,
					budgets: submittableBudgets.length > 0 ? submittableBudgets : undefined,
					// Team-wide setting that governs both team budgets and the team rate limit.
					calendar_aligned: formData.calendarAligned,
					...(formData.contentLogging !== "inherit" ? { disable_content_logging: formData.contentLogging === "disabled" } : {}),
				};

				// Add rate limit if enabled (token or request limits)
				if (
					(tokenMaxLimitNum !== undefined && tokenMaxLimitNum !== null) ||
					(requestMaxLimitNum !== undefined && requestMaxLimitNum !== null)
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

				await createTeam(createData).unwrap();
				toast.success(t("teams.created"));
			}

			onSave();
		} catch (error: any) {
			if (error?.status === 409) {
				setNameError(getErrorMessage(error));
				return;
			}
			toast.error(getErrorMessage(error));
		}
	};

	return (
		<Sheet open onOpenChange={(open) => !open && onCancel()}>
			<SheetContent
				resizeKey="team"
				className="flex w-full flex-col gap-4 overflow-x-hidden p-0 pt-4"
				data-testid="team-sheet-content"
				onInteractOutside={(e) => e.preventDefault()}
				onEscapeKeyDown={() => onCancel()}
			>
				<SheetHeader className="flex flex-col items-start px-0 py-4" headerClassName="mb-0 sticky -top-4 bg-card z-10 px-4 md:px-8">
					<SheetTitle className="flex items-center gap-2">
						{isEditing ? t("teams.sheet.editTitle") : t("teams.sheet.createTitle")}
						{team?.id && <CopyableId id={team.id} entityLabel="Team" />}
					</SheetTitle>
					<SheetDescription>{isEditing ? t("teams.sheet.editDescription") : t("teams.sheet.createDescription")}</SheetDescription>
				</SheetHeader>

				<form onSubmit={handleSubmit} className="flex h-full flex-col gap-6">
					<div className="grow space-y-6 px-4 md:px-8">
						{/* Basic Information */}
						<div className="flex flex-col gap-6">
							<div className="space-y-2">
								<Label htmlFor="name">{t("teams.sheet.nameStar")}</Label>
								<Input
									id="name"
									placeholder={t("teams.sheet.namePlaceholder")}
									value={formData.name}
									maxLength={50}
									onChange={(e) => updateField("name", e.target.value)}
									data-testid="team-name-input"
								/>
								{nameError && <p className="text-destructive text-sm">{nameError}</p>}
							</div>

							{/* Customer Assignment — searchable/paginated, so the sheet never
							    depends on the caller having fetched every customer up front. */}
							<div className="space-y-2">
								<Label htmlFor="customer">{t("teams.sheet.customerOptional")}</Label>
								<div className="flex items-center gap-2" data-testid="team-customer-selector">
									<CustomerSelector
										value={formData.customerId}
										onChange={(value) => updateField("customerId", value)}
										// The team row embeds its customer, so an existing assignment
										// renders a name instead of a raw UUID before any fetch.
										fallbackOption={
											team?.customer_id
												? {
														value: team.customer_id,
														label: team.customer?.name ?? team.customer_id,
													}
												: null
										}
										className="min-w-0 flex-1"
									/>
									{formData.customerId && (
										<Button
											type="button"
											variant="ghost"
											size="sm"
											onClick={() => updateField("customerId", "")}
											data-testid="team-customer-clear-btn"
										>
											{t("sheet.clear")}
										</Button>
									)}
								</div>
								<p className="text-muted-foreground text-sm">{t("teams.sheet.customerHelp")}</p>
							</div>
						</div>

						{/* Multi-budget configuration: one row per budget, each keyed by reset_duration */}
						<div className="space-y-3">
							<div className="flex items-center justify-between">
								<Label>{t("sheet.budgets")}</Label>
								<button
									type="button"
									onClick={addBudgetRow}
									className="text-primary text-xs font-medium hover:underline"
									data-testid="team-add-budget-btn"
								>
									{t("sheet.addBudget")}
								</button>
							</div>
							{formData.budgets.length === 0 && <p className="text-muted-foreground text-xs">{t("sheet.noBudgets")}</p>}
							{formData.budgets.map((row, idx) => (
								<div key={row.id} className="space-y-2 rounded-md border p-3" data-testid={`team-budget-row-${idx}`}>
									<div className="flex items-start gap-2">
										<div className="flex-1">
											<NumberAndSelect
												id={`budgetMaxLimit-${idx}`}
												label={t("sheet.budgetNLabel", { n: idx + 1 })}
												value={row.maxLimit}
												selectValue={row.resetDuration}
												onChangeNumber={(value) => updateBudgetRow(idx, { maxLimit: value })}
												onChangeSelect={(value) =>
													updateBudgetRow(idx, {
														resetDuration: value,
														// Drop a stale definition when leaving a quarterly window.
														resetConfig: value.endsWith("Q") ? row.resetConfig : undefined,
													})
												}
												options={budgetResetDurationOptions}
												dataTestId={`budget-max-limit-input-${idx}`}
											/>
										</div>
										<button
											type="button"
											onClick={() => removeBudgetRow(idx)}
											className="text-muted-foreground hover:text-destructive mt-6 text-xs font-medium"
											data-testid={`team-remove-budget-btn-${idx}`}
										>
											{t("plugins.remove")}
										</button>
									</div>
									{row.resetDuration.endsWith("Q") && (
										<QuarterStartSelect
											data-testid={`team-budget-quarter-config-${idx}`}
											value={row.resetConfig?.quarter_start_month}
											onChange={(month) => updateBudgetRow(idx, { resetConfig: { quarter_start_month: month } })}
										/>
									)}
								</div>
							))}
						</div>

						{/* Rate Limit Configuration - Token Limits */}
						<NumberAndSelect
							id="tokenMaxLimit"
							dataTestId="team-token-max-limit-input"
							label={t("sheet.maximumTokens")}
							value={formData.tokenMaxLimit}
							selectValue={formData.tokenResetDuration}
							onChangeNumber={(value) => updateField("tokenMaxLimit", value)}
							onChangeSelect={(value) => updateField("tokenResetDuration", value)}
							options={resetDurationOptions}
						/>
						{tokenMaxLimitNum !== undefined && tokenMaxLimitNum !== null && (
							<ExcludeCachedReadTokensToggle
								id="team-exclude-cached-read-tokens-toggle"
								checked={formData.excludeCachedReadTokens}
								onCheckedChange={(checked) => updateField("excludeCachedReadTokens", checked)}
								data-testid="team-exclude-cached-read-tokens-toggle"
							/>
						)}

						{/* Rate Limit Configuration - Request Limits */}
						<NumberAndSelect
							id="requestMaxLimit"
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
									budgets: formData.budgets.map((b) => ({ max_limit: b.maxLimit, reset_duration: b.resetDuration })),
									rate_limit: {
										token_max_limit: formData.tokenMaxLimit,
										token_reset_duration: formData.tokenResetDuration,
										request_max_limit: formData.requestMaxLimit,
										request_reset_duration: formData.requestResetDuration,
									},
								},
							])}
						/>
						{/* Calendar alignment — team-wide setting that applies to all team budgets and the team rate limit */}
						{(() => {
							if (!canCalendarAlign) return null;
							return (
								<div className="flex items-center justify-between gap-4 rounded-md border px-3 py-2">
									<div className="space-y-0.5">
										<Label htmlFor="team-calendar-aligned-toggle" className="text-sm font-normal">
											{t("sheet.alignToCalendar")}
										</Label>
										<p className="text-muted-foreground text-xs">{t("sheet.alignToCalendarHelp")}</p>
									</div>
									<Switch
										id="team-calendar-aligned-toggle"
										checked={formData.calendarAligned}
										onCheckedChange={handleCalendarAlignedChange}
										data-testid="team-calendar-aligned-toggle"
									/>
								</div>
							);
						})()}

						<div className="space-y-2">
							<Label htmlFor="team-content-logging">{t("sheet.contentLogging")}</Label>
							<ContentLoggingSelect
								id="team-content-logging"
								value={formData.contentLogging}
								onValueChange={(choice) => updateField("contentLogging", choice)}
								labels={{
									inherit: t("sheet.contentLoggingInherit"),
									off: t("sheet.contentLoggingOff"),
									on: t("sheet.contentLoggingOn"),
								}}
								testIdPrefix="team-content-logging"
							/>
							<p className="text-muted-foreground text-xs">{t("sheet.contentLoggingHelp")}</p>
						</div>

						{/* Warning dialog shown when enabling calendar alignment on an existing team */}
						<AlertDialog open={showCalendarAlignWarning} onOpenChange={setShowCalendarAlignWarning}>
							<AlertDialogContent>
								<AlertDialogHeader>
									<AlertDialogTitle>{t("sheet.resetUsageTitle")}</AlertDialogTitle>
									<AlertDialogDescription>
										<Trans
											t={t}
											i18nKey="teams.sheet.calendarAlignHelp"
											components={{ bold0: <span className="font-semibold" />, bold1: <span className="font-semibold" /> }}
										/>
									</AlertDialogDescription>
								</AlertDialogHeader>
								<AlertDialogFooter>
									<AlertDialogCancel data-testid="team-calendar-align-cancel-btn">{tCommon("cancel")}</AlertDialogCancel>
									<AlertDialogAction
										data-testid="team-calendar-align-enable-btn"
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
							data-testid="team-budget-reset-dialog"
							ownerLabel="team"
							open={resetPrompt.isOpen}
							onOpenChange={resetPrompt.setOpen}
							onChoice={(resetUsage) => resetPrompt.resolve(() => saveTeam(resetUsage))}
						/>

						{/* Current Usage Section (only shown when editing with existing limits) */}
						{isEditing && ((team?.budgets && team.budgets.length > 0) || team?.rate_limit) && (
							<div className="bg-muted/50 space-y-4 rounded-lg border p-4">
								<p className="text-sm font-medium">{t("sheet.currentUsage")}</p>
								<div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
									{team?.budgets?.map((b) => (
										<div key={b.id} className="space-y-1">
											<p className="text-muted-foreground text-xs">{t("sheet.budgetDuration", { duration: b.reset_duration })}</p>
											<div className="flex items-center gap-2">
												<span className="font-mono text-sm">
													{formatCurrency(b.current_usage)} / {formatCurrency(b.max_limit)}
												</span>
												<Badge variant={b.max_limit > 0 && b.current_usage >= b.max_limit ? "destructive" : "default"} className="text-xs">
													{b.max_limit > 0 ? Math.round((b.current_usage / b.max_limit) * 100) : 0}%
												</Badge>
											</div>
											<p className="text-muted-foreground text-xs">
												{t("sheet.lastReset")}{" "}
												{formatDistanceToNow(new Date(b.last_reset), {
													addSuffix: true,
													locale: dateFnsLocale(i18n.language),
												})}
											</p>
										</div>
									))}
									{team?.rate_limit?.token_max_limit && (
										<div className="space-y-1">
											<p className="text-muted-foreground text-xs">{t("sheet.tokens")}</p>
											<div className="flex items-center gap-2">
												<span className="font-mono text-sm">
													{team.rate_limit.token_current_usage.toLocaleString(getLocale())} /{" "}
													{team.rate_limit.token_max_limit.toLocaleString(getLocale())}
												</span>
												<Badge
													variant={
														team.rate_limit.token_max_limit > 0 && team.rate_limit.token_current_usage >= team.rate_limit.token_max_limit
															? "destructive"
															: "default"
													}
													className="text-xs"
												>
													{team.rate_limit.token_max_limit > 0
														? Math.round((team.rate_limit.token_current_usage / team.rate_limit.token_max_limit) * 100)
														: 0}
													%
												</Badge>
											</div>
											<p className="text-muted-foreground text-xs">
												{t("sheet.lastReset")}{" "}
												{formatDistanceToNow(new Date(team.rate_limit.token_last_reset), {
													addSuffix: true,
													locale: dateFnsLocale(i18n.language),
												})}
											</p>
										</div>
									)}
									{team?.rate_limit?.request_max_limit && (
										<div className="space-y-1">
											<p className="text-muted-foreground text-xs">{t("sheet.requests")}</p>
											<div className="flex items-center gap-2">
												<span className="font-mono text-sm">
													{team.rate_limit.request_current_usage.toLocaleString(getLocale())} /{" "}
													{team.rate_limit.request_max_limit.toLocaleString(getLocale())}
												</span>
												<Badge
													variant={
														team.rate_limit.request_max_limit > 0 &&
														team.rate_limit.request_current_usage >= team.rate_limit.request_max_limit
															? "destructive"
															: "default"
													}
													className="text-xs"
												>
													{team.rate_limit.request_max_limit > 0
														? Math.round((team.rate_limit.request_current_usage / team.rate_limit.request_max_limit) * 100)
														: 0}
													%
												</Badge>
											</div>
											<p className="text-muted-foreground text-xs">
												{t("sheet.lastReset")}{" "}
												{formatDistanceToNow(new Date(team.rate_limit.request_last_reset), {
													addSuffix: true,
													locale: dateFnsLocale(i18n.language),
												})}
											</p>
										</div>
									)}
								</div>
							</div>
						)}
					</div>

					<div className="border-border bg-card sticky bottom-0 z-10 border-t px-4 py-4 md:px-8">
						<div className="flex justify-end gap-2">
							<Button type="button" variant="outline" onClick={onCancel} disabled={loading}>
								{tCommon("cancel")}
							</Button>
							<TooltipProvider>
								<Tooltip>
									<TooltipTrigger asChild>
										<span className="inline-block">
											<Button type="submit" disabled={loading || !validator.isValid() || !hasPermission} data-testid="team-save-btn">
												{loading ? t("sheet.saving") : isEditing ? t("teams.sheet.updateAction") : t("teams.sheet.createAction")}
											</Button>
										</span>
									</TooltipTrigger>
									{(loading || !validator.isValid() || !hasPermission) && (
										<TooltipContent>
											<p>
												{!hasPermission
													? t("sheet.noPermission")
													: loading
														? t("sheet.saving")
														: validator.getFirstError() || t("sheet.fixValidation")}
											</p>
										</TooltipContent>
									)}
								</Tooltip>
							</TooltipProvider>
						</div>
					</div>
				</form>
			</SheetContent>
		</Sheet>
	);
}