import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { DecisionModelSelector, DecisionProviderSelector } from "@/components/ui/decisionModelSelector";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import { TagInput } from "@/components/ui/tagInput";
import { Textarea } from "@/components/ui/textarea";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import {
	COMPLEXITY_TIER_VALUES,
	DecisionGuidanceDefaults,
	DecisionTier,
	KeywordListKey,
	MAX_DECISION_CRITERIA_ITEMS,
	MAX_DECISION_DEFINITION_CHARACTERS,
	MAX_DECISION_PREVIOUS_MESSAGE_COUNT,
	MAX_LLM_PROMPT_CHARACTERS,
	SELF_HOSTED_DECISION_MODELS,
	TIER_PHRASE_LIST_DEFINITIONS,
} from "@/lib/types/complexityRouter";
import type { ModelProvider } from "@/lib/types/config";
import { cn } from "@/lib/utils";
import { useDecisionModelListing } from "@/hooks/useDecisionModelListing";
import { clefModelFromProvider, isDecisionProvider } from "@/lib/utils/decisionModelProviders";
import { Link } from "@tanstack/react-router";
import type { ParseKeys } from "i18next";
import { ArrowRight, Bot, Check, ChevronRight, Info, LoaderCircle, Pencil, RotateCcw, Scale, TriangleAlert, Waypoints } from "lucide-react";
import { useCallback, useState } from "react";
import { Trans, useTranslation } from "react-i18next";
import {
	Controller,
	useWatch,
	type Control,
	type FieldError,
	type FieldErrors,
	type UseFormRegister,
	type UseFormSetValue,
} from "react-hook-form";
import {
	decisionTimeoutFieldValue,
	type AnalyzerFormValues,
	type DecisionGuidanceFormValues,
	type DecisionProviderState,
} from "../formSchema";
import { FieldLabel, InfoTip, SectionHeading } from "./formPrimitives";

// The classifier editor's sections, used by the Complexity Router page and by
// model routers. Each binds to its page's single form.

// The three tier lists sit side by side, so each is a fixed-height scroll
// container rather than a fixed number of phrases: phrases wrap to different
// numbers of lines, and equal counts would leave the columns visibly uneven.
//
// This only evens out the lists themselves. The header above them varies too --
// a tier description that wraps to two lines pushes its list down by a line
// while its neighbours stay put -- so the cards stretch to the grid row and each
// is a flex column whose description grows to absorb the difference,
// bottom-aligning all three lists at any column width.
const PHRASE_LIST_HEIGHT = 300;

// Each decision-model tier card stacks two lists, so each gets under half the phrase
// list's height and a card stays about as tall as a phrase card.
const DECISION_LIST_HEIGHT = 140;

type ComplexityKey = ParseKeys<"models", {}, "routing.complexityUi">;

const DECISION_TIER_LABEL_KEYS = {
	SIMPLE: "tierSimple",
	MEDIUM: "tierMedium",
	COMPLEX: "tierComplex",
} as const satisfies Record<DecisionTier, ComplexityKey>;

const PHRASE_TIER_KEYS = {
	simple_keywords: { label: "tierSimple", description: "tierSimpleDesc" },
	medium_keywords: { label: "tierMedium", description: "tierMediumDesc" },
	complex_keywords: { label: "tierComplex", description: "tierComplexDesc" },
} as const satisfies Record<KeywordListKey, { label: ComplexityKey; description: ComplexityKey }>;

function testIdPart(value: string) {
	return value.replace(/_/g, "-");
}

interface PhraseTierGridProps {
	control: Control<AnalyzerFormValues>;
	errors: FieldErrors<AnalyzerFormValues>["keywords"];
}

