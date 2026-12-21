import { Button } from "@/components/ui/button";
import { Form, FormControl, FormDescription, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Separator } from "@/components/ui/separator";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Switch } from "@/components/ui/switch";
import { getErrorMessage } from "@/lib/store";
import {
	useSetModelRouterRoutingMutation,
	useSetModelRouterTargetsMutation,
	useUpdateModelRouterMutation,
} from "@/lib/store/apis/governanceApi";
import { useGetAllKeysQuery, useGetProvidersQuery } from "@/lib/store/apis/providersApi";
import {
	isConditionalRouter,
	keepsInboundModel,
	MODEL_ROUTER_EMPTY_TARGETS,
	ModelRouter,
	withInboundModel,
} from "@/lib/types/modelRouters";
import { RoutingScope } from "@/lib/types/routing";
import { modelRouterSheetSchema, type ModelRouterSheetFormSchema } from "@/lib/types/schemas";
import { validateRateLimitAndBudgetRules, validateRoutingRegexes } from "@/lib/utils/celConverterRouting";
import { MAX_TTFT_TIMEOUT_MS, parseTTFTTimeoutInput, summarizeTargetsTTFT } from "@/lib/utils/routing";
import { normalizeRuleGroupQuery } from "@/lib/utils/ruleGroupQuery";
import { zodResolver } from "@hookform/resolvers/zod";
import { LoaderCircle } from "lucide-react";
import { type ReactNode, useCallback, useMemo, useState } from "react";
import { type Control, useForm, useWatch } from "react-hook-form";
import { Trans, useTranslation } from "react-i18next";
import type { RuleGroupType } from "react-querybuilder";
import { toast } from "sonner";
import { ConditionalRouterFields, useConditionalRouterEditor } from "./conditionalRouterForm";
import { ConditionBuilder, initialConditionMode, ScopeEntityField, ScopeSelect, TTFTCutoffField } from "./formParts";
import { RouterIdentityFields } from "./routerIdentityFields";
import {
	hasRouterSheetChanges,
	type RouterCondition,
	routerIdentityChanges,
	routerSheetChanges,
	routerSheetDefaults,
	routingSaveOrder,
	withSavedRouting,
} from "./routerSheet.utils";
import {
	TierTargetErrors,
	TierTargetFormData,
	TierTargetsEditor,
	toTierTargetForms,
	toTierTargetPayload,
	validateTierTargets,
} from "./tierTargetsEditor";
import { withRouterTTFT } from "./tierTargets";

interface RouterSheetProps {
	router: ModelRouter;
	onClose: () => void;
	// Without the right to update routers, the sheet shows the router and saves nothing.
	canUpdate: boolean;
	// Called after a save, with whether it turned the router on.
	onSaved?: (result: { turnedOn: boolean }) => void;
}

// RouterSheet edits a router, from the list or its page: its details (name,
// description, on or off), which requests it takes (chaining, scope, priority
// and condition), and where it sends them: a conditional router's targets,
// fallbacks and first-token cutoff, or the model each tier of a classifier
// router gets. A classifier router's classifier and suggestions are larger and
// keep their tabs. Mount it only while it is open, so each opening starts from
// the saved router.
export function RouterSheet(props: RouterSheetProps) {
	return isConditionalRouter(props.router) ? <ConditionalRouterSheet {...props} /> : <ClassifierRouterSheet {...props} />;
}

