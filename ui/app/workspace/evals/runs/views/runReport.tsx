import FullPageLoader from "@/components/fullPageLoader";
import { LoadErrorView } from "@/components/loadErrorView";
import PageTitle, { PageTagBadge } from "@/components/pageTitle";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { RunSelector } from "@/components/entitySelectors/runSelector";
import { EvaluatorSelector } from "@/components/entitySelectors/evaluatorSelector";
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
import { Form, FormControl, FormField, FormItem, FormLabel, FormMessage } from "@/components/ui/form";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdownMenu";
import { Input } from "@/components/ui/input";
import { SheetNavigationButtons } from "@/components/sheetNavigationButtons";
import { Sheet, SheetContent, SheetTitle } from "@/components/ui/sheet";
import { useSheetNavigation } from "@/hooks/useSheetNavigation";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { TruncatedLabel } from "@/components/ui/truncatedLabel";
import { useToast } from "@/hooks/use-toast";
import { useDebouncedValue } from "@/hooks/useDebounce";
import {
	getErrorMessage,
	useAddEvalRunEvaluatorsMutation,
	useDeleteEvalRunMutation,
	useGetEvalRunEntriesQuery,
	useGetEvalRunEntryQuery,
	useCompareEvalRunsQuery,
	useGetEvalRunQuery,
	useGetEvalRunsQuery,
	useRerunEvalRunMutation,
	useReviewEvalRunResultMutation,
	useStopEvalRunMutation,
	useUpdateEvalRunMutation,
} from "@/lib/store";
import type { Run, RunEntry, RunEvaluator, RunEvaluatorSummary, RunResult, RunScore } from "@/lib/types/evalRuns";
import { getLocale } from "@/lib/i18n";
import type { EvaluatorConfig } from "@/lib/types/evals";
import { renameRunSchema, reviewScoreSchema, type RenameRunFormValues, type ReviewScoreFormValues } from "@/lib/types/schemas";
import { zodResolver } from "@hookform/resolvers/zod";
import { cn } from "@/lib/utils";
import { showLoadError } from "@/lib/utils/loadError";
import {
	AlertCircle,
	Copy,
	Download,
	Loader2,
	MoreHorizontal,
	Pencil,
	Plus,
	RotateCw,
	Search,
	SearchX,
	Square,
	Trash2,
	TrendingDown,
	TrendingUp,
	X,
} from "lucide-react";
import { parseAsString, parseAsStringLiteral, useQueryState } from "nuqs";
import { useEffect, useMemo, useRef, useState } from "react";
import { useForm } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { RunsPagination } from "./runsPagination";
import { EvaluatorBreakdown, RunMeta, RunMetrics, SectionHeading } from "./runSummary";
import {
	canAddEvaluators,
	canRerunFailed,
	entryFilterCounts,
	formatDuration,
	formatFigure,
	formatMoney,
	formatScore,
	headerMean,
	isRunActive,
	readsLinkedEntry,
	resultOf,
	resultTone,
	reviewControls,
	reviewScore,
	pinnedGradingOptions,
	pinnedGradingScale,
	pinnedGradingStyle,
	roundsToZero,
	boolAnswerDiffers,
	runExportUrl,
	entryOrBaselineHasWork,
	runHasWork,
	scoreDelta,
	signed,
	toneClass,
	type ResultTone,
	EXPECTED,
	orderVariables,
	pickInputColumn,
} from "./runUtils";

const PAGE_SIZE = 50;
// "worse" and "better" are measured against a baseline run, and are offered only
// while one is picked.
const ENTRY_FILTERS = ["all", "notPassed", "failed", "worse", "better"] as const;
type EntryFilter = (typeof ENTRY_FILTERS)[number];
// Fixed widths for the entries table, in pixels, so paging and filtering never move a column.
const ENTRY_WIDTHS = { number: 72, input: 224, output: 288, expected: 224, evaluator: 240, latency: 96 };
interface RunReportProps {
	id: string;
	canUpdate: boolean;
	canDelete: boolean;
	// Called after the run was deleted, to go back to the list.
	onDeleted: () => void;
}