// PhraseTierGrid is the semantic classifier's work surface: one editable list
// of reference phrases per tier.
export function PhraseTierGrid({ control, errors }: PhraseTierGridProps) {
	const { t: tcpx } = useTranslation("models", { keyPrefix: "routing.complexityUi" });
	return (
		<div className="space-y-3">
			<Alert variant="info" data-testid="complexity-router-phrase-defaults-callout">
				<Info className="h-4 w-4" />
				<AlertDescription>{tcpx("phraseDefaultsCallout")}</AlertDescription>
			</Alert>

			{/* Root-level phrase issues such as cross-tier duplicates have no single
			    field to attach to, so they render above the lists. */}
			{errors?.message && (
				<p className="text-destructive text-xs" data-testid="complexity-router-keywords-error">
					{errors.message}
				</p>
			)}

			{/* One column per tier, side by side: the three lists are read against
			    each other, and equal-width columns keep a phrase's tier obvious
			    from its position. */}
			<div className="grid items-stretch gap-3 md:grid-cols-3">
				{TIER_PHRASE_LIST_DEFINITIONS.map(({ key }) => {
					const label = tcpx(PHRASE_TIER_KEYS[key].label);
					const description = tcpx(PHRASE_TIER_KEYS[key].description);
					const fieldError = errors?.[key as KeywordListKey];
					const errorId = `keywords-${key}-error`;
					return (
						<div key={key} className="bg-card relative flex flex-col overflow-hidden rounded-sm border">
							<Controller
								control={control}
								name={`keywords.${key}` as const}
								rules={{
									validate: (value) => (value.length > 0 ? true : tcpx("phrasesEmpty", { tier: label })),
								}}
								render={({ field }) => (
									<div className="flex flex-1 flex-col space-y-2 p-4 pl-5">
										<div className="flex items-center justify-between">
											<span className="text-xs font-medium">{label}</span>
											<span className="text-muted-foreground font-mono text-[11px] tabular-nums">
												{tcpx("phraseCount", { count: field.value.length })}
											</span>
										</div>
										<p className="text-muted-foreground grow text-xs leading-relaxed">{description}</p>
										<TagInput
											data-testid={`complexity-router-keywords-${testIdPart(key)}-input`}
											value={field.value}
											onValueChange={field.onChange}
											listHeight={PHRASE_LIST_HEIGHT}
											submitOnComma={false}
											placeholder={tcpx("phrasePlaceholder")}
											aria-invalid={fieldError ? true : undefined}
											aria-describedby={fieldError ? errorId : undefined}
											className={cn(fieldError && "border-destructive")}
										/>
										{fieldError && (
											<p id={errorId} className="text-destructive text-xs">
												{fieldError.message}
											</p>
										)}
									</div>
								)}
							/>
						</div>
					);
				})}
			</div>
		</div>
	);
}

interface LLMPromptSectionProps {
	control: Control<AnalyzerFormValues>;
	error: FieldError | undefined;
	canUpdate: boolean;
	defaultPrompt: string;
	livePrompt: string;
	// Called on any operator edit, so a later status refresh never refills a
	// prompt the operator cleared on purpose.
	onEdit: () => void;
	onReset: () => void;
	// "primary" when the llm is the router's classifier; its prompt then decides every request.
	variant?: "primary" | "fallback";
}

// LLMPromptSection edits the llm classifier's system prompt: the fallback's,
// or, on a model router whose classifier is the llm, the primary one's. It
// needs width and room to iterate, so it sits on the page rather than in the
// sheet with the llm's other settings, and only shows while the llm runs.
export function LLMPromptSection({
	control,
	error,
	canUpdate,
	defaultPrompt,
	livePrompt,
	onEdit,
	onReset,
	variant = "fallback",
}: LLMPromptSectionProps) {
	const { t: tcpx } = useTranslation("models", { keyPrefix: "routing.complexityUi" });
	return (
		<div className="space-y-3">
			<SectionHeading
				title={tcpx(variant === "primary" ? "llmPromptTitle" : "fallbackPromptTitle")}
				description={tcpx(variant === "primary" ? "llmPromptDescription" : "fallbackPromptDescription")}
				aside={
					<Button
						type="button"
						variant="ghost"
						size="sm"
						onClick={onReset}
						disabled={!canUpdate || !defaultPrompt || livePrompt === defaultPrompt}
						data-testid="complexity-router-llm-prompt-reset-button"
					>
						<RotateCcw className="h-3.5 w-3.5" />
						{tcpx("resetToDefault")}
					</Button>
				}
			/>
			<Controller
				control={control}
				name="llm.prompt"
				render={({ field }) => (
					<Textarea
						data-testid="complexity-router-llm-prompt-input"
						rows={8}
						maxLength={MAX_LLM_PROMPT_CHARACTERS}
						value={field.value}
						onChange={(event) => {
							onEdit();
							field.onChange(event);
						}}
						onBlur={field.onBlur}
						ref={field.ref}
						disabled={!canUpdate}
						aria-invalid={error ? true : undefined}
						className={cn("font-mono text-xs leading-relaxed", error && "border-destructive focus-visible:ring-destructive")}
					/>
				)}
			/>
			{error ? (
				<p className="text-destructive text-xs">{error.message}</p>
			) : (
				<p className="text-muted-foreground text-xs leading-relaxed">
					{tcpx("fallbackPromptHelp")}{" "}
					<span className="font-mono tabular-nums">
						{livePrompt.length}/{MAX_LLM_PROMPT_CHARACTERS}
					</span>
				</p>
			)}
		</div>
	);
}

interface SessionRoutingCardProps {
	control: Control<AnalyzerFormValues>;
	errors: FieldErrors<AnalyzerFormValues>["session"];
	canUpdate: boolean;
}

