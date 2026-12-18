import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { getLocale } from "@/lib/i18n";
import { ChevronDown, LoaderCircle } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { DEFAULT_IMPACT_SAMPLE, draftBarAction, impactCheckSize, MAX_IMPACT_REQUESTS } from "./suggestions.utils";

interface Props {
	// Groups accepted from Suggestions and staged in the draft.
	groups: number;
	// A decision-model router's draft is checked by asking its decision model
	// about the window's requests, which costs calls: the review offers the
	// whole window or a sample of it, and starts a check job.
	testsExamples?: boolean;
	// While a check is being started.
	startingCheck?: boolean;
	// False while the draft switches the classifier and the switch is not
	// saved: the gateway tests against the saved router, so testing waits.
	testable?: boolean;
	// True while the draft changes the decision model settings a check asks
	// with and the change is not saved: a check would ask the saved ones.
	checkWaitsForSave?: boolean;
	// Whether the impact of the draft is what is on screen.
	onImpact: boolean;
	// Whether anything staged is of the kind the current classifier tests;
	// without it there is nothing to review, and the draft is applied as is.
	reviewable?: boolean;
	canSave: boolean;
	isSaving: boolean;
	// Why the last save failed, shown beside the actions that started it.
	error?: string | null;
	// Fields the last Apply found invalid, which kept it from saving.
	invalidFields?: number;
	onOpenConfiguration?: () => void;
	onDiscard: () => void;
	onReviewImpact: () => void;
	// Starts a decision-model router's impact check of at most maxRequests of
	// the window's requests; 0 is the whole window.
	onCheckImpact?: (maxRequests: number) => void;
	// Opens the check the page has selected, without starting one; set while
	// one is selected. A check found only by its ID would otherwise be lost
	// to a new start.
	onViewCheck?: () => void;
	// While the selected check has not ended: no other check is started then.
	checkRunning?: boolean;
	onApply: () => void;
}

// SuggestionsDraftBar stays at the foot of a router's page while groups
// accepted from Suggestions wait in the draft: they can be thrown away, their
// impact reviewed, and, from the review, applied with the rest of the draft.
// With nothing staged that the current classifier can review, Apply is
// offered directly.
export default function SuggestionsDraftBar({
	groups,
	testsExamples = false,
	startingCheck = false,
	testable = true,
	checkWaitsForSave = false,
	onImpact,
	reviewable = true,
	canSave,
	isSaving,
	error,
	invalidFields = 0,
	onOpenConfiguration,
	onDiscard,
	onReviewImpact,
	onCheckImpact,
	onViewCheck,
	checkRunning = false,
	onApply,
}: Props) {
	const { t } = useTranslation("models", { keyPrefix: "routing.complexityUi.suggestions.draftBar" });
	const action = draftBarAction({ onImpact, reviewable });
	return (
		<div
			className="bg-card flex flex-wrap items-center gap-x-3 gap-y-2 rounded-sm border px-4 py-2.5 shadow-sm"
			data-testid="complexity-suggestions-draft-bar"
		>
			<Badge variant="warning">{t("badge")}</Badge>
			<span className="text-muted-foreground text-sm" data-testid="complexity-suggestions-draft-message">
				{t("message", { count: groups })}
			</span>
			<div className="ml-auto flex items-center gap-2">
				<Button
					type="button"
					variant="ghost"
					size="sm"
					onClick={onDiscard}
					disabled={isSaving}
					data-testid="complexity-suggestions-draft-discard"
				>
					{t("discard")}
				</Button>
				{action === "apply" ? (
					<Button
						type="button"
						size="sm"
						onClick={onApply}
						disabled={!canSave || isSaving}
						data-testid="complexity-suggestions-draft-apply"
					>
						{isSaving && <LoaderCircle className="size-3.5 animate-spin" />}
						{t("apply")}
					</Button>
				) : testsExamples && onCheckImpact ? (
					<>
						{onViewCheck && (
							<Button
								type="button"
								size="sm"
								variant={checkRunning ? "default" : "outline"}
								onClick={onViewCheck}
								data-testid="complexity-suggestions-draft-view-check"
							>
								{t("viewCheck")}
							</Button>
						)}
						{!checkRunning && (
							<CheckImpactMenu
								disabled={!testable || checkWaitsForSave || startingCheck || isSaving}
								starting={startingCheck}
								onCheck={onCheckImpact}
							/>
						)}
					</>
				) : (
					<Button type="button" size="sm" onClick={onReviewImpact} disabled={!testable} data-testid="complexity-suggestions-draft-review">
						{t("reviewImpact")}
					</Button>
				)}
			</div>
			{!testable && action === "review" && (
				<p className="text-muted-foreground w-full text-xs" data-testid="complexity-suggestions-draft-save-classifier">
					{t("saveClassifierToTest")}
				</p>
			)}
			{testable && checkWaitsForSave && testsExamples && !onImpact && (
				<p className="text-muted-foreground w-full text-xs" data-testid="complexity-suggestions-draft-save-decision-settings">
					{t("saveDecisionSettingsToCheck")}
				</p>
			)}
			{error ? (
				<p role="alert" className="text-destructive w-full text-xs" data-testid="complexity-suggestions-draft-error">
					{error}
				</p>
			) : invalidFields > 0 ? (
				<p
					role="alert"
					className="text-destructive flex w-full items-center gap-2 text-xs"
					data-testid="complexity-suggestions-draft-invalid"
				>
					{t("invalid", { count: invalidFields })}
					{onOpenConfiguration && (
						<Button
							type="button"
							variant="link"
							size="sm"
							className="text-destructive h-auto p-0 text-xs underline"
							onClick={onOpenConfiguration}
							data-testid="complexity-suggestions-draft-open-configuration"
						>
							{t("openConfiguration")}
						</Button>
					)}
				</p>
			) : null}
		</div>
	);
}