// RunReport is one run: its summary, each evaluator's results, and the entries row by
// row, with one entry open beside the table. It refreshes while the run has work left.
export function RunReport({ id, canUpdate, canDelete, onDeleted }: RunReportProps) {
	const { t } = useTranslation("config");
	const { t: tCommon } = useTranslation("common");
	const { toast } = useToast();

	const { data, error, isLoading, refetch } = useGetEvalRunQuery(id);
	const run = data?.run;
	const active = run ? isRunActive(run.status) : false;
	// A stopped run keeps changing until its calls in flight settle, so it is polled too.
	const hasWork = run ? runHasWork(run) : false;
	useGetEvalRunQuery(id, { pollingInterval: hasWork ? 2000 : 0, skip: !hasWork });

	// The row filter is in the URL beside the baseline, and "all" is left out of it.
	const [urlFilter, setFilter] = useQueryState("filter", parseAsStringLiteral(ENTRY_FILTERS).withDefault("all"));
	// Another run on the same dataset that this one is read against, or "". It lives in the
	// URL, so a refresh or a shared link keeps the comparison.
	const [baseline, setBaseline] = useQueryState("baseline", parseAsString.withDefault(""));
	// A link can name a comparison filter without a baseline, which then filters nothing.
	const filter: EntryFilter = !baseline && (urlFilter === "worse" || urlFilter === "better") ? "all" : urlFilter;
	// The evaluator whose improved or regressed count was opened, or "". It narrows the comparison
	// filter to rows that evaluator moved, and means nothing without one.
	const [urlEvaluator, setEvaluator] = useQueryState("evaluator", parseAsString.withDefault(""));
	const evaluatorScope = baseline && (filter === "worse" || filter === "better") ? urlEvaluator : "";
	const [search, setSearch] = useState("");
	const [offset, setOffset] = useState(0);
	// The open entry is in the URL, so a link to it can be shared.
	const [openEntry, setOpenEntry] = useQueryState("entry", parseAsString.withDefault(""));
	const [addOpen, setAddOpen] = useState(false);
	const [renameOpen, setRenameOpen] = useState(false);
	const [deleteOpen, setDeleteOpen] = useState(false);
	const debouncedSearch = useDebouncedValue(search, 300);
	useEffect(() => setOffset(0), [filter, debouncedSearch, baseline, evaluatorScope]);

	// A baseline is picked from the other runs on this run's dataset: rows are matched
	// on the dataset row they came from. The picker searches them on the server; this only asks
	// whether there is another run to compare with, and the run itself is one of the dataset's runs.
	const { data: siblingData } = useGetEvalRunsQuery({ dataset_id: run?.dataset_id, limit: 1 }, { skip: !run });
	const hasOtherRuns = (siblingData?.total ?? 0) > 1;
	// currentData, not data: while the comparison for a newly picked baseline loads or fails, the
	// previous baseline's counts and summary must not stand in for it.
	const {
		currentData: comparison,
		error: comparisonError,
		refetch: refetchComparison,
	} = useCompareEvalRunsQuery(
		{ ids: [baseline, id], limit: 1 },
		// Counts move as the run scores its rows, so they are read again while it has work left.
		{ skip: !baseline, pollingInterval: hasWork ? 2000 : 0 },
	);
	const baselineRun = baseline ? comparison?.runs.find((other) => other.id === baseline) : undefined;
	// The run as the comparison read it, so a delta against the baseline is two means of one response.
	const comparedRun = baseline ? comparison?.runs.find((other) => other.id === id) : undefined;
	// A baseline still being scored keeps the comparison read, so its summary settles with it.
	const baselineHasWork = baselineRun ? runHasWork(baselineRun) : false;
	useCompareEvalRunsQuery(
		{ ids: [baseline, id], limit: 1 },
		{ skip: !baseline || !baselineHasWork, pollingInterval: baselineHasWork ? 2000 : 0 },
	);
	const changes = baseline ? comparison?.changes[id] : undefined;
	const pickBaseline = (next: string) => {
		void setBaseline(next || null);
		if (!next && (filter === "worse" || filter === "better")) void setFilter(null);
		// An evaluator's improved or regressed rows are counted against one baseline, so any change of
		// baseline drops the scope.
		void setEvaluator(null);
	};

	const entryParams = {
		id,
		offset,
		limit: PAGE_SIZE,
		search: debouncedSearch || undefined,
		passed: filter === "notPassed" ? false : undefined,
		status: filter === "failed" ? "failed" : undefined,
		baseline: baseline || undefined,
		change: baseline && (filter === "worse" || filter === "better") ? filter : undefined,
		evaluator: evaluatorScope || undefined,
	};
	const {
		data: entriesData,
		currentData: currentEntries,
		error: entriesError,
		refetch: refetchEntries,
	} = useGetEvalRunEntriesQuery(entryParams);
	// Polling continues while the run has work, and for a page that still holds an unfinished entry:
	// when the run settles between two polls, that entry is read once more instead of staying as it was.
	const pageBusy = hasWork || (currentEntries?.entries ?? []).some(entryOrBaselineHasWork);
	useGetEvalRunEntriesQuery(entryParams, { pollingInterval: pageBusy ? 2000 : 0, skip: !pageBusy });
	// Rows for the page and filters on screen. entriesData can still hold an earlier request's rows while
	// this one loads or after it failed, so what the sheet opens and steps through comes from the current page.
	const entries = entriesData?.entries ?? [];
	const entryTotal = entriesData?.total ?? 0;
	const pageEntries = currentEntries?.entries ?? [];
	const selectedIndex = pageEntries.findIndex((entry) => entry.id === openEntry);
	// A linked entry can be on another page, or filtered out of this one: it is then read on its own.
	const readsLinked = readsLinkedEntry({
		openEntry,
		listLoaded: Boolean(currentEntries),
		listFailed: Boolean(entriesError),
		inList: selectedIndex >= 0,
	});
	// The linked entry is read again only while it is still open, which the latest render says: a
	// score answered after the sheet closed has nothing to refetch.
	const readsLinkedNow = useRef(readsLinked);
	readsLinkedNow.current = readsLinked;
	const {
		currentData: linked,
		error: linkedError,
		refetch: refetchLinked,
	} = useGetEvalRunEntryQuery({ id, entryId: openEntry }, { skip: !readsLinked });
	// An open entry is read until it is final, also after the run has settled between two polls.
	const linkedBusy = hasWork || entryOrBaselineHasWork(linked?.entry);
	useGetEvalRunEntryQuery({ id, entryId: openEntry }, { skip: !readsLinked || !linkedBusy, pollingInterval: 2000 });
	const linkedEntry = openEntry && selectedIndex < 0 ? linked?.entry : undefined;
	// A linked entry that cannot be read says so, with a retry, instead of leaving the panel closed.
	const linkedFailed = Boolean(openEntry && selectedIndex < 0 && linkedError && !linkedEntry);
	// A refresh of a linked entry that had loaded failed: the entry stays open with the failure in its sheet.
	const linkedRefreshFailed = Boolean(linkedEntry && linkedError);
	// The entries failed for the current filters: shown as a failure, not as no entries.
	const entriesFailed = Boolean(entriesError) && !currentEntries;
	// A refresh failed after this page had loaded: its last rows stay, with the failure beside them.
	const entriesRefreshFailed = Boolean(entriesError) && Boolean(currentEntries);
	// Nothing for this page and these filters has come back yet, and nothing has failed.
	const entriesPending = !currentEntries && !entriesError;
	// A linked entry that is being read: the list has not settled, or its own read is under way.
	const linkedPending = Boolean(openEntry && selectedIndex < 0 && !linkedError && !linkedEntry);
	const selectedEntry = selectedIndex >= 0 ? pageEntries[selectedIndex] : linkedEntry;

	const [stopRun] = useStopEvalRunMutation();
	const [rerunRun] = useRerunEvalRunMutation();
	const [deleteRun] = useDeleteEvalRunMutation();

	const attempt = async (action: () => Promise<unknown>, done: string) => {
		try {
			await action();
			toast({ title: done });
		} catch (actionError) {
			toast({ title: tCommon("error"), description: getErrorMessage(actionError), variant: "destructive" });
		}
	};

	// The input column comes from the rows themselves. It is remembered, so a filter
	// that matches nothing does not take the column away and reshuffle the table. This
	// sits above the early returns: every hook must run on every render.
	const shownInput = pickInputColumn(Object.keys(entries[0]?.variables ?? {}));
	const [inputColumn, setInputColumn] = useState<string | undefined>(undefined);
	if (shownInput && shownInput !== inputColumn) setInputColumn(shownInput);
	// The expected output gets a column of its own when the dataset has one. It is
	// remembered for the same reason.
	const [expectedColumn, setExpectedColumn] = useState(false);
	if (!expectedColumn && entries.some((entry) => EXPECTED in entry.variables)) setExpectedColumn(true);

	if (isLoading) return <FullPageLoader />;
	if (showLoadError(error, data) || !run) {
		return <LoadErrorView entity={t("evals.runs.list.title")} error={error} onRetry={() => void refetch()} testId="run-load-error" />;
	}

	const summary = run.summary;
	const number = (value: number) => value.toLocaleString(getLocale());
	const summaryOf = (evaluator: RunEvaluator): RunEvaluatorSummary | undefined =>
		summary?.evaluators.find((item) => item.evaluator_id === evaluator.id);
	const inputColumns = inputColumn ? [inputColumn] : [];
	const baselineSummaryOf = (evaluator: RunEvaluator): RunEvaluatorSummary | undefined =>
		baselineRun?.summary?.evaluators.find((item) => item.evaluator_id === evaluator.id);
	const filters: EntryFilter[] = baseline ? ["all", "notPassed", "failed", "worse", "better"] : ["all", "notPassed", "failed"];
	// The counts each filter would show, where the run already knows them.
	const filterCounts: Partial<Record<EntryFilter, number>> = entryFilterCounts(run);
	// Stored outputs have no call of their own to time.
	const showLatency = run.target_type !== "dataset";
	const columnCount = 2 + inputColumns.length + (expectedColumn ? 1 : 0) + run.evaluators.length + (showLatency ? 1 : 0);
	const filtering = filter !== "all" || search !== "";
	const scopedEvaluator = evaluatorScope ? run.evaluators.find((evaluator) => evaluator.id === evaluatorScope) : undefined;
	// The open entry is read again: from the page it is on, or on its own when it was linked.
	const refreshOpenEntry = () => {
		void refetch();
		void refetchEntries();
		if (readsLinkedNow.current) void refetchLinked();
	};

	return (
		<div
			className="no-padding-parent no-border-parent bg-background flex h-[calc(var(--app-content-viewport)_-_var(--app-bottom-padding))] w-full flex-col gap-2 md:flex-row"
			data-testid="run-report-page"
		>
			<PageTitle
				breadcrumbs={[{ label: t("evals.runs.list.title"), to: "/workspace/evals/runs" }, { label: run.name }]}
				tags={[
					{
						label: t(`evals.runs.status.${run.status}`),
						tone:
							run.status === "completed" ? "success" : run.status === "failed" ? "danger" : run.status === "running" ? "info" : "neutral",
						pulse: active,
						"data-testid": "run-status-tag",
					},
				]}
			/>

			<div className="bg-card flex min-h-0 min-w-0 grow flex-col gap-5 overflow-y-auto rounded-sm border p-4">
				<div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
					<RunMeta run={run} />
					<span className="flex flex-wrap gap-2">
						{canUpdate && active && (
							<Button
								variant="outline"
								size="sm"
								onClick={() => void attempt(() => stopRun(id).unwrap(), t("evals.runs.report.stopped"))}
								data-testid="run-stop-btn"
							>
								<Square className="h-4 w-4" />
								{t("evals.runs.report.stop")}
							</Button>
						)}
						{canUpdate && canRerunFailed(run) && (
							<Button
								variant="outline"
								size="sm"
								onClick={() => void attempt(() => rerunRun({ id, scope: "failed" }).unwrap(), t("evals.runs.report.rerunStarted"))}
								data-testid="run-rerun-failed-btn"
							>
								<RotateCw className="h-4 w-4" />
								{t("evals.runs.report.rerunFailed")}
							</Button>
						)}
						{canUpdate && canAddEvaluators(run) && (
							<Button variant="outline" size="sm" onClick={() => setAddOpen(true)} data-testid="run-add-evaluators-btn">
								<Plus className="h-4 w-4" />
								{t("evals.runs.report.addEvaluators")}
							</Button>
						)}
						<DropdownMenu>
							<DropdownMenuTrigger asChild>
								<Button
									variant="outline"
									size="icon"
									className="size-8"
									aria-label={t("evals.runs.list.actionsFor", { name: run.name })}
									data-testid="run-menu-btn"
								>
									<MoreHorizontal className="h-4 w-4" />
								</Button>
							</DropdownMenuTrigger>
							<DropdownMenuContent align="end">
								{canUpdate && (
									<DropdownMenuItem onClick={() => setRenameOpen(true)} data-testid="run-menu-rename">
										<Pencil className="h-4 w-4" />
										{t("promptRepo.rename")}
									</DropdownMenuItem>
								)}
								<DropdownMenuItem asChild>
									<a href={runExportUrl(id)} download data-testid="run-export-btn">
										<Download className="h-4 w-4" />
										{t("evals.runs.report.exportCsv")}
									</a>
								</DropdownMenuItem>
								<DropdownMenuItem
									onClick={() => void navigator.clipboard.writeText(run.id).then(() => toast({ title: tCommon("idCopiedGeneric") }))}
									data-testid="run-menu-copy-id"
								>
									<Copy className="h-4 w-4" />
									{tCommon("copyIdGeneric")}
								</DropdownMenuItem>
								{canDelete && !active && (
									<DropdownMenuItem variant="destructive" onClick={() => setDeleteOpen(true)} data-testid="run-menu-delete">
										<Trash2 className="h-4 w-4" />
										{tCommon("delete")}
									</DropdownMenuItem>
								)}
							</DropdownMenuContent>
						</DropdownMenu>
					</span>
				</div>

				{run.error && (
					<Alert variant="destructive" data-testid="run-error">
						<AlertCircle />
						<AlertDescription>{run.error}</AlertDescription>
					</Alert>
				)}

				<RunMetrics run={run} />

				<EvaluatorBreakdown run={run} />

				<section className="flex flex-col gap-2">
					<div className="flex flex-wrap items-center justify-between gap-2">
						<SectionHeading title={t("evals.runs.report.entries")} count={entryTotal} />
						<div className="flex flex-wrap items-center gap-2">
							{(hasOtherRuns || baseline) && (
								<div className="flex items-center gap-1">
									<RunSelector
										datasetId={run.dataset_id}
										excludeIds={[id]}
										value={baseline}
										onChange={pickBaseline}
										fallbackOption={baseline ? { value: baseline, label: baselineRun?.name ?? baseline } : null}
										placeholder={t("evals.runs.report.compareWith")}
										triggerClassName="h-8 w-56"
										data-testid="run-baseline-select"
									/>
									{baseline && (
										<Button
											variant="ghost"
											size="icon"
											className="size-8"
											aria-label={t("evals.runs.report.noBaseline")}
											title={t("evals.runs.report.noBaseline")}
											onClick={() => pickBaseline("")}
											data-testid="run-baseline-clear-btn"
										>
											<X className="size-4" />
										</Button>
									)}
								</div>
							)}
							<div className="relative">
								<Search className="text-muted-foreground absolute top-1/2 left-2.5 h-4 w-4 -translate-y-1/2" />
								<Input
									className="h-8 w-56 pl-8"
									value={search}
									placeholder={t("evals.runs.report.searchEntries")}
									aria-label={t("evals.runs.report.searchEntries")}
									onChange={(event) => setSearch(event.target.value)}
									data-testid="run-entries-search-input"
								/>
							</div>
							<Tabs
								className="max-w-full min-w-0"
								value={filter}
								onValueChange={(value) => {
									void setFilter(value as EntryFilter);
									void setEvaluator(null);
								}}
							>
								<TabsList className="h-8 rounded-sm">
									{filters.map((item) => (
										<TabsTrigger
											key={item}
											value={item}
											className="flex-none gap-1.5 rounded-sm px-3"
											data-testid={`run-entries-filter-${item}`}
										>
											{t(`evals.runs.report.filters.${item}`)}
											{filterCounts[item] !== undefined && (
												<span className="text-muted-foreground text-xs tabular-nums">{number(filterCounts[item])}</span>
											)}
										</TabsTrigger>
									))}
								</TabsList>
							</Tabs>
							{evaluatorScope && (
								<Badge variant="secondary" className="h-8 gap-1 rounded-sm font-normal" data-testid="run-entries-evaluator-scope">
									{t("evals.runs.report.scopedToEvaluator", { name: scopedEvaluator?.name ?? evaluatorScope })}
									<button
										type="button"
										className="focus-visible:ring-ring cursor-pointer rounded-sm focus-visible:ring-2 focus-visible:outline-none"
										aria-label={t("evals.runs.report.clearEvaluatorScope")}
										title={t("evals.runs.report.clearEvaluatorScope")}
										onClick={() => void setEvaluator(null)}
										data-testid="run-entries-evaluator-scope-clear-btn"
									>
										<X className="size-3" />
									</button>
								</Badge>
							)}
						</div>
					</div>

					{linkedFailed && (
						<Alert variant="destructive" data-testid="run-linked-entry-error">
							<AlertCircle />
							<AlertDescription className="flex flex-wrap items-center gap-2">
								<span>{t("evals.runs.report.entryLoadFailed")}</span>
								<Button variant="outline" size="sm" onClick={() => void refetchLinked()} data-testid="run-linked-entry-retry-btn">
									{tCommon("retry")}
								</Button>
								<Button variant="ghost" size="sm" onClick={() => void setOpenEntry(null)} data-testid="run-linked-entry-close-btn">
									{tCommon("close")}
								</Button>
							</AlertDescription>
						</Alert>
					)}
					{linkedPending && (
						<Alert data-testid="run-linked-entry-pending">
							<Loader2 className="animate-spin" />
							<AlertDescription className="flex flex-wrap items-center gap-2">
								<span>{t("evals.runs.report.entryOpening")}</span>
								<Button variant="ghost" size="sm" onClick={() => void setOpenEntry(null)} data-testid="run-linked-entry-cancel-btn">
									{tCommon("cancel")}
								</Button>
							</AlertDescription>
						</Alert>
					)}
					{baseline && Boolean(comparisonError) && (
						<Alert variant="destructive" data-testid="run-comparison-error">
							<AlertCircle />
							<AlertDescription className="flex flex-wrap items-center gap-2">
								<span>{t("evals.runs.report.comparisonFailed")}</span>
								<Button variant="outline" size="sm" onClick={() => void refetchComparison()} data-testid="run-comparison-retry-btn">
									{tCommon("retry")}
								</Button>
							</AlertDescription>
						</Alert>
					)}
					{entriesRefreshFailed && (
						<Alert variant="destructive" data-testid="run-entries-refresh-error">
							<AlertCircle />
							<AlertDescription className="flex flex-wrap items-center gap-2">
								<span>{t("evals.runs.report.entriesRefreshFailed")}</span>
								<Button variant="outline" size="sm" onClick={() => void refetchEntries()} data-testid="run-entries-refresh-retry-btn">
									{tCommon("retry")}
								</Button>
							</AlertDescription>
						</Alert>
					)}
					<div className="overflow-x-auto rounded-sm border">
						<Table
							data-testid="run-entries-table"
							containerClassName="@container"
							className="table-fixed"
							style={{
								minWidth:
									ENTRY_WIDTHS.number +
									ENTRY_WIDTHS.input * inputColumns.length +
									ENTRY_WIDTHS.output +
									(expectedColumn ? ENTRY_WIDTHS.expected : 0) +
									ENTRY_WIDTHS.evaluator * run.evaluators.length +
									(showLatency ? ENTRY_WIDTHS.latency : 0),
							}}
						>
							<TableHeader>
								<TableRow className="hover:bg-transparent">
									<TableHead style={{ width: ENTRY_WIDTHS.number }}>#</TableHead>
									{inputColumns.map((name) => (
										<TableHead key={name} style={{ width: ENTRY_WIDTHS.input }}>
											<TruncatedLabel tooltipSide="top" className="block">
												{name}
											</TruncatedLabel>
										</TableHead>
									))}
									<TableHead style={{ width: ENTRY_WIDTHS.output }}>{t("evals.runs.report.output")}</TableHead>
									{expectedColumn && <TableHead style={{ width: ENTRY_WIDTHS.expected }}>{t("evals.runs.report.expected")}</TableHead>}
									{run.evaluators.map((evaluator) => {
										const item = summaryOf(evaluator);
										const before = baselineSummaryOf(evaluator);
										const change = changes?.[evaluator.id];
										const current = comparedRun?.summary?.evaluators.find((other) => other.evaluator_id === evaluator.id);
										const moved = current?.mean !== undefined && before?.mean !== undefined ? current.mean - before.mean : null;
										const mean = headerMean(item, current, Boolean(baseline));
										return (
											<TableHead
												key={evaluator.id}
												style={{ width: ENTRY_WIDTHS.evaluator }}
												data-testid={`run-entries-head-${evaluator.name}`}
											>
												{/* One line, as in the runs list: the name, its average and, against a baseline, what changed. */}
												<span className="flex items-center gap-1.5">
													<TruncatedLabel tooltipSide="top">{evaluator.name}</TruncatedLabel>
													<span className="text-muted-foreground shrink-0 text-xs font-normal tabular-nums">
														{t("evals.runs.compare.avg")} {mean !== undefined ? formatFigure(mean, getLocale()) : "–"}
													</span>
													{baseline && (
														<span
															className="flex shrink-0 items-center gap-1.5 text-xs font-normal tabular-nums"
															title={`${t("evals.runs.compare.baseline")}: ${before?.mean !== undefined ? formatFigure(before.mean, getLocale()) : "–"}`}
															data-testid={`run-entries-head-baseline-${evaluator.name}`}
														>
															{moved !== null && !roundsToZero(moved) && (
																<span className={moved > 0 ? "text-chart-success-ink" : "text-chart-error-ink"}>
																	{signed(moved, getLocale())}
																</span>
															)}
															{/* The counts are over every row of the run, and open the rows they count. */}
															{change && change.improved > 0 && (
																<button
																	type="button"
																	className="text-chart-success-ink flex cursor-pointer items-center gap-0.5 hover:underline"
																	title={t("evals.runs.compare.improved", { count: change.improved })}
																	aria-label={t("evals.runs.compare.improved", { count: change.improved })}
																	onClick={() => {
																		// The counts are over the whole run, so a search would show fewer rows.
																		setSearch("");
																		void setFilter("better");
																		void setEvaluator(evaluator.id);
																	}}
																	data-testid={`run-entries-improved-${evaluator.name}`}
																>
																	<TrendingUp className="h-3 w-3" />
																	{number(change.improved)}
																</button>
															)}
															{change && change.regressed > 0 && (
																<button
																	type="button"
																	className="text-chart-error-ink flex cursor-pointer items-center gap-0.5 hover:underline"
																	title={t("evals.runs.compare.regressed", { count: change.regressed })}
																	aria-label={t("evals.runs.compare.regressed", { count: change.regressed })}
																	onClick={() => {
																		setSearch("");
																		void setFilter("worse");
																		void setEvaluator(evaluator.id);
																	}}
																	data-testid={`run-entries-regressed-${evaluator.name}`}
																>
																	<TrendingDown className="h-3 w-3" />
																	{number(change.regressed)}
																</button>
															)}
														</span>
													)}
												</span>
											</TableHead>
										);
									})}
									{showLatency && (
										<TableHead className="text-right" style={{ width: ENTRY_WIDTHS.latency }}>
											{t("evals.runs.report.latency")}
										</TableHead>
									)}
								</TableRow>
							</TableHeader>
							<TableBody className={cn("transition-opacity", currentEntries ? undefined : "opacity-60")}>
								{/* A failed read shows the failure, also over rows an earlier read left on screen. */}
								{(entriesFailed || entries.length === 0) && (
									<TableRow className="hover:bg-transparent">
										<TableCell colSpan={columnCount} className="h-64 whitespace-normal">
											{/* The table can be wider than its box, so the message sticks to the part in view. */}
											<div
												className="sticky left-4 flex w-[calc(100cqw-2rem)] flex-col items-center gap-3 text-center"
												data-testid="run-entries-empty"
											>
												<span className="bg-muted text-muted-foreground flex size-10 items-center justify-center rounded-sm">
													{entriesPending && !entriesFailed ? (
														<Loader2 className="size-5 animate-spin" strokeWidth={1.5} />
													) : (
														<SearchX className="size-5" strokeWidth={1.5} />
													)}
												</span>
												<div className="flex flex-col gap-1">
													<span className="text-sm font-medium">
														{entriesFailed
															? t("evals.runs.report.entriesLoadFailed")
															: entriesPending
																? tCommon("loading")
																: t("evals.runs.report.noEntries")}
													</span>
													{entriesFailed ? (
														<span className="text-muted-foreground text-sm">{getErrorMessage(entriesError)}</span>
													) : (
														!entriesPending &&
														filtering && <span className="text-muted-foreground text-sm">{t("evals.runs.report.noEntriesHint")}</span>
													)}
												</div>
												{entriesFailed && (
													<Button variant="outline" size="sm" onClick={() => void refetchEntries()} data-testid="run-entries-retry-btn">
														{tCommon("retry")}
													</Button>
												)}
												{!entriesFailed && !entriesPending && filtering && (
													<Button
														variant="outline"
														size="sm"
														onClick={() => {
															void setFilter(null);
															void setEvaluator(null);
															setSearch("");
														}}
														data-testid="run-entries-reset-btn"
													>
														{t("evals.datasets.list.resetFilters")}
													</Button>
												)}
											</div>
										</TableCell>
									</TableRow>
								)}
								{(entriesFailed ? [] : entries).map((entry, index) => (
									<TableRow
										key={entry.id}
										data-state={entry.id === openEntry ? "selected" : undefined}
										className="h-11 cursor-pointer text-sm [&>td]:py-1.5"
										onClick={() => void setOpenEntry(entry.id)}
										data-testid={`run-entry-row-${offset + index + 1}`}
									>
										<TableCell className="text-muted-foreground tabular-nums">
											{/* No handler of its own: it is the keyboard's way in, and its click reaches the row. */}
											<button
												type="button"
												className="focus-visible:ring-ring cursor-pointer rounded-sm focus-visible:ring-2 focus-visible:outline-none"
												aria-label={t("evals.runs.report.openRow", { number: entry.seq })}
											>
												{entry.seq}
											</button>
										</TableCell>
										{inputColumns.map((name) => (
											<TableCell key={name} className="truncate" title={entry.variables[name]}>
												{entry.variables[name]}
											</TableCell>
										))}
										<TableCell className={cn("leading-tight", entry.status === "failed" && "text-destructive")}>
											<div className="truncate" title={entry.status === "failed" ? entry.error : entry.output}>
												{entry.status === "failed" ? entry.error : entry.output}
											</div>
										</TableCell>
										{expectedColumn && (
											<TableCell className="text-muted-foreground truncate" title={entry.variables[EXPECTED]}>
												{entry.variables[EXPECTED]}
											</TableCell>
										)}
										{run.evaluators.map((evaluator) => (
											<ResultCell
												key={evaluator.id}
												evaluatorName={evaluator.name}
												result={resultOf(entry, evaluator.id)}
												baseline={entry.baseline ? resultOf(entry.baseline, evaluator.id) : undefined}
												delta={scoreDelta(entry, entry.baseline, evaluator.id)}
											/>
										))}
										{showLatency && (
											<TableCell className="text-muted-foreground text-right tabular-nums">
												{formatDuration(entry.target_latency_ms, getLocale())}
											</TableCell>
										)}
									</TableRow>
								))}
							</TableBody>
						</Table>
					</div>

					<RunsPagination offset={offset} limit={PAGE_SIZE} total={entryTotal} onOffsetChange={setOffset} testId="run-entries" />
				</section>
			</div>

			<EntryPanel
				run={run}
				entry={selectedEntry}
				number={selectedEntry?.seq ?? 0}
				refreshFailed={
					linkedRefreshFailed
						? () => void refetchLinked()
						: selectedIndex >= 0 && entriesRefreshFailed
							? () => void refetchEntries()
							: undefined
				}
				canUpdate={canUpdate && !active}
				onRefresh={refreshOpenEntry}
				onClose={() => void setOpenEntry(null)}
				onPrevious={selectedIndex > 0 ? () => void setOpenEntry(pageEntries[selectedIndex - 1].id) : undefined}
				onNext={
					selectedIndex >= 0 && selectedIndex < pageEntries.length - 1
						? () => void setOpenEntry(pageEntries[selectedIndex + 1].id)
						: undefined
				}
				onRerun={(entryId) => void attempt(() => rerunRun({ id, entryIds: [entryId] }).unwrap(), t("evals.runs.report.rerunStarted"))}
			/>
			<AddEvaluatorsDialog run={run} open={addOpen} onOpenChange={setAddOpen} />
			<RenameRunDialog run={run} open={renameOpen} onOpenChange={setRenameOpen} />
			<AlertDialog open={deleteOpen} onOpenChange={setDeleteOpen}>
				<AlertDialogContent>
					<AlertDialogHeader>
						<AlertDialogTitle>{t("evals.datasets.list.deleteTitle", { name: run.name })}</AlertDialogTitle>
						<AlertDialogDescription>{t("evals.runs.list.deleteDescription")}</AlertDialogDescription>
					</AlertDialogHeader>
					<AlertDialogFooter>
						<AlertDialogCancel data-testid="run-delete-cancel-btn">{tCommon("cancel")}</AlertDialogCancel>
						<AlertDialogAction
							onClick={() =>
								void deleteRun(id)
									.unwrap()
									.then(() => {
										toast({ title: t("evals.datasets.list.deleted", { name: run.name }) });
										onDeleted();
									})
									.catch((deleteError) =>
										toast({ title: tCommon("error"), description: getErrorMessage(deleteError), variant: "destructive" }),
									)
							}
							data-testid="run-delete-confirm-btn"
						>
							{tCommon("delete")}
						</AlertDialogAction>
					</AlertDialogFooter>
				</AlertDialogContent>
			</AlertDialog>
		</div>
	);
}