// SessionRoutingCard toggles session-aware routing, which works the same on
// top of either classifier.
export function SessionRoutingCard({ control, errors, canUpdate }: SessionRoutingCardProps) {
	const { t: tcpx } = useTranslation("models", { keyPrefix: "routing.complexityUi" });
	return (
		<div className="bg-card flex items-center justify-between gap-6 rounded-sm border p-4">
			<div className="space-y-1">
				<FieldLabel htmlFor="complexity-router-session-enabled">{tcpx("sessionTitle")}</FieldLabel>
				<p className="text-muted-foreground max-w-3xl text-xs leading-relaxed">{tcpx("sessionHelp")}</p>
				{errors?.enabled && (
					<p id="complexity-router-session-enabled-error" className="text-destructive text-xs">
						{errors.enabled.message}
					</p>
				)}
			</div>
			<Controller
				control={control}
				name="session.enabled"
				render={({ field }) => (
					<Switch
						id="complexity-router-session-enabled"
						data-testid="complexity-router-session-enabled-switch"
						checked={field.value}
						onCheckedChange={field.onChange}
						disabled={!canUpdate}
						aria-invalid={errors?.enabled ? true : undefined}
						aria-describedby={errors?.enabled ? "complexity-router-session-enabled-error" : undefined}
					/>
				)}
			/>
		</div>
	);
}

const LAYA_MODELS: readonly string[] = SELF_HOSTED_DECISION_MODELS[0].models;

interface DecisionFieldsProps {
	control: Control<AnalyzerFormValues>;
	register: UseFormRegister<AnalyzerFormValues>;
	setValue: UseFormSetValue<AnalyzerFormValues>;
	errors: FieldErrors<AnalyzerFormValues>["decision"];
	canUpdate: boolean;
	// Every configured provider; the provider picker narrows it to decision providers.
	providers: ModelProvider[];
	// Ids of the selected provider's enabled keys, narrowing its model list to
	// what those keys may serve.
	providerKeyIds: string[];
}

// DecisionFields holds the decision model's settings: which model answers, and
// how much conversation it sees and for how long. They apply wherever the
// decision model runs, as the primary classifier or as the semantic fallback, so
// both places render this. The provider and model controls are the shared
// decision-model pickers, which decide what each provider offers.
export function DecisionFields({ control, register, setValue, errors, canUpdate, providers, providerKeyIds }: DecisionFieldsProps) {
	const { t } = useTranslation("models");
	const { t: tcpx } = useTranslation("models", { keyPrefix: "routing.complexityUi" });
	const providerName = useWatch({ control, name: "decision.provider" });
	const model = useWatch({ control, name: "decision.model" });
	// Stable, since the model picker selects a self-hosted provider's first listed model from an effect.
	const selectModel = useCallback(
		(next: string) => setValue("decision.model", next, { shouldDirty: true, shouldValidate: true }),
		[setValue],
	);
	const provider = providers.find((candidate) => candidate.name === providerName);
	const servesClef = clefModelFromProvider(provider) !== undefined;
	// Known only once the listing arrives, so the hint does not show while it loads or when it fails.
	const { listing, ready: listingReady } = useDecisionModelListing();
	const noDecisionProvider = listingReady && !providers.some((candidate) => isDecisionProvider(candidate, listing));

	return (
		<div className="grid gap-4 sm:grid-cols-2" data-testid="complexity-router-decision-fields">
			<div className="space-y-2">
				<FieldLabel htmlFor="decision-provider" tooltip={tcpx("decisionProviderTip")}>
					{t("modelCatalog.provider")}
				</FieldLabel>
				<Controller
					control={control}
					name="decision.provider"
					render={({ field }) => (
						<DecisionProviderSelector
							inputId="decision-provider"
							data-testid="complexity-router-decision-provider-select"
							providers={providers}
							value={field.value || ""}
							onChange={(next, defaultModel) => {
								field.onChange(next);
								setValue("decision.model", defaultModel, { shouldDirty: true });
							}}
							disabled={!canUpdate}
						/>
					)}
				/>
				{noDecisionProvider && (
					<p className="text-muted-foreground text-xs" data-testid="complexity-router-decision-no-provider">
						<Trans
							t={tcpx}
							i18nKey="noDecisionProvider"
							components={{ link: <Link to="/workspace/providers" className="text-primary underline-offset-2 hover:underline" /> }}
						/>
					</p>
				)}
				{errors?.provider && <p className="text-destructive text-xs">{errors.provider.message}</p>}
			</div>
			<div className="space-y-2">
				<FieldLabel htmlFor="decision-model" tooltip={tcpx("decisionModelTip")}>
					{t("modelCatalog.model")}
				</FieldLabel>
				<Controller
					control={control}
					name="decision.model"
					render={({ field }) => (
						<DecisionModelSelector
							inputId="decision-model"
							data-testid="complexity-router-decision-model-select"
							fixedModelTestId="complexity-router-decision-model-input"
							providerName={providerName}
							provider={provider}
							keys={providerKeyIds}
							value={field.value ?? ""}
							onChange={selectModel}
							disabled={!canUpdate}
						/>
					)}
				/>
				{servesClef && <p className="text-muted-foreground text-xs">{tcpx("clefUrlNote")}</p>}
				{LAYA_MODELS.includes(model) && (
					<p className="text-muted-foreground text-xs">{model === "english" ? tcpx("layaNoteEnglish") : tcpx("layaNoteOther")}</p>
				)}
				{errors?.model && <p className="text-destructive text-xs">{errors.model.message}</p>}
			</div>
			<div className="space-y-2">
				<FieldLabel htmlFor="decision-previous-message-count" tooltip={tcpx("decisionMaxMessagesTip")}>
					{tcpx("maxMessagesSend")}
				</FieldLabel>
				<Input
					id="decision-previous-message-count"
					data-testid="complexity-router-decision-previous-message-count-input"
					type="number"
					min={0}
					max={MAX_DECISION_PREVIOUS_MESSAGE_COUNT}
					step={1}
					{...register("decision.previous_message_count", { valueAsNumber: true })}
					disabled={!canUpdate}
					aria-invalid={errors?.previous_message_count ? true : undefined}
					className={cn("font-mono", errors?.previous_message_count && "border-destructive focus-visible:ring-destructive")}
				/>
				{errors?.previous_message_count && <p className="text-destructive text-xs">{errors.previous_message_count.message}</p>}
			</div>
			<div className="space-y-2">
				<FieldLabel htmlFor="decision-timeout" tooltip={tcpx("decisionTimeoutTip")}>
					{tcpx("classificationTimeout")}
				</FieldLabel>
				<Controller
					control={control}
					name="decision.timeout"
					render={({ field }) => (
						<Input
							id="decision-timeout"
							data-testid="complexity-router-decision-timeout-input"
							type="number"
							min={1}
							step={10}
							disabled={!canUpdate}
							value={decisionTimeoutFieldValue(field.value)}
							onChange={(event) => {
								const raw = event.target.value;
								field.onChange(raw === "" ? "" : `${raw}ms`);
							}}
							aria-invalid={errors?.timeout ? true : undefined}
							className={cn("font-mono", errors?.timeout && "border-destructive focus-visible:ring-destructive")}
						/>
					)}
				/>
				{errors?.timeout && <p className="text-destructive text-xs">{errors.timeout.message}</p>}
			</div>
			<div className="space-y-2">
				<FieldLabel htmlFor="decision-min-confidence" tooltip={tcpx("decisionMinConfidenceTip")}>
					{tcpx("confidenceThreshold")}
				</FieldLabel>
				<Input
					id="decision-min-confidence"
					data-testid="complexity-router-decision-min-confidence-input"
					type="number"
					min={0}
					max={1}
					step={0.01}
					{...register("decision.min_confidence", { valueAsNumber: true })}
					disabled={!canUpdate}
					aria-invalid={errors?.min_confidence ? true : undefined}
					className={cn("font-mono", errors?.min_confidence && "border-destructive focus-visible:ring-destructive")}
				/>
				{errors?.min_confidence && <p className="text-destructive text-xs">{errors.min_confidence.message}</p>}
			</div>
		</div>
	);
}

