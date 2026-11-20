import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Progress } from "@/components/ui/progress";
import { getLocale } from "@/lib/i18n";
import { getErrorMessage } from "@/lib/store";
import {
	useCancelComplexityImpactCheckMutation,
	useGetComplexityImpactCheckQuery,
	useStartComplexityImpactCheckMutation,
} from "@/lib/store/apis/governanceApi";
import { cn } from "@/lib/utils";
import { ArrowLeft, LoaderCircle, TriangleAlert } from "lucide-react";
import { parseAsString, useQueryState } from "nuqs";
import { useCallback, useEffect, useId, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import { ImpactReport, ImpactSection } from "./suggestionImpactView";
import { impactCheckDraft, impactCheckEnded, impactCheckProgress, StagedSuggestion } from "./suggestions.utils";

// How often a running check is read.
export const CHECK_POLL_MS = 2000;

// The check on screen is kept in the URL, so its outcome is there again when
// the tab or the page is left and opened again.
export const impactCheckParser = parseAsString;

// ImpactCheckStart starts a check of the staged draft, and says while one is
// being started. A router's page holds one, which its draft bar and its
// report's Check again share, so only one start is in flight at a time.
export type ImpactCheckStart = { start: (maxRequests: number) => Promise<boolean>; starting: boolean };

// useImpactCheckStart starts a decision-model router's impact check of the
// staged draft and puts it in the URL; it reports whether the check started.
// A start that ends after the router's page was left (the page is keyed by
// its router, so another router's page is a new one) leaves the URL alone,
// since it now belongs to another page, and reports that it did not start.
export function useImpactCheckStart(routerId: string, staged: StagedSuggestion[], baseline = ""): ImpactCheckStart {
	const { t } = useTranslation("models", { keyPrefix: "routing.complexityUi.suggestions.impactCheck" });
	const [, setCheckId] = useQueryState("check", impactCheckParser);
	const [startCheck, { isLoading }] = useStartComplexityImpactCheckMutation();
	const [cancelCheck] = useCancelComplexityImpactCheckMutation();
	const mounted = useRef(true);
	// The draft as it stands when a start answers, which can be after it was
	// discarded.
	const stagedNow = useRef(staged);
	stagedNow.current = staged;
	useEffect(() => {
		mounted.current = true;
		return () => {
			mounted.current = false;
		};
	}, []);
	const start = async (maxRequests: number): Promise<boolean> => {
		const draft = impactCheckDraft(staged, baseline);
		// The acceptances the check is of: one taken back meanwhile, even if its
		// group was staged again, is not what the check asks about.
		const sent = staged.map((entry) => entry.token);
		try {
			const { check_id } = await startCheck({
				routerId,
				examples: draft.examples,
				signals: draft.signals,
				suggestionIds: draft.suggestionIds,
				maxRequests,
				draftKey: draft.key,
			}).unwrap();
			const now = impactCheckDraft(stagedNow.current);
			const tokens = new Set(stagedNow.current.map((entry) => entry.token));
			if (!mounted.current || now.examples.length + now.signals.length === 0 || sent.some((token) => !tokens.has(token))) {
				// The page that started it is gone, or the draft it checks was
				// discarded or taken back, and a check is found only by its ID, so
				// nothing would show or stop it: cancel it instead of leaving it
				// spending. A cancel that fails selects the check on a page still
				// open, so it can be stopped from there.
				try {
					await cancelCheck({ routerId, checkId: check_id }).unwrap();
				} catch (err) {
					toast.error(t("cancelFailed", { error: getErrorMessage(err) }), { position: "top-right" });
					if (mounted.current) await setCheckId(check_id);
				}
				return false;
			}
			await setCheckId(check_id);
			return true;
		} catch (err) {
			if (!mounted.current) return false;
			toast.error(t("startFailed", { error: getErrorMessage(err) }), { position: "top-right" });
			return false;
		}
	};
	return { start, starting: isLoading };
}

// useSelectedCheckFollowsDraft keeps a router page's selected check only
// while what it checks is staged. Once none of its draft is (discarded,
// taken back, applied, or staged for another classifier), or the page is
// left, a check still running is cancelled rather than left spending with
// nothing on screen to show or stop it, and the selection is cleared once
// the check is cancelled or has ended. A cancel that fails keeps the check
// selected and returns the error, so the page can offer the cancel again.
// A check whose status is not known yet (ended undefined) is cancelled all
// the same: a cancel of one that has ended changes nothing, and one whose
// reads keep failing would otherwise run on with nothing to stop it. A
// cancel that answers after another check was selected leaves that one
// selected.
export function useSelectedCheckFollowsDraft({
	routerId,
	checkId,
	setCheckId,
	ownStaged,
	ended,
	ready,
}: {
	routerId: string;
	checkId: string | null;
	setCheckId: (id: string | null) => unknown;
	ownStaged: number;
	ended: boolean | undefined;
	ready: boolean;
}): { cancelError: string | null; cancelling: boolean; cancel: () => void } {
	const { t } = useTranslation("models", { keyPrefix: "routing.complexityUi.suggestions.impactCheck" });
	const [cancelCheck, { isLoading: cancelling }] = useCancelComplexityImpactCheckMutation();
	const [cancelError, setCancelError] = useState<string | null>(null);
	const orphaned = ready && Boolean(checkId) && ownStaged === 0;
	const tried = useRef<string | null>(null);
	const selected = useRef(checkId);
	selected.current = checkId;
	const stop = useCallback(
		async (id: string) => {
			setCancelError(null);
			try {
				await cancelCheck({ routerId, checkId: id }).unwrap();
			} catch (err) {
				// A check that no longer exists is not running either.
				const gone = typeof err === "object" && err !== null && "status" in err && err.status === 404;
				if (!gone) {
					if (selected.current === id) setCancelError(getErrorMessage(err));
					return;
				}
			}
			if (selected.current === id) void setCheckId(null);
		},
		[cancelCheck, routerId, setCheckId],
	);
	useEffect(() => {
		if (!orphaned || !checkId) {
			tried.current = null;
			setCancelError(null);
			return;
		}
		if (ended) {
			void setCheckId(null);
			return;
		}
		if (tried.current === checkId) return;
		tried.current = checkId;
		void stop(checkId);
	}, [orphaned, checkId, ended, stop, setCheckId]);
	// Leaving the page takes the draft with it. Read through a ref, so only
	// the page's unmount runs it.
	const latest = useRef({ checkId, ended, routerId, cancelCheck, t });
	latest.current = { checkId, ended, routerId, cancelCheck, t };
	useEffect(
		() => () => {
			const { checkId: id, ended: done, routerId: router, cancelCheck: cancelLeft, t: tr } = latest.current;
			if (!id || done) return;
			void cancelLeft({ routerId: router, checkId: id })
				.unwrap()
				.catch((err) => toast.error(tr("leaveCancelFailed", { error: getErrorMessage(err) }), { position: "top-right" }));
		},
		[],
	);
	return { cancelError: orphaned ? cancelError : null, cancelling, cancel: () => checkId && void stop(checkId) };
}

interface Props {
	routerId: string;
	// The staged suggestions, to tell whether the check is of the draft as it
	// stands now.
	staged: StagedSuggestion[];
	tierLabel: (tier: string) => string;
	// True while the draft's decision model settings are unsaved: a check
	// would ask the saved ones, so none is started.
	waitsForSave?: boolean;
	// While a save is in flight, so none is started.
	locked?: boolean;
	// The saved decision settings checks ask with: a report of other ones is
	// not of the draft as it stands.
	baseline?: string;
	// The page's start, which the draft bar shares.
	checkStart: ImpactCheckStart;
	onBack: () => void;
}

// SuggestionImpactCheckView is a decision-model router's impact review. Its
// decision model is asked about the window's requests (all of them, or a
// sample) with the router's guidance as it is and with the draft added, in a
// job that reports its progress and can be cancelled; once it ends, the
// report reads as a semantic router's replay does, with the staged
// suggestions' own requests and what the check cost.
export default function SuggestionImpactCheckView({
	routerId,
	staged,
	tierLabel,
	waitsForSave = false,
	locked = false,
	baseline = "",
	checkStart,
	onBack,
}: Props) {
	const { t } = useTranslation("models", { keyPrefix: "routing.complexityUi.suggestions.impactCheck" });
	const { t: tBar } = useTranslation("models", { keyPrefix: "routing.complexityUi.suggestions.draftBar" });
	const { t: tImpact } = useTranslation("models", { keyPrefix: "routing.complexityUi.suggestions.impact" });
	const [checkId] = useQueryState("check", impactCheckParser);
	const { start, starting } = checkStart;
	// Read every few seconds until the check ends; reading it again then
	// changes nothing.
	const [polling, setPolling] = useState(true);
	const { currentData, data, error, refetch } = useGetComplexityImpactCheckQuery(
		{ routerId, checkId: checkId ?? "" },
		{ skip: !checkId, pollingInterval: polling ? CHECK_POLL_MS : 0, skipPollingIfUnfocused: true, refetchOnMountOrArgChange: true },
	);
	// A failed read keeps the last one of this check, so a running check can
	// still be cancelled while its reads fail.
	const check = currentData ?? (data && data.id === checkId ? data : undefined);
	const ended = impactCheckEnded(check);
	const readError = error ? (
		<div className="flex flex-wrap items-center gap-2 text-sm" data-testid="complexity-suggestions-impact-error">
			<p>{t("readFailed", { error: getErrorMessage(error) })}</p>
			<Button type="button" variant="outline" size="sm" onClick={() => void refetch()}>
				{tImpact("retry")}
			</Button>
		</div>
	) : null;
	const statusId = useId();
	useEffect(() => setPolling(!ended), [ended]);
	const [cancelCheck, { isLoading: cancelling }] = useCancelComplexityImpactCheckMutation();
	// Cancel takes only the check's ID, so it is offered while the check is
	// known to run and while its status is not known yet.
	const cancelButton = checkId ? (
		<Button
			type="button"
			variant="outline"
			size="sm"
			disabled={cancelling}
			onClick={() =>
				void cancelCheck({ routerId, checkId })
					.unwrap()
					.catch((err) => toast.error(t("cancelFailed", { error: getErrorMessage(err) }), { position: "top-right" }))
			}
			data-testid="complexity-suggestions-impact-check-cancel"
		>
			{t("cancel")}
		</Button>
	) : null;
	const number = (value: number) => new Intl.NumberFormat(getLocale()).format(value);
	const money = (value: number) =>
		new Intl.NumberFormat(getLocale(), { style: "currency", currency: "USD", maximumFractionDigits: value < 1 ? 4 : 2 }).format(value);
	const draftChanged = Boolean(check?.draft_key) && check?.draft_key !== impactCheckDraft(staged, baseline).key;
	const againSize = check?.max_requests ?? 0;
	const checkAgain = (
		<span className="inline-flex flex-wrap items-center gap-2">
			<Button
				type="button"
				variant="outline"
				size="sm"
				disabled={starting || waitsForSave || locked}
				onClick={() => void start(againSize)}
				data-testid="complexity-suggestions-impact-check-again"
			>
				{starting && <LoaderCircle className="size-3.5 animate-spin" />}
				{t("checkAgain")}
			</Button>
			{waitsForSave && (
				<span className="text-muted-foreground text-xs" data-testid="complexity-suggestions-impact-check-save-decision-settings">
					{tBar("saveDecisionSettingsToCheck")}
				</span>
			)}
		</span>
	);

	return (
		<div className="space-y-4" data-testid="complexity-suggestions-impact">
			<button
				type="button"
				onClick={onBack}
				className="text-muted-foreground hover:text-foreground inline-flex items-center gap-1 text-sm"
				data-testid="complexity-suggestions-impact-back"
			>
				<ArrowLeft className="size-3.5" />
				{tImpact("back")}
			</button>

			{!checkId ? (
				<section className="text-muted-foreground rounded-sm border p-6 text-sm" data-testid="complexity-suggestions-impact-check-none">
					{t("none")}
				</section>
			) : error && ended ? (
				<section className="rounded-sm border p-6">{readError}</section>
			) : error && !check ? (
				<section className="flex flex-wrap items-start justify-between gap-3 rounded-sm border p-6">
					{readError}
					{cancelButton}
				</section>
			) : !check ? (
				<section
					className="text-muted-foreground flex items-center gap-2 rounded-sm border p-6 text-sm"
					data-testid="complexity-suggestions-impact-check-loading"
				>
					<LoaderCircle className="size-4 animate-spin" />
					{t("loading")}
					{/* The check may already be running and spending. */}
					<span className="ml-auto">{cancelButton}</span>
				</section>
			) : !ended ? (
				<section className="space-y-3 rounded-sm border p-5" data-testid="complexity-suggestions-impact-check-running">
					<div className="flex items-start justify-between gap-3">
						<div className="space-y-1">
							<p className="text-sm font-medium" id={statusId}>
								{check.status === "queued"
									? t("queued")
									: check.stage === "asking"
										? t("asking", { asked: number(check.asked), toAsk: number(check.to_ask) })
										: check.stage === "pricing"
											? t("pricing")
											: t("reading")}
							</p>
							<p className="text-muted-foreground text-xs">
								{check.max_requests > 0 ? t("scopeSample", { n: number(check.max_requests) }) : t("scopeAll")}
								{check.cost > 0 && <> · {t("costSoFar", { amount: money(check.cost) })}</>}
							</p>
						</div>
						{cancelButton}
					</div>
					<Progress
						value={impactCheckProgress(check)}
						aria-labelledby={statusId}
						data-testid="complexity-suggestions-impact-check-progress"
					/>
					<p className="text-muted-foreground text-xs leading-relaxed">{t("runningNote")}</p>
					{readError}
				</section>
			) : check.status === "cancelled" || check.status === "failed" ? (
				<section className="space-y-3 rounded-sm border p-5 text-sm" data-testid={`complexity-suggestions-impact-check-${check.status}`}>
					<p>
						{check.status === "cancelled"
							? t("cancelled", { asked: number(check.asked), toAsk: number(check.to_ask), amount: money(check.cost) })
							: t("failed", { error: check.error || t("unknownError") })}
					</p>
					{checkAgain}
				</section>
			) : check.report ? (
				<>
					{/* A report covers the draft and the saved settings it was checked
					    with: a changed draft, or unsaved settings or guidance edits that
					    Apply would save with it, are not in it. */}
					{(draftChanged || waitsForSave) && (
						<Alert
							variant="warning"
							data-testid={draftChanged ? "complexity-suggestions-impact-check-stale" : "complexity-suggestions-impact-check-unsaved"}
						>
							<TriangleAlert className="h-4 w-4" />
							<AlertDescription className="flex flex-wrap items-center justify-between gap-2">
								<span>{draftChanged ? t("draftChanged") : t("unsavedChanges")}</span>
								{checkAgain}
							</AlertDescription>
						</Alert>
					)}
					<ImpactReport
						data={check.report}
						tierLabel={tierLabel}
						source={(days) =>
							check.report && check.report.total > check.report.requests
								? t("sourceSampled", { count: days, requests: number(check.report.requests), total: number(check.report.total) })
								: t("source", { count: days, requests: number(check.report?.requests ?? 0) })
						}
						caveat={t("caveat")}
						note={
							<>
								<p className="text-muted-foreground text-xs" data-testid="complexity-suggestions-impact-check-cost">
									{t("checkCost", { amount: money(check.report.test_cost) })}
								</p>
								{check.report.pricing_error ? (
									<p className="text-muted-foreground text-xs" data-testid="complexity-suggestions-impact-check-pricing-error">
										{t("pricingError", { error: check.report.pricing_error })}
									</p>
								) : null}
								{check.report.unanswered ? (
									<p className="text-muted-foreground text-xs" data-testid="complexity-suggestions-impact-check-unanswered">
										{t("unanswered", { count: check.report.unanswered, formatted: number(check.report.unanswered) })}
									</p>
								) : null}
							</>
						}
					/>
					<ImpactSection title={t("focusTitle")} count={check.report.focus.length} testId="complexity-suggestions-impact-focus">
						{check.report.focus.length === 0 ? (
							// When every staged request went unanswered, the note below says so instead.
							!check.report.focus_unanswered && <p className="text-muted-foreground text-sm">{t("focusNone")}</p>
						) : (
							<div className="space-y-2">
								<p className="text-muted-foreground text-xs leading-relaxed">{t("focusDescription")}</p>
								<div className="rounded-sm border">
									<div className="text-muted-foreground grid grid-cols-[minmax(0,2fr)_7rem_7rem] gap-3 border-b px-3 py-2 text-xs font-medium">
										<span>{tImpact("columnRequest")}</span>
										<span>{tImpact("columnLive")}</span>
										<span>{tImpact("columnDraft")}</span>
									</div>
									{check.report.focus.map((request) => (
										<div
											key={request.log_id}
											className="grid grid-cols-[minmax(0,2fr)_7rem_7rem] gap-3 border-b px-3 py-2 text-sm last:border-b-0"
											data-testid={`complexity-suggestions-impact-focus-row-${request.log_id}`}
										>
											<span className={cn("min-w-0 truncate", !request.text && "text-muted-foreground italic")}>
												{request.text || tImpact("textHidden")}
											</span>
											<span data-testid="complexity-suggestions-impact-focus-live">
												{request.current.tier ? tierLabel(request.current.tier) : t("noTier")}
											</span>
											<span className={cn(request.changed && "font-medium")} data-testid="complexity-suggestions-impact-focus-draft">
												{request.with_examples.tier ? tierLabel(request.with_examples.tier) : t("noTier")}
											</span>
										</div>
									))}
								</div>
							</div>
						)}
						{check.report.focus_unanswered ? (
							<p className="text-muted-foreground mt-2 text-xs" data-testid="complexity-suggestions-impact-focus-unanswered">
								{t("focusUnanswered", { count: check.report.focus_unanswered, formatted: number(check.report.focus_unanswered) })}
							</p>
						) : null}
					</ImpactSection>
					{/* A report that does not cover the draft offers its check in the warning above. */}
					{!draftChanged && !waitsForSave && <div>{checkAgain}</div>}
				</>
			) : null}
		</div>
	);
}