// useScoreText writes a score as the UI language does: yes and no for a boolean, the locale's
// decimal mark for a number.
function useScoreText() {
	const { t } = useTranslation("config");
	return (score: RunScore | undefined): string =>
		formatScore(score, getLocale(), { yes: t("evals.runs.report.yes"), no: t("evals.runs.report.no") });
}

// resultLabel is the text of a result's cell: its score and verdict, or its state.
function useResultLabel() {
	const { t } = useTranslation("config");
	const scoreText = useScoreText();
	return (result: RunResult | undefined): string => {
		if (!result) return t("evals.runs.report.notRun");
		if (result.status === "awaiting_review") return t("evals.runs.report.waiting");
		if (result.status === "not_applicable") return t("evals.runs.report.notApplicable");
		if (result.status === "failed") return t("evals.runs.report.error");
		if (result.status !== "completed") return t(`evals.runs.status.${result.status === "queued" ? "queued" : "running"}`);
		if (result.pass === undefined) return scoreText(result.score);
		const verdict = result.pass ? t("evals.runs.report.pass") : t("evals.runs.report.fail");
		if (result.score?.bool !== undefined) {
			// A yes or no answer is shown only when the pass rule made the verdict say otherwise.
			if (!boolAnswerDiffers(result)) return verdict;
			return `${scoreText(result.score)} · ${verdict}`;
		}
		return `${scoreText(result.score)} · ${verdict}`;
	};
}