type DecisionListField = "signals" | "examples";

// Signals are traits to look for; examples are requests that have them. The
// tooltips say so because the two lists otherwise read as interchangeable.
const DECISION_LIST_FIELDS: Array<{
	field: DecisionListField;
	label: ComplexityKey;
	placeholder: ComplexityKey;
	tooltip: ComplexityKey;
}> = [
	{ field: "signals", label: "signalsLabel", placeholder: "signalsPlaceholder", tooltip: "signalsTip" },
	{ field: "examples", label: "examplesLabel", placeholder: "examplesPlaceholder", tooltip: "examplesTip" },
];

// sameList compares lists by value and order, matching the gateway's check
// for whether an override equals the shipped default.
function sameList(a: string[] | undefined, b: string[] | undefined) {
	if (!a || !b || a.length !== b.length) return false;
	return a.every((value, index) => value === b[index]);
}

// The form paths that hold per-tier decision criteria: the router's decision
// guidance, and the suggestions tier step's choices.
export type TierCriteriaPath = "decision.criteria" | "suggestions.tier_criteria";

interface DecisionDefinitionFieldProps {
	tier: DecisionTier;
	basePath: TierCriteriaPath;
	testIdPrefix: string;
	control: Control<AnalyzerFormValues>;
	error: string | undefined;
	canUpdate: boolean;
	edited: boolean;
	onReset: () => void;
}