// RouterSheetFrame is the sheet around either kind of router's fields: its
// title, the fields (disabled while a save runs, since the sheet closes after
// it and an edit made meanwhile would be lost), and Cancel and Save, with what
// stopped the last save beside them.
function RouterSheetFrame({
	children,
	canUpdate,
	dirty,
	isSaving,
	error,
	onClose,
	onSave,
}: {
	children: ReactNode;
	canUpdate: boolean;
	dirty: boolean;
	isSaving: boolean;
	error: string | null;
	onClose: () => void;
	onSave: () => void;
}) {
	const { t: tc } = useTranslation("common");
	const { t: tmr } = useTranslation("models", { keyPrefix: "routing.modelRouters" });
	return (
		<Sheet open onOpenChange={(open) => !open && !isSaving && onClose()}>
			<SheetContent
				resizeKey="model-router"
				className="flex w-full min-w-1/2 flex-col gap-4 overflow-x-hidden p-0 pt-4"
				data-testid="model-router-sheet"
			>
				<SheetHeader className="flex flex-col items-start py-4" headerClassName="mb-0 sticky -top-4 bg-card z-10 px-4 md:px-8">
					<SheetTitle>{tmr("sheet.title")}</SheetTitle>
					<SheetDescription>{tmr("sheet.description")}</SheetDescription>
				</SheetHeader>

				<form
					onSubmit={(event) => {
						event.preventDefault();
						onSave();
					}}
					className="flex grow flex-col"
					noValidate
				>
					<fieldset disabled={!canUpdate || isSaving} className="m-0 flex min-w-0 grow flex-col gap-6 border-0 px-4 pt-0 pb-6 md:px-8">
						{children}
					</fieldset>

					<div className="bg-card sticky bottom-0 flex flex-wrap items-center justify-end gap-3 border-t px-4 py-4 md:px-8">
						{error && (
							<p className="text-destructive mr-auto text-sm" role="alert" data-testid="model-router-sheet-error">
								{error}
							</p>
						)}
						<Button type="button" variant="outline" onClick={onClose} disabled={isSaving} data-testid="model-router-sheet-cancel-button">
							{canUpdate ? tc("cancel") : tc("close")}
						</Button>
						{canUpdate && (
							<Button type="submit" disabled={!dirty || isSaving} data-testid="model-router-sheet-save-button">
								{isSaving && <LoaderCircle className="h-4 w-4 animate-spin" />}
								{tmr("sheet.update")}
							</Button>
						)}
					</div>
				</form>
			</SheetContent>
		</Sheet>
	);
}

// RouterDetailsFields are a router's details, the same for every kind of
// router: its name and description, and whether it is on.
function RouterDetailsFields({
	control,
	enabled,
	onEnabledChange,
}: {
	control: Control<ModelRouterSheetFormSchema>;
	enabled: boolean;
	onEnabledChange: (enabled: boolean) => void;
}) {
	const { t: tcr } = useTranslation("models", { keyPrefix: "routing.modelRouters.conditional" });
	return (
		<>
			<RouterIdentityFields control={control} />
			<div className="flex items-center justify-between gap-4 rounded-lg border p-4">
				<div className="space-y-0.5">
					<Label htmlFor="model-router-sheet-enabled">{tcr("enabledLabel")}</Label>
					<p className="text-muted-foreground text-sm">{tcr("enabledHelp")}</p>
				</div>
				<Switch
					id="model-router-sheet-enabled"
					checked={enabled}
					onCheckedChange={onEnabledChange}
					data-testid="model-router-sheet-enabled-switch"
				/>
			</div>
		</>
	);
}

// renameError puts a refused rename under the name field and any other
// refusal beside the sheet's buttons.
function renameError(message: string, setNameError: (message: string) => void, setSubmitError: (message: string) => void) {
	if (/name/i.test(message)) setNameError(message);
	else setSubmitError(message);
}