const resultClass: Record<ResultTone, string> = {
	pass: "text-chart-success-ink",
	fail: "text-chart-error-ink",
	warn: "text-chart-warning-ink",
	none: "text-muted-foreground",
};

// ResultMark is a result's score and verdict, coloured by its state with a dot, as a
// run's status is. The words carry the meaning; the colour only repeats it.
function ResultMark({ result }: { result: RunResult | undefined }) {
	const label = useResultLabel();
	const scoreText = useScoreText();
	const tone = resultTone(result);
	return (
		<span
			className={cn("inline-flex max-w-full items-center gap-1.5 font-medium tabular-nums", resultClass[tone])}
			title={result?.error || (result?.score ? scoreText(result.score) : undefined)}
		>
			{tone !== "none" && <span className="size-1.5 shrink-0 rounded-full bg-current" aria-hidden />}
			<span className="truncate">{label(result)}</span>
		</span>
	);
}

// ResultCell is one evaluator's result for one entry. Against a baseline it shows only
// what changed: how far the score moved, or the verdict it moved from. The baseline's
// result is on hover.
interface ResultCellProps {
	evaluatorName: string;
	result: RunResult | undefined;
	// The baseline run's result for the same row and evaluator, when there is one.
	baseline?: RunResult;
	// How far the score moved from the baseline's, or null when it cannot be told.
	delta?: number | null;
}