// CheckImpactMenu offers the two ways to check a decision-model router's
// draft: every request in the window, or a sample of it whose size can be
// changed. Each request asked about is two decision-model calls.
function CheckImpactMenu({
	disabled,
	starting,
	onCheck,
}: {
	disabled: boolean;
	starting: boolean;
	onCheck: (maxRequests: number) => void;
}) {
	const { t } = useTranslation("models", { keyPrefix: "routing.complexityUi.suggestions.draftBar" });
	const [open, setOpen] = useState(false);
	const [typed, setTyped] = useState(String(DEFAULT_IMPACT_SAMPLE));
	const size = impactCheckSize(typed);
	const number = (value: number) => new Intl.NumberFormat(getLocale()).format(value);
	const check = (maxRequests: number) => {
		setOpen(false);
		onCheck(maxRequests);
	};
	return (
		<Popover open={open} onOpenChange={setOpen}>
			<PopoverTrigger asChild>
				<Button type="button" size="sm" disabled={disabled} data-testid="complexity-suggestions-draft-review">
					{starting && <LoaderCircle className="size-3.5 animate-spin" />}
					{t("checkImpact")}
					<ChevronDown className="size-3.5" />
				</Button>
			</PopoverTrigger>
			<PopoverContent align="end" className="w-80 space-y-3 p-3" data-testid="complexity-suggestions-check-menu">
				<div className="space-y-1.5">
					<p className="text-sm font-medium">{t("checkAllTitle")}</p>
					<p className="text-muted-foreground text-xs leading-relaxed">{t("checkAllDescription", { max: number(MAX_IMPACT_REQUESTS) })}</p>
					<Button
						type="button"
						size="sm"
						variant="outline"
						className="w-full"
						onClick={() => check(0)}
						data-testid="complexity-suggestions-check-all"
					>
						{t("checkAll")}
					</Button>
				</div>
				<div className="space-y-1.5 border-t pt-3">
					<p className="text-sm font-medium">{t("checkSampleTitle")}</p>
					<p className="text-muted-foreground text-xs leading-relaxed">{t("checkSampleDescription")}</p>
					<div className="flex items-center gap-2">
						<Input
							type="number"
							inputMode="numeric"
							min={1}
							max={MAX_IMPACT_REQUESTS}
							value={typed}
							onChange={(event) => setTyped(event.target.value)}
							aria-label={t("checkSampleSize")}
							aria-invalid={size === null}
							className="h-8 w-24"
							data-testid="complexity-suggestions-check-sample-size"
						/>
						<span className="text-muted-foreground text-xs">{t("checkSampleUnit")}</span>
						<Button
							type="button"
							size="sm"
							className="ml-auto"
							disabled={size === null}
							onClick={() => size !== null && check(size)}
							data-testid="complexity-suggestions-check-sample"
						>
							{t("checkSample")}
						</Button>
					</div>
					{size === null && (
						<p role="alert" className="text-destructive text-xs" data-testid="complexity-suggestions-check-sample-invalid">
							{t("checkSampleInvalid", { max: number(MAX_IMPACT_REQUESTS) })}
						</p>
					)}
				</div>
			</PopoverContent>
		</Popover>
	);
}