// ConditionalRouterSheet is a conditional router's sheet: its details above
// its whole routing form. A save sends the routing and the targets first
// (useConditionalRouterEditor, which sends the switch only when it moved),
// then the name and description, each part only when it changed. The name is
// checked before anything is sent, so a save rarely stops between the two; if
// it does, the sheet stays open with the error, and a retry sends again
// whatever still differs from the router as the sheet opened.
function ConditionalRouterSheet({ router, onClose, canUpdate, onSaved }: RouterSheetProps) {
	const { t: tmr } = useTranslation("models", { keyPrefix: "routing.modelRouters" });
	const [updateRouter] = useUpdateModelRouterMutation();
	const editor = useConditionalRouterEditor(router);
	// The router as the sheet opened, which the name and description are compared with.
	const [opened] = useState(router);
	const form = useForm<ModelRouterSheetFormSchema>({
		resolver: zodResolver(modelRouterSheetSchema),
		defaultValues: routerSheetDefaults(opened),
	});
	const values = useWatch({ control: form.control }) as ModelRouterSheetFormSchema;
	const [submitError, setSubmitError] = useState<string | null>(null);
	const [isSaving, setIsSaving] = useState(false);
	const saving = isSaving || editor.isSaving;
	const dirty = editor.dirty || routerIdentityChanges(opened, values) !== undefined;

	const save = form.handleSubmit(async (checked) => {
		setSubmitError(null);
		setIsSaving(true);
		try {
			if (editor.dirty && !(await editor.save())) return;
			const identity = routerIdentityChanges(opened, checked);
			if (identity) {
				try {
					await updateRouter({ id: router.id, ...identity }).unwrap();
				} catch (err) {
					renameError(
						getErrorMessage(err),
						(message) => form.setError("name", { message }),
						(message) => setSubmitError(tmr("sheet.saveFailed", { error: message })),
					);
					return;
				}
			}
			const turnedOn = editor.form.enabled && !opened.routing.enabled;
			toast.success(turnedOn ? tmr("turnedOn", { name: identity?.name ?? router.name }) : tmr("sheet.saved"), { position: "top-right" });
			onSaved?.({ turnedOn });
			onClose();
		} finally {
			setIsSaving(false);
		}
	});

	return (
		<RouterSheetFrame
			canUpdate={canUpdate}
			dirty={dirty}
			isSaving={saving}
			error={submitError}
			onClose={onClose}
			onSave={() => void save()}
		>
			<Form {...form}>
				<RouterDetailsFields
					control={form.control}
					enabled={editor.form.enabled}
					onEnabledChange={(enabled) => editor.setForm((current) => ({ ...current, enabled }))}
				/>
			</Form>
			<ConditionalRouterFields
				key={editor.fieldsKey}
				form={editor.form}
				onChange={editor.setForm}
				condition={editor.condition}
				onConditionChange={editor.setCondition}
				initialCondition={editor.initialCondition}
				errors={editor.errors}
				celError={editor.celError}
				onTTFTEdited={editor.markTTFTEdited}
				ttftMixed={editor.ttftMixed}
				disabled={!canUpdate || saving}
				showEnabled={false}
				requireTarget={false}
			/>
		</RouterSheetFrame>
	);
}

// sameTargets reports whether two tier target lists save the same.
const sameTargets = (a: TierTargetFormData[], b: TierTargetFormData[]) =>
	JSON.stringify(toTierTargetPayload(a)) === JSON.stringify(toTierTargetPayload(b));