function ResultCell({ evaluatorName, result, baseline, delta }: ResultCellProps) {
	const { t } = useTranslation("config");
	const label = useResultLabel();
	const tone = resultTone(result);
	const before = baseline ? label(baseline) : undefined;
	const moved = delta !== null && delta !== undefined && !roundsToZero(delta) ? delta : null;
	// A score with no number to move, such as yes or no, can still change its verdict.
	const flipped = moved === null && before !== undefined && before !== label(result);
	return (
		<TableCell
			className="whitespace-nowrap"
			data-tone={tone}
			data-testid={`run-entry-cell-${evaluatorName}`}
			title={before === undefined ? undefined : `${t("evals.runs.compare.baseline")}: ${before}`}
		>
			<div className="flex min-w-0 items-center gap-2">
				{flipped && (
					// A long baseline label is cut short so the current result keeps its place; the full
					// label is in the cell's tooltip.
					<span className="text-muted-foreground flex min-w-0 shrink items-center gap-1 text-xs" data-testid="run-entry-baseline-score">
						<span className="max-w-20 truncate">{before}</span>
						<span aria-hidden>→</span>
					</span>
				)}
				<ResultMark result={result} />
				{moved !== null && (
					<span
						className={cn("rounded-sm px-1 text-xs tabular-nums", toneClass[moved > 0 ? "pass" : "fail"])}
						data-testid="run-entry-baseline-score"
					>
						{signed(moved, getLocale())}
					</span>
				)}
			</div>
		</TableCell>
	);
}

