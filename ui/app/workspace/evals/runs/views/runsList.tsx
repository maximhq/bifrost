import FullPageLoader from "@/components/fullPageLoader";
import { LoadErrorView } from "@/components/loadErrorView";
import PageTitle from "@/components/pageTitle";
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
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdownMenu";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { TruncatedLabel } from "@/components/ui/truncatedLabel";
import { PIN_SHADOW_RIGHT } from "@/components/table/columnPinning";
import { LogTimeCell } from "@/app/workspace/logs/views/columns";
import { useToast } from "@/hooks/use-toast";
import { useDebouncedValue } from "@/hooks/useDebounce";
import {
	getErrorMessage,
	useDeleteEvalRunMutation,
	useGetAllEvalDatasetsQuery,
	useGetEvalRunsQuery,
	useRerunEvalRunMutation,
} from "@/lib/store";
import { getLocale } from "@/lib/i18n";
import type { Run, RunStatus } from "@/lib/types/evalRuns";
import { showLoadError } from "@/lib/utils/loadError";
import { Columns2, Download, FlaskConical, MoreHorizontal, Plus, RotateCw, Search, Trash2 } from "lucide-react";
import { parseAsStringLiteral, useQueryState } from "nuqs";
import { useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { RunsPagination } from "./runsPagination";
import { NewRunSheet } from "./newRunSheet";
import { RunStatusLabel } from "./runStatus";
import {
	canRerunFailed,
	compareSelectionStatus,
	formatDuration,
	isRunActive,
	MAX_COMPARED_RUNS,
	runDurationMs,
	runExportUrl,
	runPassRate,
	runProgress,
	runTrend,
	type RunTrendSlot,
	stableSlots,
	toggleSelectedRun,
} from "./runUtils";
import { RunsTrend, trendColor } from "./runsTrend";

const PAGE_SIZE = 25;
// How many evaluators get their own column and their own line on the trend chart.
const MAX_EVALUATOR_COLUMNS = 4;
const ANY_STATUS = "__any__";
// Fixed column widths in pixels, so a refetch, a filter or a run's progress never moves a column.
// A wider table shares the spare room between them in these proportions.
const COLUMN_WIDTHS = {
	select: 48,
	run: 224,
	target: 224,
	dataset: 176,
	status: 160,
	passed: 144,
	evaluator: 192,
	started: 144,
	duration: 96,
	actions: 56,
};
const STATUSES: RunStatus[] = ["running", "completed", "failed", "stopped", "queued"];

interface RunsListProps {
	canCreate: boolean;
	canUpdate: boolean;
	canDelete: boolean;
	onOpen: (id: string) => void;
	onCompare: (ids: string[]) => void;
}

// targetText names what a run tests, in a few words.
export function targetText(run: Run, promptNames?: Map<string, string>): string {
	const target = run.target;
	switch (run.target_type) {
		case "prompt":
			return `${promptNames?.get(target.prompt_id ?? "") ?? target.model ?? ""} v${target.prompt_version ?? ""}`;
		case "model":
			return `${target.provider ?? ""} / ${target.model ?? ""}`;
		case "http":
			return `${target.http?.method ?? ""} ${target.http?.url ?? ""}`;
		default:
			return "";
	}
}

// RunsList is the table of test runs: status with progress, rows passed, and a
// selection to compare runs with.
export function RunsList({ canCreate, canUpdate, canDelete, onOpen, onCompare }: RunsListProps) {
	const { t } = useTranslation("config");
	const { t: tCommon } = useTranslation("common");
	const { toast } = useToast();
	const [search, setSearch] = useState("");
	// The status filter lives in the URL, so a refresh or a shared link keeps it.
	const [statusFilter, setStatusFilter] = useQueryState("status", parseAsStringLiteral(STATUSES));
	const status = statusFilter ?? ANY_STATUS;
	const [offset, setOffset] = useState(0);
	const [selected, setSelected] = useState<Pick<Run, "id" | "dataset_id">[]>([]);
	const [formOpen, setFormOpen] = useState(false);
	const [toDelete, setToDelete] = useState<Run | null>(null);
	const debouncedSearch = useDebouncedValue(search, 300);

	const params = { limit: PAGE_SIZE, offset, search: debouncedSearch || undefined, status: statusFilter ?? undefined };
	const { data, currentData, error, refetch } = useGetEvalRunsQuery(params);
	const runs = useMemo(() => data?.runs ?? [], [data]);
	// The list keeps itself fresh while a run on it is still going.
	const active = runs.some((run) => isRunActive(run.status));
	useGetEvalRunsQuery(params, { pollingInterval: active ? 2000 : 0, skip: !active });
	const { data: datasetsData } = useGetAllEvalDatasetsQuery();
	const datasetNames = useMemo(() => new Map((datasetsData ?? []).map((dataset) => [dataset.id, dataset.name])), [datasetsData]);
	const [deleteRun] = useDeleteEvalRunMutation();
	const [rerunRun] = useRerunEvalRunMutation();
	const total = data?.total ?? 0;
	const trend = useMemo(() => runTrend(runs, MAX_EVALUATOR_COLUMNS), [runs]);
	// What the list has shown so far stays laid out, so an empty or narrow search moves nothing.
	const slotsRef = useRef<RunTrendSlot[]>([]);
	slotsRef.current = stableSlots(slotsRef.current, trend.series, MAX_EVALUATOR_COLUMNS);
	const slots = slotsRef.current;
	const chartShownRef = useRef(false);
	chartShownRef.current ||= trend.points.length >= 2;
	const filtered = Boolean(debouncedSearch) || status !== ANY_STATUS;
	const selectedIds = useMemo(() => new Set(selected.map((item) => item.id)), [selected]);
	const compareStatus = compareSelectionStatus(selected);
	const compareReason = compareStatus === "differentDatasets" ? t("evals.runs.list.compareDifferentDatasets") : undefined;
	const now = Date.now();

	const attempt = async (action: () => Promise<unknown>, done: string) => {
		try {
			await action();
			toast({ title: done });
		} catch (error) {
			toast({ title: tCommon("error"), description: getErrorMessage(error), variant: "destructive" });
		}
	};

	const sheet = <NewRunSheet open={formOpen} onOpenChange={setFormOpen} onCreated={(run) => onOpen(run.id)} />;

	// Until the first answer there is no telling the table from the empty state, so neither is shown.
	if (showLoadError(error, data)) {
		return <LoadErrorView entity={t("evals.runs.list.title")} error={error} onRetry={() => void refetch()} testId="runs-load-error" />;
	}
	if (!data) {
		return <FullPageLoader />;
	}

	if (total === 0 && !filtered) {
		return (
			<div className="flex min-h-[80vh] w-full flex-col items-center justify-center gap-4 py-16 text-center" data-testid="runs-empty-state">
				<PageTitle title={t("evals.runs.list.title")} />
				<FlaskConical className="text-muted-foreground h-[5.5rem] w-[5.5rem]" strokeWidth={1} />
				<h1 className="text-muted-foreground text-xl font-medium">{t("evals.runs.list.emptyTitle")}</h1>
				<p className="text-muted-foreground mx-auto max-w-[600px] text-sm">{t("evals.runs.list.emptyDescription")}</p>
				{canCreate && (
					<Button onClick={() => setFormOpen(true)} data-testid="runs-empty-create-btn">
						<Plus className="h-4 w-4" />
						{t("evals.runs.list.newRun")}
					</Button>
				)}
				{sheet}
			</div>
		);
	}

	return (
		<div className="no-padding-parent no-border-parent bg-background h-[calc(var(--app-content-viewport)_-_var(--app-bottom-padding))] w-full">
			<div className="bg-card flex h-full w-full flex-col gap-3 overflow-hidden rounded-sm border p-4">
				<PageTitle title={t("evals.runs.list.title")}>{t("evals.runs.list.description")}</PageTitle>
				{sheet}

				<div className="flex flex-wrap items-center gap-2">
					<div className="relative">
						<Search className="text-muted-foreground absolute top-1/2 left-2.5 h-4 w-4 -translate-y-1/2" />
						<Input
							className="h-8 w-64 pl-8"
							value={search}
							placeholder={t("evals.runs.list.searchPlaceholder")}
							aria-label={t("evals.runs.list.searchPlaceholder")}
							onChange={(event) => {
								setSearch(event.target.value);
								setOffset(0);
							}}
							data-testid="runs-search-input"
						/>
					</div>
					<Select
						value={status}
						onValueChange={(value) => {
							void setStatusFilter(STATUSES.find((item) => item === value) ?? null);
							setOffset(0);
						}}
					>
						<SelectTrigger size="sm" className="w-40" aria-label={t("evals.runs.list.columns.status")} data-testid="runs-status-filter">
							<SelectValue />
						</SelectTrigger>
						<SelectContent>
							<SelectItem value={ANY_STATUS}>{t("evals.runs.list.anyStatus")}</SelectItem>
							{STATUSES.map((item) => (
								<SelectItem key={item} value={item}>
									{t(`evals.runs.status.${item}`)}
								</SelectItem>
							))}
						</SelectContent>
					</Select>
					<span className="grow" />
					{selected.length > 0 && (
						<span className="text-muted-foreground text-sm" data-testid="runs-selected-count">
							{t("evals.runs.list.selected", { count: selected.length })}
						</span>
					)}
					{/* A disabled button takes no focus, so its wrapper carries the focus and the reason. */}
					{compareReason ? (
						<Tooltip>
							<TooltipTrigger asChild>
								<span
									className="focus-visible:ring-ring inline-flex rounded-md focus-visible:ring-2 focus-visible:outline-none"
									tabIndex={0}
									aria-label={compareReason}
									title={compareReason}
									data-testid="runs-compare-disabled-reason"
								>
									<Button variant="outline" size="sm" disabled data-testid="runs-compare-btn">
										<Columns2 className="h-4 w-4" />
										{t("evals.runs.list.compare")}
									</Button>
								</span>
							</TooltipTrigger>
							<TooltipContent>{compareReason}</TooltipContent>
						</Tooltip>
					) : (
						<Button
							variant="outline"
							size="sm"
							disabled={compareStatus !== "ready"}
							onClick={() => onCompare(selected.map((item) => item.id))}
							data-testid="runs-compare-btn"
						>
							<Columns2 className="h-4 w-4" />
							{t("evals.runs.list.compare")}
						</Button>
					)}
					{canCreate && (
						<Button size="sm" onClick={() => setFormOpen(true)} data-testid="runs-create-btn">
							<Plus className="h-4 w-4" />
							{t("evals.runs.list.newRun")}
						</Button>
					)}
				</div>

				{chartShownRef.current && <RunsTrend points={trend.points} series={slots} />}

				<div className="min-h-0 grow overflow-hidden rounded-sm border">
					<Table
						data-testid="runs-table"
						// The scroller fills the box, so the sideways scrollbar sits at its foot, not under the last row.
						containerClassName="h-full overflow-auto"
						className="table-fixed"
						style={{
							minWidth: Object.values(COLUMN_WIDTHS).reduce((sum, width) => sum + width, COLUMN_WIDTHS.evaluator * (slots.length - 1)),
						}}
					>
						<TableHeader>
							<TableRow>
								<TableHead style={{ width: COLUMN_WIDTHS.select }} />
								<TableHead style={{ width: COLUMN_WIDTHS.run }}>{t("evals.runs.list.columns.run")}</TableHead>
								<TableHead style={{ width: COLUMN_WIDTHS.target }}>{t("evals.runs.list.columns.target")}</TableHead>
								<TableHead style={{ width: COLUMN_WIDTHS.dataset }}>{t("evals.runs.list.columns.dataset")}</TableHead>
								<TableHead style={{ width: COLUMN_WIDTHS.status }}>{t("evals.runs.list.columns.status")}</TableHead>
								<TableHead style={{ width: COLUMN_WIDTHS.passed }}>{t("evals.runs.list.columns.passed")}</TableHead>
								{slots.map((series, index) => (
									<TableHead
										key={series.id}
										style={{ width: COLUMN_WIDTHS.evaluator }}
										data-testid={`runs-evaluator-column-${series.name}`}
									>
										<span className="flex items-center gap-1.5">
											<span className="h-2 w-2 shrink-0 rounded-full" style={{ background: trendColor(index + 1) }} />
											<TruncatedLabel tooltipSide="top">{series.name}</TruncatedLabel>
											<span className="text-muted-foreground shrink-0 text-xs font-normal tabular-nums">
												{series.average === undefined ? "–" : `${Math.round(series.average)}%`} {t("evals.runs.compare.avg")}
											</span>
										</span>
									</TableHead>
								))}
								<TableHead style={{ width: COLUMN_WIDTHS.started }}>{t("evals.runs.list.columns.started")}</TableHead>
								<TableHead style={{ width: COLUMN_WIDTHS.duration }}>{t("evals.runs.list.columns.duration")}</TableHead>
								<TableHead className={`bg-muted sticky right-0 z-10 ${PIN_SHADOW_RIGHT}`} style={{ width: COLUMN_WIDTHS.actions }} />
							</TableRow>
						</TableHeader>
						<TableBody className={currentData ? undefined : "opacity-60"}>
							{runs.length === 0 && (
								<TableRow>
									<TableCell colSpan={9 + slots.length} className="text-muted-foreground h-24 text-center">
										{t("evals.runs.list.noResults")}
									</TableCell>
								</TableRow>
							)}
							{runs.map((run) => {
								const progress = runProgress(run);
								const passRate = runPassRate(run);
								return (
									<TableRow
										key={run.id}
										className="group h-11 cursor-pointer text-xs [&>td]:py-1.5"
										onClick={() => onOpen(run.id)}
										data-state={selectedIds.has(run.id) ? "selected" : undefined}
										data-testid={`run-row-${run.name}`}
									>
										{/* Picking a run or using its menu must not open it. */}
										<TableCell onClick={(event) => event.stopPropagation()}>
											<Checkbox
												checked={selectedIds.has(run.id)}
												disabled={!selectedIds.has(run.id) && selected.length >= MAX_COMPARED_RUNS}
												onCheckedChange={() =>
													setSelected((current) =>
														toggleSelectedRun(current, { id: run.id, dataset_id: run.dataset_id }, MAX_COMPARED_RUNS),
													)
												}
												aria-label={t("evals.runs.list.selectRun", { name: run.name })}
												data-testid={`run-select-${run.name}`}
											/>
										</TableCell>
										<TableCell>
											{/* No handler of its own: it is the keyboard's way in, and its click reaches the row. */}
											<button
												type="button"
												className="focus-visible:ring-ring flex max-w-full cursor-pointer flex-col rounded-sm text-left leading-tight focus-visible:ring-2 focus-visible:outline-none"
												data-testid={`run-link-${run.name}`}
											>
												<span className="max-w-full truncate font-medium" title={run.name}>
													{run.name}
												</span>
												<span className="text-muted-foreground text-[10.5px]">
													{t("evals.runs.list.evaluators", { count: run.evaluators.length })}
												</span>
											</button>
										</TableCell>
										<TableCell className="truncate">
											<Badge variant="outline" className="mr-1.5 rounded-sm">
												{t(`evals.runs.targets.${run.target_type}`)}
											</Badge>
											<span title={targetText(run)}>{targetText(run)}</span>
										</TableCell>
										<TableCell className="truncate" title={datasetNames.get(run.dataset_id) ?? run.dataset_id}>
											{datasetNames.get(run.dataset_id) ?? run.dataset_id}{" "}
											<span className="text-muted-foreground">v{run.dataset_version}</span>
										</TableCell>
										<TableCell>
											<div className="flex flex-col leading-tight">
												<RunStatusLabel status={run.status} />
												{isRunActive(run.status) && (
													<span className="flex items-center gap-1.5">
														<span
															role="progressbar"
															aria-valuenow={progress.percent}
															aria-valuemin={0}
															aria-valuemax={100}
															className="bg-muted h-1 w-24 rounded-full"
														>
															<span className="block h-1 rounded-full bg-blue-600" style={{ width: `${progress.percent}%` }} />
														</span>
														<span className="text-muted-foreground text-[10.5px] tabular-nums">
															{t("evals.runs.list.progress", { done: progress.done, total: progress.total })}
														</span>
													</span>
												)}
												{run.error && (
													<span className="text-muted-foreground truncate text-[10.5px]" title={run.error}>
														{run.error}
													</span>
												)}
											</div>
										</TableCell>
										<TableCell className="truncate tabular-nums">
											{passRate === null ? (
												<span className="text-muted-foreground">{t("evals.runs.list.notScored")}</span>
											) : (
												<>
													{passRate}%{" "}
													<span className="text-muted-foreground">
														{t("evals.runs.list.passedOf", { passed: run.passed, total: run.counts.completed ?? 0 })}
													</span>
												</>
											)}
										</TableCell>
										{slots.map((series, index) => {
											const scored = run.summary?.evaluators.find((item) => item.evaluator_id === series.id && item.scored > 0);
											return (
												<TableCell key={series.id} className="whitespace-nowrap tabular-nums">
													{scored ? (
														<>
															{Math.round(scored.pass_rate)}%
															{scored.mean !== undefined && (
																<span className="text-muted-foreground"> · {Math.round(scored.mean * 100) / 100}</span>
															)}
															<div className="bg-muted mt-1 h-0.5 w-20 rounded-full" aria-hidden>
																<div
																	className="h-0.5 rounded-full"
																	style={{ width: `${Math.max(0, Math.min(100, scored.pass_rate))}%`, background: trendColor(index + 1) }}
																/>
															</div>
														</>
													) : (
														<span className="text-muted-foreground">–</span>
													)}
												</TableCell>
											);
										})}
										<TableCell className="whitespace-nowrap">
											<LogTimeCell timestamp={run.created_at} testId={`run-started-${run.name}`} opensDetails={false} />
										</TableCell>
										<TableCell className="text-muted-foreground tabular-nums">
											{formatDuration(runDurationMs(run, now), getLocale())}
										</TableCell>
										<TableCell
											// Pinned, so the row's menu stays in view while the table scrolls sideways.
											className={`group-hover:bg-muted group-data-[state=selected]:bg-muted dark:bg-card dark:group-hover:bg-muted dark:group-data-[state=selected]:bg-muted sticky right-0 z-10 bg-white ${PIN_SHADOW_RIGHT}`}
											onClick={(event) => event.stopPropagation()}
										>
											<DropdownMenu>
												<DropdownMenuTrigger asChild>
													<Button
														variant="ghost"
														size="icon"
														className="size-7.5"
														aria-label={t("evals.runs.list.actionsFor", { name: run.name })}
														data-testid={`run-actions-${run.name}`}
													>
														<MoreHorizontal className="h-4 w-4" />
													</Button>
												</DropdownMenuTrigger>
												<DropdownMenuContent align="end">
													{canUpdate && canRerunFailed(run) && (
														<DropdownMenuItem
															onClick={() =>
																void attempt(() => rerunRun({ id: run.id, scope: "failed" }).unwrap(), t("evals.runs.report.rerunStarted"))
															}
															data-testid={`run-rerun-failed-${run.name}`}
														>
															<RotateCw className="h-4 w-4" />
															{t("evals.runs.report.rerunFailed")}
														</DropdownMenuItem>
													)}
													<DropdownMenuItem asChild>
														<a href={runExportUrl(run.id)} download data-testid={`run-export-${run.name}`}>
															<Download className="h-4 w-4" />
															{t("evals.runs.report.exportCsv")}
														</a>
													</DropdownMenuItem>
													{canDelete && !isRunActive(run.status) && (
														<DropdownMenuItem variant="destructive" onClick={() => setToDelete(run)} data-testid={`run-delete-${run.name}`}>
															<Trash2 className="h-4 w-4" />
															{tCommon("delete")}
														</DropdownMenuItem>
													)}
												</DropdownMenuContent>
											</DropdownMenu>
										</TableCell>
									</TableRow>
								);
							})}
						</TableBody>
					</Table>
				</div>

				<RunsPagination offset={offset} limit={PAGE_SIZE} total={total} onOffsetChange={setOffset} testId="runs" />

				<AlertDialog open={toDelete !== null} onOpenChange={(open) => !open && setToDelete(null)}>
					<AlertDialogContent>
						<AlertDialogHeader>
							<AlertDialogTitle>{t("evals.datasets.list.deleteTitle", { name: toDelete?.name ?? "" })}</AlertDialogTitle>
							<AlertDialogDescription>{t("evals.runs.list.deleteDescription")}</AlertDialogDescription>
						</AlertDialogHeader>
						<AlertDialogFooter>
							<AlertDialogCancel>{tCommon("cancel")}</AlertDialogCancel>
							<AlertDialogAction
								onClick={() => {
									const run = toDelete;
									setToDelete(null);
									if (run) {
										setSelected((current) => current.filter((item) => item.id !== run.id));
										void attempt(() => deleteRun(run.id).unwrap(), t("evals.datasets.list.deleted", { name: run.name }));
									}
								}}
								data-testid="run-delete-confirm-btn"
							>
								{tCommon("delete")}
							</AlertDialogAction>
						</AlertDialogFooter>
					</AlertDialogContent>
				</AlertDialog>
			</div>
		</div>
	);
}