// ClassifierRouterSheet is a classifier router's sheet: its details, which
// requests it takes, and the model each tier gets, with what a request whose
// tier has none does.
//
// Edits are compared with a baseline kept in state: the router as it was when
// the sheet opened, with each part a save has already sent taken in, never the
// router prop, which is live query data and may refresh while the sheet is
// open (comparing with it would send untouched fields back over a change saved
// elsewhere meanwhile).
//
// A save sends only what changed: the routing first, on its own endpoint,
// since a taken priority or a bad condition is refused there and shown under
// its field; then the tier targets; then the name and description. The name is
// checked before anything is sent, so a save rarely stops part way; if it does,
// the sheet stays open with the error and what was saved taken into the
// baseline, so a field switched back before the retry is sent as the reversal
// it is.
function ClassifierRouterSheet({ router, onClose, canUpdate, onSaved }: RouterSheetProps) {
	const { t } = useTranslation("models");
	const { t: tmr } = useTranslation("models", { keyPrefix: "routing.modelRouters" });
	const { t: tcr } = useTranslation("models", { keyPrefix: "routing.modelRouters.conditional" });
	const { t: trt } = useTranslation("models", { keyPrefix: "routing.modelRouters.routing" });
	const [setRouting] = useSetModelRouterRoutingMutation();
	const [setTargets] = useSetModelRouterTargetsMutation();
	const [updateRouter] = useUpdateModelRouterMutation();
	const { data: providersData = [] } = useGetProvidersQuery();
	const { data: keys = [] } = useGetAllKeysQuery();
	const configuredProviders = useMemo(() => providersData.map((provider) => provider.name), [providersData]);

	const [opened] = useState(router);
	const [openedMode] = useState(() => initialConditionMode(opened.routing));
	// The condition the builder opens with; the builder keeps its own state after that.
	const [initialCondition] = useState<RouterCondition>(() => ({
		mode: openedMode,
		celExpression: opened.routing.cel_expression ?? "",
		query: normalizeRuleGroupQuery(opened.routing.query),
	}));
	const [baseline, setBaseline] = useState(opened);
	const [baselineMode, setBaselineMode] = useState(openedMode);
	const form = useForm<ModelRouterSheetFormSchema>({
		resolver: zodResolver(modelRouterSheetSchema),
		defaultValues: routerSheetDefaults(opened),
	});
	const values = useWatch({ control: form.control }) as ModelRouterSheetFormSchema;
	const [condition, setCondition] = useState<RouterCondition>(initialCondition);
	const [savedTargets, setSavedTargets] = useState(() => toTierTargetForms(opened.targets));
	const [targets, setTargetForms] = useState<TierTargetFormData[]>(savedTargets);
	const [targetErrors, setTargetErrors] = useState<TierTargetErrors>({});
	// The router's one first-token cutoff as typed, and as it opened: the one its
	// targets share, or empty when they differ (each then keeps its own until edited).
	const [loadedTTFT] = useState(() => summarizeTargetsTTFT(opened.targets).ms?.toString() ?? "");
	const [ttft, setTTFT] = useState(loadedTTFT);
	const [ttftEdited, setTTFTEdited] = useState(false);
	const [ttftError, setTTFTError] = useState<string | undefined>();
	const [celError, setCelError] = useState<string | null>(null);
	const [submitError, setSubmitError] = useState<string | null>(null);
	const [isSaving, setIsSaving] = useState(false);

	// The targets as they would be saved, each with the router's cutoff.
	const routedTargets = withRouterTTFT(targets, ttft, loadedTTFT, ttftEdited);
	const targetsChanged = !sameTargets(routedTargets, savedTargets);
	// A cutoff that is not valid sends what an empty one does, so it counts as a change on its own:
	// Save stays on, and saving shows why it is refused.
	const dirty =
		hasRouterSheetChanges(routerSheetChanges(baseline, values, condition, baselineMode)) ||
		targetsChanged ||
		parseTTFTTimeoutInput(ttft) === null;

	const handleQueryChange = useCallback((expression: string, query: RuleGroupType) => {
		setCondition((current) => ({ ...current, celExpression: expression, query }));
		setCelError(null);
	}, []);

	const save = form.handleSubmit(async (checked) => {
		setSubmitError(null);
		const tierErrors = validateTierTargets(targets, t);
		setTargetErrors(tierErrors);
		const badTTFT = parseTTFTTimeoutInput(ttft) === null;
		setTTFTError(badTTFT ? t("routing.ttftInvalid", { max: MAX_TTFT_TIMEOUT_MS }) : undefined);
		if (Object.keys(tierErrors).length > 0 || badTTFT) return;
		// Builder-only checks read the visual query; a typed CEL expression is
		// checked by the gateway on save.
		if (condition.mode === "builder") {
			const regexErrors = validateRoutingRegexes(condition.query);
			if (regexErrors.length > 0) return void toast.error(t("routing.invalidRegex", { errors: regexErrors.join("\n") }));
			const ruleErrors = validateRateLimitAndBudgetRules(condition.query);
			if (ruleErrors.length > 0) return void toast.error(t("routing.invalidRuleConfig", { errors: ruleErrors.join("\n") }));
		}
		const toSend = routerSheetChanges(baseline, checked, condition, baselineMode);
		const { before, after } = routingSaveOrder(toSend.routing, targetsChanged);
		setIsSaving(true);
		try {
			if (before) {
				try {
					await setRouting({ id: router.id, routing: before }).unwrap();
				} catch (err) {
					const message = getErrorMessage(err);
					if (condition.mode === "cel" && /cel expression/i.test(message)) setCelError(message);
					else if (/priority/i.test(message)) form.setError("priority", { message });
					else setSubmitError(tmr("sheet.saveFailed", { error: message }));
					return;
				}
				setBaseline((current) => withSavedRouting(current, before));
				if (before.cel_expression !== undefined) setBaselineMode(condition.mode);
			}
			if (targetsChanged) {
				try {
					await setTargets({ id: router.id, targets: toTierTargetPayload(routedTargets) }).unwrap();
				} catch (err) {
					setSubmitError(tmr("sheet.saveFailed", { error: getErrorMessage(err) }));
					return;
				}
				setSavedTargets(routedTargets);
			}
			if (after) {
				try {
					await setRouting({ id: router.id, routing: after }).unwrap();
				} catch (err) {
					setSubmitError(tmr("sheet.saveFailed", { error: getErrorMessage(err) }));
					return;
				}
				setBaseline((current) => withSavedRouting(current, after));
			}
			if (toSend.identity) {
				try {
					await updateRouter({ id: router.id, ...toSend.identity }).unwrap();
				} catch (err) {
					renameError(
						getErrorMessage(err),
						(message) => form.setError("name", { message }),
						(message) => setSubmitError(tmr("sheet.saveFailed", { error: message })),
					);
					return;
				}
			}
			const turnedOn = toSend.routing?.enabled === true;
			const name = toSend.identity?.name ?? router.name;
			toast.success(turnedOn ? tmr("turnedOn", { name }) : tmr("sheet.saved"), { position: "top-right" });
			onSaved?.({ turnedOn });
			onClose();
		} finally {
			setIsSaving(false);
		}
	});

	return (
		<RouterSheetFrame
			canUpdate={canUpdate}
			dirty={dirty}
			isSaving={isSaving}
			error={submitError}
			onClose={onClose}
			onSave={() => void save()}
		>
			<Form {...form}>
				<RouterDetailsFields
					control={form.control}
					enabled={values.enabled}
					onEnabledChange={(enabled) => form.setValue("enabled", enabled)}
				/>

				<div className="flex items-center justify-between rounded-lg border p-4">
					<div className="space-y-0.5">
						<Label htmlFor="model-router-routing-chain">{tcr("chainLabel")}</Label>
						<p className="text-muted-foreground text-sm">{tcr("chainHelp")}</p>
					</div>
					<Switch
						id="model-router-routing-chain"
						checked={values.chain}
						onCheckedChange={(chain) => form.setValue("chain", chain)}
						data-testid="model-router-routing-chain-switch"
					/>
				</div>

				<div className="flex items-center justify-between gap-4 rounded-lg border p-4">
					<div className="min-w-0 flex-1 space-y-0.5">
						<Label htmlFor="model-router-routing-keep-inbound-model">{tcr("keepInboundModelLabel")}</Label>
						<p className="text-muted-foreground text-sm">{tcr("keepInboundModelHelp")}</p>
					</div>
					<Switch
						className="shrink-0"
						id="model-router-routing-keep-inbound-model"
						checked={keepsInboundModel(values.target_selection)}
						onCheckedChange={(on) => form.setValue("target_selection", withInboundModel(values.target_selection, on))}
						data-testid="model-router-routing-keep-inbound-model-switch"
					/>
				</div>

				<div className="grid grid-cols-1 gap-4 md:grid-cols-2">
					<FormField
						control={form.control}
						name="scope"
						render={({ field }) => (
							<ScopeSelect
								id="model-router-routing-scope"
								value={field.value}
								onChange={(scope) => {
									field.onChange(scope);
									form.setValue("scope_id", "");
									form.clearErrors("scope_id");
								}}
								testId="model-router-routing-scope-select"
							/>
						)}
					/>
					<FormField
						control={form.control}
						name="priority"
						render={({ field }) => (
							<FormItem className="gap-3">
								<FormLabel>{t("routing.priority")}</FormLabel>
								<FormControl>
									<Input {...field} type="number" min={0} data-testid="model-router-routing-priority-input" />
								</FormControl>
								<FormDescription className="text-xs">{tcr("priorityHelp")}</FormDescription>
								<FormMessage data-testid="model-router-routing-priority-error" />
							</FormItem>
						)}
					/>
				</div>

				{values.scope !== RoutingScope.Global && (
					<FormField
						control={form.control}
						name="scope_id"
						render={({ field, fieldState }) => (
							<ScopeEntityField
								scope={values.scope}
								value={field.value}
								onChange={(scopeId) => {
									field.onChange(scopeId);
									form.clearErrors("scope_id");
								}}
								error={fieldState.error?.message}
								userInputTestId="model-router-routing-scope-user-input"
							/>
						)}
					/>
				)}

				<Separator />

				<div className="space-y-3">
					<Label>{t("routing.ruleBuilder")}</Label>
					<p className="text-muted-foreground text-sm">{tcr("conditionHelp")}</p>
					<ConditionBuilder
						initialQuery={initialCondition.query}
						onChange={handleQueryChange}
						providers={configuredProviders}
						models={[]}
						allowCustomModels
						allowCelMode
						initialMode={initialCondition.mode}
						initialCel={initialCondition.celExpression}
						onModeChange={(mode) => {
							setCondition((current) => ({ ...current, mode }));
							setCelError(null);
						}}
						celError={celError}
					/>
					<p className="text-muted-foreground text-xs">
						<Trans i18nKey="routing.governanceNote" ns="models" components={{ strong: <strong /> }} />
					</p>
				</div>

				<Separator />

				<div className="space-y-3">
					<div>
						<Label>{t("routing.routingTargets")}</Label>
						<p className="text-muted-foreground mt-0.5 text-xs">{tmr("models.description")}</p>
					</div>
					<TierTargetsEditor
						targets={targets}
						onChange={setTargetForms}
						errors={targetErrors}
						configuredProviders={configuredProviders}
						keys={keys}
						emptyTarget={values.empty_target}
						disabled={!canUpdate || isSaving}
					/>
				</div>

				{/* Side by side, as scope and priority are. */}
				<div className="grid grid-cols-1 items-start gap-4 md:grid-cols-2">
					<TTFTCutoffField
						id="model-router-ttft"
						value={ttft}
						onChange={(value) => {
							setTTFT(value);
							setTTFTEdited(true);
							setTTFTError(undefined);
						}}
						error={ttftError}
						hasFallback={targets.some((target) => target.fallbacks.some((fallback) => fallback.provider.trim()))}
						mixed={!ttftEdited && summarizeTargetsTTFT(opened.targets).mixed}
					/>
					<FormField
						control={form.control}
						name="empty_target"
						render={({ field }) => (
							<FormItem className="gap-3">
								<FormLabel>{trt("emptyTargetColumn")}</FormLabel>
								<Select value={field.value} onValueChange={field.onChange} disabled={!canUpdate || isSaving}>
									<FormControl>
										<SelectTrigger className="w-full" data-testid="model-router-routing-empty-target-select">
											<SelectValue />
										</SelectTrigger>
									</FormControl>
									<SelectContent>
										{MODEL_ROUTER_EMPTY_TARGETS.map((value) => (
											<SelectItem key={value} value={value}>
												{trt(`emptyTarget.${value}`)}
											</SelectItem>
										))}
									</SelectContent>
								</Select>
								<FormDescription className="text-xs">{trt("emptyTargetHelp")}</FormDescription>
							</FormItem>
						)}
					/>
				</div>
			</Form>
		</RouterSheetFrame>
	);
}