interface EntryPanelProps {
	run: Run;
	// The entry to show, or undefined while the sheet is closed.
	entry: RunEntry | undefined;
	number: number;
	canUpdate: boolean;
	onClose: () => void;
	onPrevious?: () => void;
	onNext?: () => void;
	onRerun: (entryId: string) => void;
	// Set when a refresh of the open entry failed: the sheet shows the failure and retries with it.
	refreshFailed?: () => void;
	// Reads the open entry again, after the server said it changed under the sheet.
	onRefresh: () => void;
}

// EntryPanel shows one entry in full, in a sheet over the report: the row's variables,
// the output, and each evaluator's score with its reasoning. A human evaluator is
// scored here. It is closed while there is no entry.
function EntryPanel({ run, entry, number, canUpdate, onClose, onPrevious, onNext, onRerun, refreshFailed, onRefresh }: EntryPanelProps) {
	return (
		<Sheet open={Boolean(entry)} onOpenChange={(open) => !open && onClose()}>
			<SheetContent
				resizeKey="run-entry"
				className="border-secondary flex w-full flex-col gap-2 overflow-x-hidden border p-0 sm:max-w-[60%] 2xl:max-w-[40%]"
				aria-describedby={undefined}
				data-testid="run-entry-panel"
			>
				{entry && (
					<EntryDetail
						run={run}
						entry={entry}
						number={number}
						canUpdate={canUpdate}
						onClose={onClose}
						onPrevious={onPrevious}
						onNext={onNext}
						onRerun={onRerun}
						refreshFailed={refreshFailed}
						onRefresh={onRefresh}
					/>
				)}
			</SheetContent>
		</Sheet>
	);
}

function EntryDetail({
	run,
	entry,
	number,
	canUpdate,
	onClose,
	onPrevious,
	onNext,
	onRerun,
	refreshFailed,
	onRefresh,
}: Omit<EntryPanelProps, "entry"> & { entry: RunEntry }) {
	const { t, i18n } = useTranslation("config");
	const { t: tCommon } = useTranslation("common");
	const names = orderVariables(Object.keys(entry.variables)).filter((name) => name !== EXPECTED);
	const failed = entry.status === "failed";
	const outputFacts = [
		entry.target_latency_ms ? formatDuration(entry.target_latency_ms, getLocale()) : "",
		entry.target_total_tokens ? t("evals.runs.report.tokens", { count: entry.target_total_tokens }) : "",
		entry.target_cost ? formatMoney(entry.target_cost, getLocale()) : "",
	].filter(Boolean);

	// The same keys as the other detail sheets step through the rows on the page.
	const { prev: prevKeys, next: nextKeys } = useSheetNavigation({
		enabled: true,
		hasPrev: Boolean(onPrevious),
		hasNext: Boolean(onNext),
		onNavigate: (direction) => (direction === "prev" ? onPrevious : onNext)?.(),
	});

	return (
		<>
			{/* The header of the log details sheet: actions, navigation and title, with close on the right. */}
			<div className="bg-card sticky -top-5 z-20 mx-4 flex items-center justify-between gap-3 pt-4 pb-2 md:mx-8 md:pt-8">
				<div className="text-muted-foreground flex min-w-0 flex-wrap items-center gap-2 text-sm">
					{canUpdate && (
						<Button variant="outline" size="sm" onClick={() => onRerun(entry.id)} data-testid="run-entry-rerun-btn">
							<RotateCw className="h-4 w-4" />
							{t("evals.runs.report.rerunRow")}
						</Button>
					)}
					<SheetNavigationButtons
						hasPrev={Boolean(onPrevious)}
						hasNext={Boolean(onNext)}
						onNavigate={(direction) => (direction === "prev" ? onPrevious : onNext)?.()}
						prevKeys={prevKeys}
						nextKeys={nextKeys}
					/>
					<SheetTitle className="text-foreground text-sm font-medium">{t("evals.runs.report.row", { number })}</SheetTitle>
					<PageTagBadge
						tag={{
							label: t(`evals.runs.entryStatus.${entry.status}`),
							tone: failed ? "danger" : entry.status === "completed" ? "neutral" : "info",
							"data-testid": "run-entry-status",
						}}
					/>
					{entry.passed !== undefined && entry.passed !== null && (
						<PageTagBadge
							tag={{
								label: entry.passed ? t("evals.runs.report.verdictPass") : t("evals.runs.report.verdictFail"),
								tone: entry.passed ? "success" : "danger",
								"data-testid": "run-entry-verdict",
							}}
						/>
					)}
					<span className="text-muted-foreground" data-testid="run-entry-attempt">
						{t("evals.runs.report.attempt", { number: entry.attempt })}
					</span>
				</div>
				<Button
					variant="ghost"
					className="size-7"
					type="button"
					onClick={onClose}
					aria-label={tCommon("close")}
					data-testid="run-entry-close-btn"
				>
					<X className="h-3 w-3" />
				</Button>
			</div>
			<div className="relative flex flex-col gap-6 px-4 pb-4 text-sm md:px-8 md:pb-8">
				{refreshFailed && (
					<Alert variant="destructive" data-testid="run-entry-refresh-error">
						<AlertCircle />
						<AlertDescription className="flex flex-wrap items-center gap-2">
							<span>{t("evals.runs.report.entryRefreshFailed")}</span>
							<Button variant="outline" size="sm" onClick={refreshFailed} data-testid="run-entry-refresh-retry-btn">
								{tCommon("retry")}
							</Button>
						</AlertDescription>
					</Alert>
				)}
				<div className="flex flex-col gap-4">
					{names.map((name) => (
						<Field key={name} label={name} value={entry.variables[name]} mono testId={`run-entry-field-${name}`} />
					))}
					<Field
						label={t("evals.runs.report.output")}
						facts={outputFacts.join(" · ")}
						value={failed ? (entry.error ?? "") : entry.output}
						destructive={failed}
						testId="run-entry-field-output"
					/>
					{EXPECTED in entry.variables && (
						<Field label={t("evals.runs.report.expected")} value={entry.variables[EXPECTED]} testId="run-entry-field-expected" />
					)}
					{entry.baseline && (
						<Field
							label={`${t("evals.runs.report.output")} · ${t("evals.runs.compare.baseline")}`}
							value={entry.baseline.status === "failed" ? (entry.baseline.error ?? "") : entry.baseline.output}
							destructive={entry.baseline.status === "failed"}
							testId="run-entry-field-baseline-output"
						/>
					)}
					{entry.tool_calls && <Field label="tool_calls" value={entry.tool_calls} mono code testId="run-entry-field-tool-calls" />}
				</div>
				<div className="flex flex-col gap-2">
					<h3 className="text-sm font-medium">{t("evals.runs.form.evaluators")}</h3>
					{run.evaluators.map((evaluator) => {
						const result = resultOf(entry, evaluator.id);
						const detail = result?.error || result?.reasoning;
						const facts = result
							? [
									result.latency_ms ? formatDuration(result.latency_ms, getLocale()) : "",
									result.total_tokens ? t("evals.runs.report.tokens", { count: result.total_tokens }) : "",
									result.cost ? formatMoney(result.cost, getLocale()) : "",
								].filter(Boolean)
							: [];
						return (
							<div key={evaluator.id} className="rounded-sm border" data-testid={`run-entry-result-${evaluator.name}`}>
								<div className="bg-muted/30 flex flex-wrap items-center justify-between gap-2 px-3 py-2">
									<span className="flex min-w-0 items-center gap-2">
										<span className="truncate font-medium">{evaluator.name}</span>
										<Badge variant="outline" className="rounded-sm font-normal">
											{t(`evals.types.${evaluator.type}`)}
										</Badge>
									</span>
									<span className="flex items-center gap-3">
										{facts.length > 0 && <span className="text-muted-foreground font-mono text-xs">{facts.join(" · ")}</span>}
										<ResultMark result={result} />
									</span>
								</div>
								{(detail || (evaluator.type === "human" && result && canUpdate)) && (
									<div className="flex flex-col gap-2 border-t px-3 py-2.5">
										{detail && (
											<p className={cn("leading-relaxed break-words whitespace-pre-wrap", result?.error && "text-destructive")}>{detail}</p>
										)}
										{evaluator.type === "human" && result && canUpdate && (
											<ReviewForm
												key={result.id}
												runId={run.id}
												entryId={entry.id}
												attempt={entry.attempt}
												refreshFailed={Boolean(refreshFailed)}
												onStale={onRefresh}
												evaluatorId={evaluator.id}
												evaluatorVersion={evaluator.version}
												evaluatorConfig={evaluator.config}
												language={i18n.language}
											/>
										)}
									</div>
								)}
							</div>
						);
					})}
				</div>
			</div>
		</>
	);
}