// DecisionDefinitionField shows a tier's definition as plain text, like the
// semantic cards' tier descriptions, and turns into a textarea only while it
// is being edited. An invalid definition stays open so its error is visible.
function DecisionDefinitionField({
	tier,
	basePath,
	testIdPrefix,
	control,
	error,
	canUpdate,
	edited,
	onReset,
}: DecisionDefinitionFieldProps) {
	const { t: tcpx } = useTranslation("models", { keyPrefix: "routing.complexityUi" });
	const tierLabel = tcpx(DECISION_TIER_LABEL_KEYS[tier]);
	const [editing, setEditing] = useState(false);
	const open = editing || Boolean(error);
	const id = `${testIdPrefix}-${tier.toLowerCase()}-definition`;
	return (
		<Controller
			control={control}
			name={`${basePath}.${tier}.definition` as const}
			render={({ field }) => (
				<div className="flex flex-1 flex-col space-y-1.5">
					<div className="flex h-6 items-center justify-between">
						<label htmlFor={id} className="text-xs font-medium">
							{tierLabel}
						</label>
						<div className="flex items-center gap-1">
							{canUpdate && !open && (
								<Tooltip>
									<TooltipTrigger asChild>
										<Button
											type="button"
											variant="ghost"
											size="icon"
											className="size-6"
											aria-label={tcpx("definitionEditAria", { tier: tierLabel.toLowerCase() })}
											onClick={() => setEditing(true)}
											data-testid={`${testIdPrefix}-${tier.toLowerCase()}-definition-edit-button`}
										>
											<Pencil className="size-3" />
										</Button>
									</TooltipTrigger>
									<TooltipContent className="max-w-xs leading-relaxed">{tcpx("definitionTooltip", { tier: tierLabel })}</TooltipContent>
								</Tooltip>
							)}
							{edited && (
								<Tooltip>
									<TooltipTrigger asChild>
										<Button
											type="button"
											variant="ghost"
											size="icon"
											className="size-6"
											aria-label={tcpx("definitionResetAria", { tier: tierLabel.toLowerCase() })}
											onClick={onReset}
											disabled={!canUpdate}
											data-testid={`${testIdPrefix}-${tier.toLowerCase()}-definition-reset-button`}
										>
											<RotateCcw className="size-3" />
										</Button>
									</TooltipTrigger>
									<TooltipContent className="max-w-xs leading-relaxed">{tcpx("definitionResetTooltip")}</TooltipContent>
								</Tooltip>
							)}
						</div>
					</div>
					{open ? (
						<Textarea
							id={id}
							data-testid={`${testIdPrefix}-${tier.toLowerCase()}-definition-input`}
							rows={4}
							maxLength={MAX_DECISION_DEFINITION_CHARACTERS}
							autoFocus={editing}
							{...field}
							onBlur={() => {
								field.onBlur();
								setEditing(false);
							}}
							disabled={!canUpdate}
							aria-invalid={error ? true : undefined}
							className={cn("resize-none text-xs leading-relaxed", error && "border-destructive focus-visible:ring-destructive")}
						/>
					) : (
						// Grows like the phrase grid's description, so a definition that
						// wraps to an extra line does not push this card's lists below its
						// neighbours'.
						<p
							className={cn("text-muted-foreground grow text-xs leading-relaxed", canUpdate && "cursor-text")}
							onClick={() => canUpdate && setEditing(true)}
							data-testid={`${testIdPrefix}-${tier.toLowerCase()}-definition-text`}
						>
							{field.value}
						</p>
					)}
					{error && <p className="text-destructive text-xs">{error}</p>}
				</div>
			)}
		/>
	);
}

interface DecisionGuidanceSectionProps {
	control: Control<AnalyzerFormValues>;
	setValue: UseFormSetValue<AnalyzerFormValues>;
	errors: FieldErrors<AnalyzerFormValues>["decision"];
	canUpdate: boolean;
	// Undefined until the status endpoint answers, or when the gateway predates
	// decision_defaults; the editors stay hidden rather than showing empty lists.
	defaults: DecisionGuidanceDefaults | undefined;
	defaultsLoading: boolean;
	// Primary sits directly under the step header, which already titles it;
	// the fallback shares the page with other sections, so it keeps a heading.
	variant: "primary" | "fallback";
}

