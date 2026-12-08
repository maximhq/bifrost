import { RatioBar } from "@/app/workspace/logs/views/metricStrip";
import { MetricSegment, MetricStripCard, MetricUnit } from "@/components/metricStrip";
import { PageTagBadge } from "@/components/pageTitle";
import { Badge } from "@/components/ui/badge";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { getLocale } from "@/lib/i18n";
import { dateFnsLocale } from "@/lib/i18n/dateLocale";
import { useGetEvalDatasetQuery, useGetPromptQuery } from "@/lib/store";
import type { Run, RunEvaluator, RunEvaluatorSummary } from "@/lib/types/evalRuns";
import { cn } from "@/lib/utils";
import { Link } from "@tanstack/react-router";
import { format, formatDistanceToNow } from "date-fns";
import { Clock, Database } from "lucide-react";
import type { ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { targetText } from "./runsList";
import {
	entriesFooter,
	perRowMs,
	formatDuration,
	formatFigure,
	formatMoney,
	formatPercent,
	passRateText,
	runDurationMs,
	runPassRate,
	runProgress,
	scoredOutOf,
} from "./runUtils";

// RunMeta is the line under the title: what was tested, on which data, and when.
export function RunMeta({ run }: { run: Run }) {
	const { t } = useTranslation("config");
	const { data: datasetData } = useGetEvalDatasetQuery(run.dataset_id);
	const { data: promptData } = useGetPromptQuery(run.target.prompt_id ?? "", {
		skip: run.target_type !== "prompt" || !run.target.prompt_id,
	});
	const promptNames = promptData ? new Map([[promptData.prompt.id, promptData.prompt.name]]) : undefined;
	const target = targetText(run, promptNames);
	// A queued run has not started: its creation time is not shown as its start.
	const started = run.started_at;
	const duration = runDurationMs(run, Date.now());
	return (
		<div className="text-muted-foreground flex min-w-0 flex-wrap items-center gap-x-4 gap-y-1 text-sm" data-testid="run-meta">
			<MetaItem title={t("evals.runs.list.columns.target")}>
				<Badge variant="outline" className="rounded-sm font-normal">
					{t(`evals.runs.targets.${run.target_type}`)}
				</Badge>
				{target && <span className="text-foreground truncate font-mono text-xs">{target}</span>}
			</MetaItem>
			<MetaItem icon={<Database />} title={t("evals.runs.list.columns.dataset")}>
				<Link
					to="/workspace/evals/datasets"
					search={{ id: run.dataset_id, version: run.dataset_version }}
					className="text-foreground truncate hover:underline"
					data-testid="run-meta-dataset"
				>
					{datasetData?.dataset.name ?? run.dataset_id}
				</Link>
				<span className="font-mono text-xs">v{run.dataset_version}</span>
			</MetaItem>
			{started && (
				<MetaItem icon={<Clock />} title={t("evals.runs.list.columns.started")}>
					<span title={format(new Date(started), "PPpp", { locale: dateFnsLocale(getLocale()) })}>
						{formatDistanceToNow(new Date(started), { addSuffix: true, locale: dateFnsLocale(getLocale()) })}
					</span>
					{duration !== null && <span className="font-mono text-xs">· {formatDuration(duration, getLocale())}</span>}
				</MetaItem>
			)}
		</div>
	);
}

function MetaItem({ icon, title, children }: { icon?: ReactNode; title: string; children: ReactNode }) {
	return (
		<span className="flex min-w-0 items-center gap-1.5 [&>svg]:size-3.5 [&>svg]:shrink-0" title={title}>
			{icon}
			{children}
		</span>
	);
}

// RunMetrics is the run's headline figures on the app's shared metric strip.
export function RunMetrics({ run }: { run: Run }) {
	const { t } = useTranslation("config");
	const number = (value: number) => value.toLocaleString(getLocale());
	const summary = run.summary;
	const passRate = runPassRate(run);
	const completed = run.counts.completed ?? 0;
	const progress = runProgress(run);
	const totalCost = summary ? summary.totals.target_cost + summary.totals.evaluator_cost : 0;
	const totalTokens = summary ? summary.totals.target_tokens + summary.totals.evaluator_tokens : 0;
	const pending = summary?.evaluators.reduce((sum, evaluator) => sum + evaluator.pending, 0) ?? 0;
	const footer = entriesFooter(run, pending);
	// A dataset target scores outputs already stored on the rows, so there is no call to time or bill.
	const storedOutputs = run.target_type === "dataset";
	const duration = runDurationMs(run, Date.now());
	const perRow = perRowMs(run, duration);

	return (
		<MetricStripCard className="grid-cols-2 lg:grid-cols-5" testId="run-metrics">
			<MetricSegment
				title={t("evals.runs.report.passRate")}
				state={passRate === null ? "pending" : "ready"}
				footer={
					<>
						<RatioBar
							percent={passRate ?? 0}
							tooltip={t("evals.runs.list.passedOf", { passed: number(run.passed), total: number(completed) })}
						/>
						<span className="text-muted-foreground truncate text-xs">
							{t("evals.runs.report.rowsPassed", { passed: number(run.passed), total: number(completed) })}
						</span>
					</>
				}
				testId="run-card-pass-rate"
			>
				{passRateText(passRate, getLocale())}
			</MetricSegment>
			<MetricSegment
				title={t("evals.runs.report.entries")}
				footer={
					footer.kind === "failed" ? (
						<span className="text-destructive truncate text-xs">{t("evals.runs.report.failedToRun", { count: footer.count })}</span>
					) : footer.kind === "progress" ? (
						<span className="text-muted-foreground truncate text-xs">
							{t("evals.runs.list.progress", { done: number(progress.done), total: number(progress.total) })}
						</span>
					) : footer.kind === "unfinished" ? (
						<span className="text-muted-foreground truncate text-xs">
							{t("evals.runs.report.unfinishedCount", { count: footer.count })}
						</span>
					) : footer.kind === "pending" ? (
						<span className="truncate text-xs text-amber-700 dark:text-amber-400">
							{t("evals.runs.report.pendingCount", { count: footer.count })}
						</span>
					) : footer.kind === "empty" ? null : (
						<span className="text-muted-foreground truncate text-xs">{t("evals.runs.report.allRan")}</span>
					)
				}
				testId="run-card-entries"
			>
				{number(completed)}
				<MetricUnit> / {number(run.total)}</MetricUnit>
			</MetricSegment>
			{storedOutputs ? (
				<MetricSegment
					title={t("evals.runs.list.columns.duration")}
					state={duration === null ? "pending" : "ready"}
					footer={
						perRow !== null ? (
							<span className="text-muted-foreground truncate text-xs">
								{t("evals.runs.report.perRow", { duration: formatDuration(perRow, getLocale()) })}
							</span>
						) : null
					}
					testId="run-card-duration"
				>
					{formatDuration(duration, getLocale())}
				</MetricSegment>
			) : (
				<MetricSegment
					title={t("evals.runs.report.latencyP50")}
					state={summary?.latency ? "ready" : "pending"}
					footer={
						summary?.latency ? (
							<span className="text-muted-foreground truncate font-mono text-xs">
								p90 {formatDuration(summary.latency.p90, getLocale())} · p99 {formatDuration(summary.latency.p99, getLocale())}
							</span>
						) : null
					}
					testId="run-card-latency"
				>
					{summary?.latency ? formatDuration(summary.latency.p50, getLocale()) : ""}
				</MetricSegment>
			)}
			<MetricSegment
				title={t("evals.runs.report.cost")}
				state={summary ? "ready" : "pending"}
				footer={
					summary ? (
						<span className="text-muted-foreground truncate text-xs">
							{storedOutputs
								? t("evals.runs.report.evaluatorsOnly")
								: t("evals.runs.report.costSplit", {
										target: formatMoney(summary.totals.target_cost, getLocale()),
										evaluators: formatMoney(summary.totals.evaluator_cost, getLocale()),
									})}
						</span>
					) : null
				}
				testId="run-card-cost"
			>
				{formatMoney(totalCost, getLocale())}
			</MetricSegment>
			<MetricSegment
				title={t("evals.runs.report.tokensLabel")}
				state={summary ? "ready" : "pending"}
				footer={
					summary ? (
						<span className="text-muted-foreground truncate text-xs">
							{storedOutputs
								? t("evals.runs.report.evaluatorsOnly")
								: t("evals.runs.report.costSplit", {
										target: number(summary.totals.target_tokens),
										evaluators: number(summary.totals.evaluator_tokens),
									})}
						</span>
					) : null
				}
				testId="run-card-tokens"
			>
				{number(totalTokens)}
			</MetricSegment>
		</MetricStripCard>
	);
}

// EvaluatorBreakdown lists each evaluator's pass rate, score spread and run verdict.
export function EvaluatorBreakdown({ run }: { run: Run }) {
	const { t } = useTranslation("config");
	const summaryOf = (evaluator: RunEvaluator): RunEvaluatorSummary | undefined =>
		run.summary?.evaluators.find((item) => item.evaluator_id === evaluator.id);
	return (
		<section className="flex shrink-0 flex-col gap-2">
			<SectionHeading title={t("evals.runs.form.evaluators")} count={run.evaluators.length} />
			<div className="overflow-x-auto rounded-sm border">
				<Table data-testid="run-evaluators-table">
					<TableHeader>
						<TableRow className="bg-muted/30 hover:bg-muted/30">
							<TableHead>{t("evals.runs.report.evaluator")}</TableHead>
							<TableHead className="w-56">{t("evals.runs.report.passRate")}</TableHead>
							<TableHead className="w-24 text-right">{t("evals.runs.report.mean")}</TableHead>
							<TableHead className="w-24 text-right">{t("evals.runs.report.median")}</TableHead>
							<TableHead className="w-32 text-right">{t("evals.runs.report.range")}</TableHead>
							<TableHead className="w-40">{t("evals.runs.report.scored")}</TableHead>
							<TableHead className="w-28">{t("evals.runs.report.runVerdict")}</TableHead>
						</TableRow>
					</TableHeader>
					<TableBody>
						{run.evaluators.map((evaluator) => {
							const item = summaryOf(evaluator);
							const notScored = [
								item?.errors ? t("evals.runs.report.errorsCount", { count: item.errors }) : "",
								item?.na ? t("evals.runs.report.naCount", { count: item.na }) : "",
								item?.pending ? t("evals.runs.report.pendingCount", { count: item.pending }) : "",
							].filter(Boolean);
							const scored = item && item.scored > 0;
							return (
								<TableRow key={evaluator.id} data-testid={`run-evaluator-row-${evaluator.name}`}>
									<TableCell>
										<span className="flex min-w-0 items-center gap-2">
											<span className="truncate font-medium">{evaluator.name}</span>
											<Badge variant="outline" className="rounded-sm font-normal">
												{t(`evals.types.${evaluator.type}`)}
											</Badge>
											<span className="text-muted-foreground font-mono text-xs">v{evaluator.version}</span>
										</span>
									</TableCell>
									<TableCell data-testid={`run-evaluator-pass-rate-${evaluator.name}`}>
										{scored ? (
											<span className="flex items-center gap-3">
												<PassBar percent={item.pass_rate} />
												<span className="w-10 text-right font-mono">{formatPercent(item.pass_rate, getLocale())}</span>
											</span>
										) : (
											<span className="text-muted-foreground">–</span>
										)}
									</TableCell>
									<TableCell className="text-right font-mono" data-testid={`run-evaluator-mean-${evaluator.name}`}>
										{item?.mean !== undefined ? formatFigure(item.mean, getLocale()) : "–"}
									</TableCell>
									<TableCell className="text-right font-mono" data-testid={`run-evaluator-median-${evaluator.name}`}>
										{item?.median !== undefined ? formatFigure(item.median, getLocale()) : "–"}
									</TableCell>
									<TableCell className="text-muted-foreground text-right font-mono" data-testid={`run-evaluator-range-${evaluator.name}`}>
										{item?.min !== undefined && item?.max !== undefined
											? `${formatFigure(item.min, getLocale())} – ${formatFigure(item.max, getLocale())}`
											: "–"}
									</TableCell>
									<TableCell data-testid={`run-evaluator-scored-${evaluator.name}`}>
										<div className="font-mono">
											{item
												? `${scoredOutOf(item).scored.toLocaleString(getLocale())} / ${scoredOutOf(item).outOf.toLocaleString(getLocale())}`
												: "–"}
										</div>
										{notScored.length > 0 && <div className="text-muted-foreground text-xs">{notScored.join(" · ")}</div>}
									</TableCell>
									<TableCell data-testid={`run-evaluator-verdict-${evaluator.name}`}>
										{item?.run_pass === undefined ? (
											<span className="text-muted-foreground">–</span>
										) : (
											<PageTagBadge
												tag={{
													label: item.run_pass ? t("evals.runs.report.verdictPass") : t("evals.runs.report.verdictFail"),
													tone: item.run_pass ? "success" : "danger",
												}}
											/>
										)}
									</TableCell>
								</TableRow>
							);
						})}
					</TableBody>
				</Table>
			</div>
		</section>
	);
}

// PassBar is a pass rate as a filled track, coloured by how close it is to all passing.
export function PassBar({ percent, className }: { percent: number; className?: string }) {
	const fill = percent >= 80 ? "bg-chart-success" : percent >= 50 ? "bg-chart-warning" : "bg-chart-error";
	return (
		<div className={cn("bg-muted h-1.5 w-full min-w-16 grow overflow-hidden rounded-full", className)} aria-hidden>
			<div className={cn("h-full rounded-full", fill)} style={{ width: `${Math.min(100, Math.max(0, percent))}%` }} />
		</div>
	);
}

export function SectionHeading({ title, count, children }: { title: string; count?: number; children?: ReactNode }) {
	return (
		<div className="flex flex-wrap items-center gap-2">
			<h2 className="text-sm font-medium">{title}</h2>
			{count !== undefined && <span className="text-muted-foreground font-mono text-xs">{count.toLocaleString(getLocale())}</span>}
			{children}
		</div>
	);
}