// Field shows one value of an entry in a box, under its name. Long values scroll
// inside the box, so one large cell does not push the scores off the screen.
function Field({
	label,
	value,
	facts,
	mono,
	code,
	destructive,
	testId,
}: {
	label: string;
	value: string;
	// Small print beside the label, such as how long the call took.
	facts?: string;
	// The label is a variable name.
	mono?: boolean;
	// The value is JSON or code.
	code?: boolean;
	destructive?: boolean;
	testId?: string;
}) {
	return (
		<div className="flex flex-col gap-1.5" data-testid={testId}>
			<div className="flex flex-wrap items-baseline justify-between gap-2">
				<span className={cn("text-muted-foreground text-xs font-medium", mono && "font-mono")}>{label}</span>
				{facts && <span className="text-muted-foreground font-mono text-xs">{facts}</span>}
			</div>
			<div
				className={cn(
					"bg-muted/40 max-h-72 overflow-y-auto rounded-sm border px-3 py-2 leading-relaxed break-words whitespace-pre-wrap",
					code && "font-mono text-xs",
					destructive && "text-destructive",
					!value && "text-muted-foreground",
				)}
			>
				{value || "–"}
			</div>
		</div>
	);
}

// isConflict reports whether a request failed with 409 Conflict.
function isConflict(error: unknown): boolean {
	return typeof error === "object" && error !== null && "status" in error && error.status === 409;
}

// ReviewForm takes a reviewer's score for a human evaluator, showing only the controls valid for
// the version of the evaluator the run pinned (which can differ from the evaluator's latest version).
// The grading style is read from the config the run copied for that version, as the server scores
// against it, so it needs no request and still works once the evaluator is deleted. No control is
// usable until that config is known. The score is for the attempt
// the sheet shows: it waits while the sheet's refresh is failing, and a rerun the server reports
// since then reads the entry again instead of scoring the new attempt.
export function ReviewForm(props: ReviewFormProps) {
	// A draft belongs to the attempt it was typed for, so a new attempt starts a blank form.
	return <ReviewFormBody key={props.attempt} {...props} />;
}

interface ReviewFormProps {
	runId: string;
	entryId: string;
	// The entry's attempt the sheet shows.
	attempt: number;
	// A refresh of the entry failed, so what the sheet shows may be out of date.
	refreshFailed: boolean;
	// Reads the entry again after the server refused a score for an attempt it no longer runs.
	onStale: () => void;
	evaluatorId: string;
	evaluatorVersion: number;
	// The config of the pinned version, as the run stores it.
	evaluatorConfig: EvaluatorConfig | undefined;
	// The UI language, which sets the decimal mark a typed score is read with.
	language: string;
}