// DecisionGuidanceSection edits the half of Decision's request an operator may tune:
// each tier's definition, signals, and examples. The question, decision and
// context rules, and answer contract stay fixed server-side. It mirrors the phrase grid
// and the llm prompt editor so the page keeps one visual language.
export function DecisionGuidanceSection({
	control,
	setValue,
	errors,
	canUpdate,
	defaults,
	defaultsLoading,
	variant,
}: DecisionGuidanceSectionProps) {
	const { t: tcpx } = useTranslation("models", { keyPrefix: "routing.complexityUi" });
	const criteria = useWatch({ control, name: "decision.criteria" });
	const [fallbackOpen, setFallbackOpen] = useState(false);

	const isDefaultDefinition = (tier: DecisionTier) => criteria?.[tier]?.definition === defaults?.criteria[tier].definition;
	const isDefaultList = (tier: DecisionTier, field: DecisionListField) =>
		!!defaults && sameList(criteria?.[tier]?.[field], defaults.criteria[tier][field]);
	const isAllDefault = COMPLEXITY_TIER_VALUES.every(
		(tier) => isDefaultDefinition(tier) && DECISION_LIST_FIELDS.every(({ field }) => isDefaultList(tier, field)),
	);

	const resetList = (tier: DecisionTier, field: DecisionListField) => {
		if (!defaults) return;
		setValue(`decision.criteria.${tier}.${field}`, [...defaults.criteria[tier][field]], { shouldDirty: true, shouldValidate: true });
	};
	const resetDefinition = (tier: DecisionTier) => {
		if (!defaults) return;
		setValue(`decision.criteria.${tier}.definition`, defaults.criteria[tier].definition, { shouldDirty: true, shouldValidate: true });
	};
	const resetAll = () => {
		for (const tier of COMPLEXITY_TIER_VALUES) {
			resetDefinition(tier);
			for (const { field } of DECISION_LIST_FIELDS) resetList(tier, field);
		}
	};

	// Empty editors would read as "the decision model receives nothing" and invite saving that. Until
	// the shipped guidance is known, say so instead; saving meanwhile keeps
	// whatever is stored, because unseeded guidance is omitted from the payload.
	// Shared by both placements: the recommendation, what the decision model receives, and the
	// tier cards (or why they cannot be shown yet). The tier cards sit where the semantic phrase grid
	// does, so both classifiers read the same way; each holds its tier's only
	// definition.
	const body = (
		<>
			<Alert variant="info" data-testid="complexity-router-decision-guidance-defaults-callout">
				<Info className="h-4 w-4" />
				<AlertDescription>{tcpx("guidanceNote")}</AlertDescription>
			</Alert>
			<p className="text-muted-foreground text-xs leading-relaxed">{tcpx("guidanceUsage")}</p>
			{defaults ? (
				<div className="grid items-stretch gap-3 md:grid-cols-3">
					{COMPLEXITY_TIER_VALUES.map((tier) => (
						<DecisionTierCard
							key={tier}
							tier={tier}
							basePath="decision.criteria"
							testIdPrefix="complexity-router-decision"
							control={control}
							setValue={setValue}
							errors={errors?.criteria?.[tier]}
							canUpdate={canUpdate}
							defaults={defaults.criteria[tier]}
						/>
					))}
				</div>
			) : (
				<div
					className="bg-card text-muted-foreground flex items-center gap-2 rounded-sm border p-4 text-xs"
					data-testid="complexity-router-decision-guidance-unavailable"
				>
					{defaultsLoading ? (
						<>
							<LoaderCircle className="size-3.5 animate-spin" />
							{tcpx("guidanceLoading")}
						</>
					) : (
						<>
							<TriangleAlert className="size-3.5" />
							{tcpx("guidanceUnavailable")}
						</>
					)}
				</div>
			)}
		</>
	);

	// The primary guidance is the step's main content and restores from the
	// page footer, as the semantic phrases do.
	if (variant === "primary") {
		return (
			<div className="space-y-3" data-testid="complexity-router-decision-guidance-primary">
				{body}
			</div>
		);
	}

	// The fallback shares the page with the semantic phrase grid, so it folds
	// away until opened; an invalid field forces it open so its error is never
	// hidden. The footer's Restore defaults resets the phrases, so the fallback
	// keeps its own Reset all.
	const open = fallbackOpen || Boolean(errors?.criteria);
	return (
		<Collapsible
			open={open}
			onOpenChange={setFallbackOpen}
			className="bg-card rounded-sm border"
			data-testid="complexity-router-decision-guidance-fallback"
		>
			<div className="flex items-center justify-between gap-2 px-4 py-3">
				<CollapsibleTrigger asChild>
					<button
						type="button"
						className="flex min-w-0 items-start gap-2 text-left"
						data-testid="complexity-router-decision-guidance-fallback-toggle"
					>
						<ChevronRight className={cn("text-muted-foreground mt-0.5 size-4 shrink-0 transition-transform", open && "rotate-90")} />
						<span className="space-y-1">
							<span className="block text-sm font-semibold">{tcpx("fallbackGuidanceTitle")}</span>
							<span className="text-muted-foreground block text-xs">{tcpx("fallbackGuidanceDescription")}</span>
						</span>
					</button>
				</CollapsibleTrigger>
				{defaults && !isAllDefault && (
					<Button
						type="button"
						variant="ghost"
						size="sm"
						onClick={resetAll}
						disabled={!canUpdate}
						data-testid="complexity-router-decision-guidance-reset-button"
					>
						<RotateCcw className="h-3.5 w-3.5" />
						{tcpx("resetAll")}
					</Button>
				)}
			</div>
			<CollapsibleContent className="space-y-3 border-t p-4">{body}</CollapsibleContent>
		</Collapsible>
	);
}

interface DecisionTierCardProps {
	tier: DecisionTier;
	basePath: TierCriteriaPath;
	testIdPrefix: string;
	control: Control<AnalyzerFormValues>;
	setValue: UseFormSetValue<AnalyzerFormValues>;
	errors: FieldErrors<DecisionGuidanceFormValues["criteria"][DecisionTier]> | undefined;
	canUpdate: boolean;
	// What a reset restores, and what an unedited field is compared against.
	defaults: { definition: string; signals: string[]; examples: string[] };
	// Lists that may be emptied; the router's decision guidance needs at least
	// one signal and one example, the suggestions tier step does not.
	allowEmptyLists?: boolean;
}