// ReviewFormBody is ReviewForm's form for one attempt.
function ReviewFormBody({
	runId,
	entryId,
	attempt,
	refreshFailed,
	onStale,
	evaluatorId,
	evaluatorVersion,
	evaluatorConfig,
	language,
}: ReviewFormProps) {
	const { t } = useTranslation("config");
	const { t: tCommon } = useTranslation("common");
	const { toast } = useToast();
	const [review, { isLoading }] = useReviewEvalRunResultMutation();
	const pinned = useMemo(
		() => (evaluatorConfig ? [{ version: evaluatorVersion, config: evaluatorConfig }] : undefined),
		[evaluatorConfig, evaluatorVersion],
	);
	const style = pinnedGradingStyle(pinned, evaluatorVersion);
	const options = pinnedGradingOptions(pinned, evaluatorVersion);
	const scale = pinnedGradingScale(pinned, evaluatorVersion);
	const controls = reviewControls(style, options);
	// Without the pinned config the controls would fall back to ones that can send a score of the
	// wrong kind, so nothing is usable until the run's copy holds it.
	const controlsDisabled = isLoading || !evaluatorConfig || refreshFailed;
	const schema = useMemo(() => reviewScoreSchema(style, language), [style, language]);
	const form = useForm<ReviewScoreFormValues>({
		resolver: zodResolver(schema),
		defaultValues: { score: "", note: "" },
	});

	const send = async (score: boolean | number | string) => {
		try {
			await review({
				id: runId,
				entryId,
				evaluatorId,
				attempt,
				score,
				reasoning: form.getValues("note") || undefined,
			}).unwrap();
			toast({ title: t("evals.runs.report.reviewed") });
		} catch (error) {
			if (isConflict(error)) {
				// The notice comes first: the entry read can fail when the sheet has closed since.
				toast({ title: t("evals.runs.report.reviewStale"), variant: "destructive" });
				onStale();
				return;
			}
			toast({
				title: tCommon("error"),
				description: getErrorMessage(error),
				variant: "destructive",
			});
		}
	};
	// A typed value that reads as a number is sent as one, unless the pinned evaluator takes labels.
	const submit = form.handleSubmit((values) => send(reviewScore(values.score, style, language)));
	const scorePlaceholder = scale
		? `${formatFigure(scale.min, getLocale())}–${formatFigure(scale.max, getLocale())}`
		: controls.yesNo
			? t("evals.runs.report.scorePlaceholder")
			: t("evals.runs.report.yourScore");

	return (
		<Form {...form}>
			<form
				className="mt-1 flex flex-col gap-2"
				onSubmit={(event) => {
					if (controls.input) {
						void submit(event);
					} else {
						event.preventDefault();
					}
				}}
				noValidate
				data-testid="run-review-form"
			>
				{refreshFailed && (
					<p className="text-muted-foreground text-xs" data-testid="run-review-blocked">
						{t("evals.runs.report.reviewBlockedRefreshFailed")}
					</p>
				)}
				<div role="group" aria-label={t("evals.runs.report.yourScore")} className="flex flex-wrap items-start gap-2">
					{controls.yesNo && (
						<>
							<Button
								type="button"
								variant="outline"
								disabled={controlsDisabled}
								onClick={() => void send(true)}
								data-testid="run-review-yes-btn"
							>
								{t("evals.runs.report.yes")}
							</Button>
							<Button
								type="button"
								variant="outline"
								disabled={controlsDisabled}
								onClick={() => void send(false)}
								data-testid="run-review-no-btn"
							>
								{t("evals.runs.report.no")}
							</Button>
						</>
					)}
					{controls.options.map((option) => (
						<Button
							key={option}
							type="button"
							variant="outline"
							disabled={controlsDisabled}
							onClick={() => void send(option)}
							data-testid={`run-review-option-${option}`}
						>
							{option}
						</Button>
					))}
					{controls.input && (
						<>
							<FormField
								control={form.control}
								name="score"
								render={({ field }) => (
									<FormItem className="gap-1">
										<FormControl>
											<Input
												{...field}
												className="h-7.5 w-28"
												inputMode={controls.numeric ? "decimal" : undefined}
												disabled={controlsDisabled}
												placeholder={scorePlaceholder}
												aria-label={t("evals.runs.report.yourScore")}
												data-testid="run-review-score-input"
											/>
										</FormControl>
										<FormMessage className="text-xs" data-testid="run-review-score-error" />
									</FormItem>
								)}
							/>
							<Button
								type="submit"
								variant="outline"
								disabled={controlsDisabled || form.watch("score").trim() === ""}
								data-testid="run-review-save-btn"
							>
								{tCommon("save")}
							</Button>
						</>
					)}
				</div>
				<FormField
					control={form.control}
					name="note"
					render={({ field }) => (
						<FormItem>
							<FormControl>
								<Input
									{...field}
									className="h-7.5"
									placeholder={t("evals.runs.report.note")}
									aria-label={t("evals.runs.report.note")}
									data-testid="run-review-note-input"
								/>
							</FormControl>
						</FormItem>
					)}
				/>
			</form>
		</Form>
	);
}

// AddEvaluatorsDialog scores a finished run's stored outputs with more evaluators.
function AddEvaluatorsDialog({ run, open, onOpenChange }: { run: Run; open: boolean; onOpenChange: (open: boolean) => void }) {
	const { t } = useTranslation("config");
	const { t: tCommon } = useTranslation("common");
	const { toast } = useToast();
	const [addEvaluators, { isLoading }] = useAddEvalRunEvaluatorsMutation();
	const [picked, setPicked] = useState<string[]>([]);
	useEffect(() => {
		if (open) setPicked([]);
	}, [open]);
	const taken = useMemo(() => run.evaluators.map((evaluator) => evaluator.id), [run.evaluators]);

	const submit = async () => {
		try {
			await addEvaluators({ id: run.id, evaluators: picked.map((evaluatorId) => ({ id: evaluatorId })) }).unwrap();
			onOpenChange(false);
		} catch (error) {
			toast({ title: tCommon("error"), description: getErrorMessage(error), variant: "destructive" });
		}
	};

	return (
		<Dialog open={open} onOpenChange={onOpenChange}>
			<DialogContent className="max-w-md" data-testid="run-add-evaluators-dialog">
				<DialogHeader>
					<DialogTitle>{t("evals.runs.report.addEvaluators")}</DialogTitle>
				</DialogHeader>
				<EvaluatorSelector
					multiple
					noPortal
					excludeIds={taken}
					value={picked}
					onChange={setPicked}
					placeholder={t("evals.runs.form.pickEvaluators")}
					data-testid="run-add-evaluators-select"
				/>
				<DialogFooter>
					<Button variant="outline" onClick={() => onOpenChange(false)} data-testid="run-add-evaluators-cancel-btn">
						{tCommon("cancel")}
					</Button>
					<Button disabled={picked.length === 0 || isLoading} onClick={() => void submit()} data-testid="run-add-evaluators-submit-btn">
						{t("evals.runs.report.addEvaluators")}
					</Button>
				</DialogFooter>
			</DialogContent>
		</Dialog>
	);
}
// RenameRunDialog changes a run's name. Its tags are kept.
function RenameRunDialog({ run, open, onOpenChange }: { run: Run; open: boolean; onOpenChange: (open: boolean) => void }) {
	const { t } = useTranslation("config");
	const { t: tCommon } = useTranslation("common");
	const { toast } = useToast();
	const [updateRun, { isLoading }] = useUpdateEvalRunMutation();
	const form = useForm<RenameRunFormValues>({
		resolver: zodResolver(renameRunSchema),
		defaultValues: { name: run.name },
	});
	useEffect(() => {
		if (open) form.reset({ name: run.name });
	}, [open, run.name, form]);

	const submit = form.handleSubmit(async (values) => {
		try {
			await updateRun({ id: run.id, name: values.name, tags: run.tags }).unwrap();
			onOpenChange(false);
		} catch (error) {
			toast({
				title: tCommon("error"),
				description: getErrorMessage(error),
				variant: "destructive",
			});
		}
	});

	return (
		<Dialog open={open} onOpenChange={onOpenChange}>
			<DialogContent className="max-w-md" data-testid="run-rename-dialog">
				<DialogHeader>
					<DialogTitle>{t("promptRepo.rename")}</DialogTitle>
				</DialogHeader>
				<Form {...form}>
					<form className="flex flex-col gap-4" onSubmit={(event) => void submit(event)} noValidate>
						<FormField
							control={form.control}
							name="name"
							render={({ field }) => (
								<FormItem className="gap-2">
									<FormLabel>{t("evals.datasets.form.name")}</FormLabel>
									<FormControl>
										<Input {...field} data-testid="run-rename-input" />
									</FormControl>
									<FormMessage data-testid="run-rename-error" />
								</FormItem>
							)}
						/>
						<DialogFooter>
							<Button type="button" variant="outline" onClick={() => onOpenChange(false)} data-testid="run-rename-cancel-btn">
								{tCommon("cancel")}
							</Button>
							<Button type="submit" disabled={isLoading} data-testid="run-rename-submit-btn">
								{tCommon("save")}
							</Button>
						</DialogFooter>
					</form>
				</Form>
			</DialogContent>
		</Dialog>
	);
}