// DecisionTierCard edits one tier's decision criteria: its definition, signals
// and examples, each with a reset to the defaults it was seeded from. The
// router's decision guidance and the suggestions tier step both use it.
export function DecisionTierCard({
	tier,
	basePath,
	testIdPrefix,
	control,
	setValue,
	errors,
	canUpdate,
	defaults,
	allowEmptyLists = false,
}: DecisionTierCardProps) {
	const { t: tcpx } = useTranslation("models", { keyPrefix: "routing.complexityUi" });
	const criteria = useWatch({ control, name: `${basePath}.${tier}` as const });
	const isDefaultList = (field: DecisionListField) =>
		allowEmptyLists && criteria?.[field]?.length === 0 && defaults[field].length === 0
			? true
			: sameList(criteria?.[field], defaults[field]);
	const resetList = (field: DecisionListField) =>
		setValue(`${basePath}.${tier}.${field}` as const, [...defaults[field]], { shouldDirty: true, shouldValidate: true });
	const resetDefinition = () =>
		setValue(`${basePath}.${tier}.definition` as const, defaults.definition, { shouldDirty: true, shouldValidate: true });
	return (
		<div className="bg-card flex flex-col rounded-sm border" data-testid={`${testIdPrefix}-tier-${tier.toLowerCase()}`}>
			<div className="flex flex-1 flex-col space-y-3 p-4 pl-5">
				<DecisionDefinitionField
					tier={tier}
					basePath={basePath}
					testIdPrefix={testIdPrefix}
					control={control}
					error={errors?.definition?.message}
					canUpdate={canUpdate}
					edited={criteria?.definition !== defaults.definition}
					onReset={resetDefinition}
				/>
				{DECISION_LIST_FIELDS.map(({ field: listField, label: labelKey, placeholder: placeholderKey, tooltip: tooltipKey }) => {
					const label = tcpx(labelKey);
					const tierLabel = tcpx(DECISION_TIER_LABEL_KEYS[tier]);
					const fieldError = errors?.[listField];
					const errorId = `${testIdPrefix}-${tier.toLowerCase()}-${listField}-error`;
					const count = criteria?.[listField]?.length ?? 0;
					const atLimit = count >= MAX_DECISION_CRITERIA_ITEMS;
					const edited = !isDefaultList(listField);
					return (
						<Controller
							key={listField}
							control={control}
							name={`${basePath}.${tier}.${listField}` as const}
							render={({ field }) => (
								<div className="space-y-1.5">
									{/* Fixed height so a row with a reset icon lines up with one without. */}
									<div className="flex h-6 items-center justify-between">
										<div className="flex items-center gap-1.5">
											<span className="text-muted-foreground text-xs">{label}</span>
											<InfoTip label={tcpx("listAbout", { list: label.toLowerCase() })}>{tcpx(tooltipKey)}</InfoTip>
										</div>
										<div className="flex items-center gap-1">
											<span className={cn("font-mono text-[11px] tabular-nums", atLimit ? "text-amber-600" : "text-muted-foreground")}>
												{count} / {MAX_DECISION_CRITERIA_ITEMS}
											</span>
											{/* Doubles as the edited marker: present only where this list differs from the default. */}
											{edited && (
												<Button
													type="button"
													variant="ghost"
													size="icon"
													className="size-6"
													aria-label={tcpx("listResetAria", { tier: tierLabel.toLowerCase(), list: label.toLowerCase() })}
													onClick={() => resetList(listField)}
													disabled={!canUpdate}
													data-testid={`${testIdPrefix}-${tier.toLowerCase()}-${listField}-reset-button`}
												>
													<RotateCcw className="size-3" />
												</Button>
											)}
										</div>
									</div>
									<TagInput
										data-testid={`${testIdPrefix}-${tier.toLowerCase()}-${listField}-input`}
										value={field.value}
										onValueChange={field.onChange}
										listHeight={DECISION_LIST_HEIGHT}
										submitOnComma={false}
										placeholder={atLimit ? tcpx("listLimitReached", { max: MAX_DECISION_CRITERIA_ITEMS }) : tcpx(placeholderKey)}
										readOnly={!canUpdate}
										disabled={!canUpdate || atLimit}
										aria-label={tcpx("listAria", { tier: tierLabel, list: label.toLowerCase() })}
										aria-invalid={fieldError ? true : undefined}
										aria-describedby={fieldError ? errorId : undefined}
										className={cn(fieldError && "border-destructive")}
									/>
									{fieldError && (
										<p id={errorId} className="text-destructive text-xs">
											{fieldError.message ?? fieldError.root?.message}
										</p>
									)}
								</div>
							)}
						/>
					);
				})}
			</div>
		</div>
	);
}

const DECISION_PROVIDER_PROBLEM_KEYS = {
	missing: { message: "providerMissing", action: "providerMissingAction" },
	failing: { message: "providerFailing", action: "providerFailingAction" },
	"no-enabled-key": { message: "providerNoKey", action: "providerNoKeyAction" },
} as const satisfies Record<Exclude<DecisionProviderState, "configured">, { message: ComplexityKey; action: ComplexityKey }>;

// DecisionProviderAlert explains why the decision model cannot run, and links
// straight to its provider's page. That page opens a blank setup form when the
// provider does not exist yet, so one click lands on the fix either way.
export function DecisionProviderAlert({ state, provider }: { state: DecisionProviderState; provider: string }) {
	const { t: tcpx } = useTranslation("models", { keyPrefix: "routing.complexityUi" });
	if (state === "configured" || !provider) return null;
	const problem = DECISION_PROVIDER_PROBLEM_KEYS[state];
	return (
		<Alert variant="warning" data-testid="complexity-router-decision-provider-alert">
			<TriangleAlert className="h-4 w-4" />
			<AlertDescription className="gap-2">
				<span>{tcpx(problem.message, { provider })}</span>
				<Button asChild variant="outline" size="sm" data-testid="complexity-router-decision-provider-link">
					<Link to="/workspace/providers" search={{ provider }}>
						{tcpx(problem.action, { provider })}
						<ArrowRight className="size-3.5" />
					</Link>
				</Button>
			</AlertDescription>
		</Alert>
	);
}

type Classifier = AnalyzerFormValues["classifier"];

const CLASSIFIER_OPTIONS: {
	value: Classifier;
	title: ComplexityKey;
	description: ComplexityKey;
}[] = [
	{ value: "decision", title: "classifierNameDecision", description: "classifierDecisionCardDesc" },
	{ value: "semantic", title: "classifierNameSemantic", description: "classifierSemanticCardDesc" },
	{ value: "llm", title: "classifierNameLlm", description: "classifierLlmCardDesc" },
];

const CLASSIFIER_ICONS: Record<Classifier, typeof Scale> = { decision: Scale, semantic: Waypoints, llm: Bot };

// ClassifierChoice is the one decision everything else depends on, so each
// option is an explained card rather than an entry in a dropdown. Anything a
// choice still needs is reported once, below the cards, after it is picked.
// The llm classifier is offered only where it can be the primary one: on a
// model router, not on the Complexity Router page.
export function ClassifierChoice({
	value,
	onChange,
	includeLlm = false,
}: {
	value: Classifier | undefined;
	onChange: (value: Classifier) => void;
	includeLlm?: boolean;
}) {
	const { t: tcpx } = useTranslation("models", { keyPrefix: "routing.complexityUi" });
	const options = includeLlm ? CLASSIFIER_OPTIONS : CLASSIFIER_OPTIONS.filter((option) => option.value !== "llm");
	return (
		<div role="radiogroup" aria-label={tcpx("stepClassifier")} className={cn("grid gap-3 sm:grid-cols-2", includeLlm && "lg:grid-cols-3")}>
			{options.map((option) => {
				const selected = option.value === value;
				const Icon = CLASSIFIER_ICONS[option.value];
				return (
					<button
						key={option.value}
						type="button"
						role="radio"
						aria-checked={selected}
						onClick={() => onChange(option.value)}
						data-testid={`complexity-router-classifier-option-${option.value}`}
						className={cn(
							"hover:bg-accent/50 flex h-full flex-col gap-2 rounded-md border p-4 text-left transition-colors",
							selected && "border-primary bg-primary/5",
						)}
					>
						<div className="flex w-full items-center gap-2">
							<Icon className="text-muted-foreground size-4" />
							<span className="text-sm font-medium">{tcpx(option.title)}</span>
							{selected && <Check className="ml-auto size-4 text-green-600" />}
						</div>
						<p className="text-muted-foreground text-xs leading-relaxed">{tcpx(option.description)}</p>
					</button>
				);
			})}
		</div>
	);
}

interface StepRailProps {
	steps: { key: string; title: string; enabled: boolean }[];
	currentIndex: number;
	onSelect: (index: number) => void;
}

// StepRail is the page's step nav. It takes the row style of the Edge inventory
// nav, and is narrower still: two short labels need little width, and every
// pixel it gives back goes to the phrase lists.
export function StepRail({ steps, currentIndex, onSelect }: StepRailProps) {
	const { t: tcpx } = useTranslation("models", { keyPrefix: "routing.complexityUi" });
	return (
		<nav className="flex w-full shrink-0 gap-1 overflow-x-auto md:block md:w-44" aria-label={tcpx("stepsAria")}>
			{steps.map((step, index) => {
				const current = index === currentIndex;
				return (
					<button
						key={step.key}
						type="button"
						onClick={() => !current && onSelect(index)}
						disabled={!step.enabled}
						aria-current={current ? "step" : undefined}
						data-testid={`complexity-router-step-${step.key}`}
						className={cn(
							"mb-1 flex h-8 w-auto shrink-0 items-center gap-2 rounded-sm border px-3 text-sm md:w-full md:min-w-0",
							current
								? "bg-secondary font-medium"
								: "text-muted-foreground hover:bg-secondary border-transparent hover:border enabled:cursor-pointer",
							!step.enabled && "cursor-not-allowed opacity-50 hover:border-transparent hover:bg-transparent",
						)}
					>
						<span
							className={cn(
								"flex size-5 shrink-0 items-center justify-center rounded-full text-[11px] font-medium",
								current ? "bg-primary text-primary-foreground" : "bg-muted text-muted-foreground",
							)}
						>
							{index + 1}
						</span>
						{step.title}
					</button>
				);
			})}
		</nav>
	);
}