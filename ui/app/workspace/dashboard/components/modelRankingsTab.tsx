import { StartTruncatedLabel } from "@/components/ui/truncatedLabel";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Skeleton } from "@/components/ui/skeleton";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tooltip as HoverTooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import ProviderIcons, { type ProviderIconType, RenderProviderIcon } from "@/lib/constants/icons";
import { getProviderLabel } from "@/lib/constants/logs";
import type { ModelGroupBy, ModelHistogramResponse, ModelRankingEntry, ModelRankingsResponse } from "@/lib/types/logs";
import { COMPACT_NUMBER_FORMAT, formatCompactNumber as formatNumber } from "@/lib/utils/numbers";
import NumberFlow from "@number-flow/react";
import { memo, type ReactNode, useCallback, useMemo, useState } from "react";
import { Bar, BarChart, CartesianGrid, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import {
	displayModelLabel,
	formatBucketRange,
	formatFullTimestamp,
	formatTimestamp,
	formatTokensPerSecond,
	getModelColor,
	OTHER_SERIES_COLOR,
	OTHER_SERIES_KEY,
	pickTopSeries,
	TOP_SERIES_LIMIT,
} from "../utils/chartUtils";
import { CappedBarStack } from "./charts/barShape";
import { ChartCard } from "./charts/chartCard";
import { ChartErrorBoundary } from "./charts/chartErrorBoundary";
import { formatCost, SortableHeader, TrendBadge } from "./rankingsShared";
import { useTranslation } from "react-i18next";
import { getLocale } from "@/lib/i18n";
import { NoChartData } from "./charts/noChartData";

type SortField = "total_requests" | "success_rate" | "total_tokens" | "total_cost" | "avg_latency" | "throughput";
type SortOrder = "asc" | "desc";

interface ModelRankingsTabProps {
	rankingsData: ModelRankingsResponse | null;
	loading: boolean;
	modelData: ModelHistogramResponse | null;
	loadingModels: boolean;
	startTime: number;
	endTime: number;
	groupBy: ModelGroupBy;
	onGroupByChange: (groupBy: ModelGroupBy) => void;
}

const MAX_STACKED_PROVIDER_ICONS = 4;
const STACK_ICON_PX = 16;
const STACK_STEP_PX = 12;
const STACK_OVERFLOW_PX = 24;

// Width of the provider stack column: the widest row's icons, plus the +N label when any row overflows.
function providerStackWidth(rankings: ModelRankingEntry[]): number {
	const most = Math.max(1, ...rankings.map((r) => r.providers?.length ?? 1));
	const slots = Math.min(MAX_STACKED_PROVIDER_ICONS, most);
	return STACK_ICON_PX + (slots - 1) * STACK_STEP_PX + (most > MAX_STACKED_PROVIDER_ICONS ? STACK_OVERFLOW_PX : 0);
}

function ModelGroupByToggle({ groupBy, onChange }: { groupBy: ModelGroupBy; onChange: (groupBy: ModelGroupBy) => void }) {
	const { t } = useTranslation("observability");
	const options: { value: ModelGroupBy; label: string }[] = [
		{ value: "model_provider", label: t("dashboard.rankings.groupByModelProvider") },
		{ value: "model", label: t("dashboard.rankings.groupByModel") },
	];
	return (
		<div
			className="flex items-center gap-1"
			role="group"
			aria-label={t("dashboard.rankings.groupBy")}
			data-testid="dashboard-model-group-by"
		>
			<span className="text-muted-foreground pr-1 text-xs">{t("dashboard.rankings.groupBy")}</span>
			{options.map((option) => (
				<Button
					key={option.value}
					variant={groupBy === option.value ? "secondary" : "ghost"}
					size="sm"
					className="h-7 px-2 text-xs"
					onClick={() => onChange(option.value)}
					aria-pressed={groupBy === option.value}
					data-testid={`dashboard-model-group-by-${option.value}`}
				>
					{option.label}
				</Button>
			))}
		</div>
	);
}

// compact renders a provider without an icon as a fixed-size initial, so it fits a stack slot.
function ProviderBadge({ provider, compact = false }: { provider: string; compact?: boolean }) {
	if (Object.hasOwn(ProviderIcons, provider)) {
		return <RenderProviderIcon provider={provider as ProviderIconType} size="xs" className="h-4 w-4 shrink-0" />;
	}
	if (compact) {
		return (
			<span className="bg-muted text-muted-foreground flex h-4 w-4 shrink-0 items-center justify-center rounded-full text-[9px] font-medium uppercase">
				{provider.charAt(0)}
			</span>
		);
	}
	return <span className="text-muted-foreground shrink-0 text-xs">{provider}</span>;
}

// Overlapping icons for every provider behind a merged row, with the full list on hover.
// width is shared by every row (providerStackWidth), so model names line up.
function ProviderIconStack({ providers, width }: { providers: string[]; width: number }) {
	const { t } = useTranslation("observability");
	const label = t("dashboard.rankings.servedBy", { providers: providers.map(getProviderLabel).join(", ") });
	const shown = providers.slice(0, MAX_STACKED_PROVIDER_ICONS);
	const hidden = providers.length - shown.length;
	return (
		<HoverTooltip>
			<TooltipTrigger asChild>
				<span
					className="flex shrink-0 items-center -space-x-1"
					style={{ width }}
					tabIndex={0}
					aria-label={label}
					data-testid="dashboard-model-rankings-providers"
				>
					{shown.map((provider) => (
						<span key={provider} className="bg-card ring-card flex rounded-full ring-2">
							<ProviderBadge provider={provider} compact />
						</span>
					))}
					{hidden > 0 && (
						<span className="text-muted-foreground shrink-0 pl-2 text-xs tabular-nums" style={{ width: STACK_OVERFLOW_PX }}>
							+{hidden}
						</span>
					)}
				</span>
			</TooltipTrigger>
			<TooltipContent>{label}</TooltipContent>
		</HoverTooltip>
	);
}

function formatLatency(ms: number): string {
	if (ms >= 1000) return `${(ms / 1000).toFixed(2)}s`;
	return `${ms.toFixed(0)}ms`;
}

// Tooltip for the usage share chart
function UsageShareTooltip({ active, payload, models, modelLabels }: any) {
	if (!active || !payload || !payload.length) return null;
	const data = payload[0]?.payload;
	if (!data) return null;

	return (
		<div className="rounded-sm border border-zinc-200 bg-white px-3 py-2 shadow-lg dark:border-zinc-700 dark:bg-zinc-900">
			<div className="mb-1 text-xs text-zinc-500">{data.rangeLabel ?? formatFullTimestamp(data.timestamp)}</div>
			<div className="space-y-1 text-sm">
				{models.map((model: string, idx: number) => {
					const val = data[`model_${idx}`];
					if (!val || val === 0) return null;
					const isOther = model === OTHER_SERIES_KEY;
					const isUnnamed = !isOther && model === "";
					return (
						<div key={model || `__unnamed_${idx}`} className="flex items-center justify-between gap-4">
							<span className="flex items-center gap-1.5">
								<span className="h-2 w-2 rounded-full" style={{ backgroundColor: isOther ? OTHER_SERIES_COLOR : getModelColor(idx) }} />
								<StartTruncatedLabel className={`max-w-[220px] text-zinc-600 dark:text-zinc-400${isUnnamed ? " italic" : ""}`}>
									{displayModelLabel(model, modelLabels)}
								</StartTruncatedLabel>
							</span>
							<span className="font-medium">{val.toLocaleString(getLocale())}</span>
						</div>
					);
				})}
			</div>
		</div>
	);
}

// Top Models usage share stacked area chart + ranked legend
function TopModelsChart({
	modelData,
	loadingModels,
	rankingsData,
	modelLabels,
	startTime,
	endTime,
	controls,
}: {
	modelData: ModelHistogramResponse | null;
	loadingModels: boolean;
	rankingsData: ModelRankingsResponse | null;
	modelLabels: Record<string, string>;
	startTime: number;
	endTime: number;
	controls?: ReactNode;
}) {
	const { t } = useTranslation("observability");
	const locale = getLocale();
	const { chartData, displayModels } = useMemo(() => {
		if (!modelData?.buckets || !modelData.bucket_size_seconds) {
			return { chartData: [], displayModels: [] };
		}

		const allModels = modelData.models || [];
		// Pick top-N by total request count, then sort the chosen labels alphabetically
		// for legend stability. Other goes at the end.
		const top = pickTopSeries(modelData.buckets, allModels, (b, m) => b.by_model?.[m]?.total ?? 0);
		const hasOther = top.length < allModels.length;
		const sortedTop = [...top].sort((a, b) => a.localeCompare(b));
		const models = hasOther ? [...sortedTop, OTHER_SERIES_KEY] : sortedTop;
		const topSet = new Set(sortedTop);

		const processed = modelData.buckets.map((bucket, index) => {
			const item: any = {
				...bucket,
				index,
				formattedTime: formatTimestamp(bucket.timestamp, modelData.bucket_size_seconds),
				rangeLabel: formatBucketRange(modelData.buckets, index, modelData.bucket_size_seconds, {
					windowStart: startTime,
					windowEnd: endTime,
					locale,
				}),
			};
			let otherTotal = 0;
			if (hasOther && bucket.by_model) {
				for (const model of allModels) {
					if (!topSet.has(model)) otherTotal += bucket.by_model[model]?.total ?? 0;
				}
			}
			for (const [modelIdx, model] of models.entries()) {
				item[`model_${modelIdx}`] = model === OTHER_SERIES_KEY ? otherTotal : (bucket.by_model?.[model]?.total ?? 0);
			}
			return item;
		});

		return { chartData: processed, displayModels: models };
	}, [modelData, startTime, endTime, locale]);

	const grandTotal = useMemo(() => {
		if (!modelData?.buckets) return null;
		let sum = 0;
		const models = modelData.models || [];
		for (const b of modelData.buckets) {
			if (!b.by_model) continue;
			for (const m of models) sum += b.by_model[m]?.total ?? 0;
		}
		return sum;
	}, [modelData]);

	// Totals per model for the ranked legend (aggregated across providers). The
	// legend is a key to the chart: the same TOP_SERIES_LIMIT named series in
	// chart-color order, then one explicit "Other" row for everything the chart
	// rolled up. OTHER_SERIES_COLOR is never given to a named model.
	const modelTotals = useMemo(() => {
		if (!rankingsData?.rankings) return [];
		const byModel = new Map<string, number>();
		for (const r of rankingsData.rankings) {
			byModel.set(r.model, (byModel.get(r.model) || 0) + r.total_requests);
		}
		const totalRequests = [...byModel.values()].reduce((sum, v) => sum + v, 0);
		const pct = (total: number) => (totalRequests > 0 ? (total / totalRequests) * 100 : 0);
		const ranked = [...byModel.entries()].sort((a, b) => b[1] - a[1]);
		const named = ranked.slice(0, TOP_SERIES_LIMIT).map(([model, total], idx) => {
			const chartIdx = displayModels.indexOf(model);
			return { model, total, pct: pct(total), color: getModelColor(chartIdx >= 0 ? chartIdx : idx) };
		});
		const rest = ranked.slice(TOP_SERIES_LIMIT);
		if (rest.length === 0) return named;
		const otherTotal = rest.reduce((sum, [, total]) => sum + total, 0);
		return [...named, { model: OTHER_SERIES_KEY, total: otherTotal, pct: pct(otherTotal), color: OTHER_SERIES_COLOR }];
	}, [rankingsData, displayModels]);

	return (
		<ChartCard
			title={t("dashboard.charts.topModels")}
			loading={loadingModels}
			testId="dashboard-rankings-top-models"
			className="z-[1]"
			autoHeight
			controls={controls}
			totalLabel={t("labels.total")}
			total={grandTotal !== null ? <NumberFlow value={grandTotal} format={COMPACT_NUMBER_FORMAT} /> : undefined}
			totalTooltip={grandTotal !== null ? grandTotal.toLocaleString(getLocale()) : undefined}
		>
			<div style={{ height: 200, marginBottom: 6 }}>
				{chartData.length > 0 ? (
					<ChartErrorBoundary resetKey={`${startTime}-${endTime}-${chartData.length}`}>
						<ResponsiveContainer width="100%" height="100%" initialDimension={{ width: 1, height: 1 }}>
							<BarChart data={chartData} margin={{ top: 6, right: 4, left: 4, bottom: 0 }} barCategoryGap={1}>
								<CartesianGrid strokeDasharray="3 3" vertical={false} className="stroke-zinc-200 dark:stroke-zinc-700" />
								<XAxis
									dataKey="index"
									type="number"
									domain={[-0.5, chartData.length - 0.5]}
									tick={{ fontSize: 11, className: "fill-zinc-500", dy: 5 }}
									tickLine={false}
									axisLine={false}
									tickFormatter={(idx) => chartData[Math.round(idx)]?.formattedTime || ""}
									interval="preserveStartEnd"
								/>
								<YAxis
									tick={{ fontSize: 11, className: "fill-zinc-500" }}
									tickLine={false}
									axisLine={false}
									width={48}
									tickFormatter={(v) => formatNumber(v)}
									domain={[0, (dataMax: number) => Math.max(dataMax, 1)]}
									allowDataOverflow={false}
								/>
								<Tooltip
									content={<UsageShareTooltip models={displayModels} modelLabels={modelLabels} />}
									cursor={{ fill: "#8c8c8f", fillOpacity: 0.15 }}
								/>
								<CappedBarStack buckets={chartData.length}>
									{displayModels.map((model, idx) => (
										<Bar
											key={model}
											dataKey={`model_${idx}`}
											fill={model === OTHER_SERIES_KEY ? OTHER_SERIES_COLOR : getModelColor(idx)}
											fillOpacity={0.9}
											isAnimationActive={false}
											barSize={30}
										/>
									))}
								</CappedBarStack>
							</BarChart>
						</ResponsiveContainer>
					</ChartErrorBoundary>
				) : (
					<NoChartData />
				)}
			</div>
			<div className="py-2">
				{/* Ranked model legend */}
				{modelTotals.length > 0 && (
					<div className="mt-3 grid grid-cols-1 gap-x-8 gap-y-1.5 px-2 pb-1 sm:grid-cols-2">
						{modelTotals.map((m, idx) => (
							<div key={m.model} className="flex items-center gap-2 text-sm">
								<span className="text-muted-foreground w-4 text-right text-xs">{m.model === OTHER_SERIES_KEY ? "" : `${idx + 1}.`}</span>
								<span className="h-2.5 w-2.5 shrink-0 rounded-full" style={{ backgroundColor: m.color }} />
								<StartTruncatedLabel className="flex-1 font-medium">{displayModelLabel(m.model, modelLabels)}</StartTruncatedLabel>
								<span className="shrink-0 text-right text-xs tabular-nums">
									<span className="font-medium">{formatNumber(m.total)}</span>
									<span className="text-muted-foreground ml-1">{m.pct.toFixed(1)}%</span>
								</span>
							</div>
						))}
					</div>
				)}
			</div>
		</ChartCard>
	);
}

function ModelRankingsTabImpl({
	rankingsData,
	loading,
	modelData,
	loadingModels,
	startTime,
	endTime,
	groupBy,
	onGroupByChange,
}: ModelRankingsTabProps) {
	const { t } = useTranslation("observability");
	const [sortField, setSortField] = useState<SortField>("total_requests");
	const [sortOrder, setSortOrder] = useState<SortOrder>("desc");

	const handleSort = useCallback(
		(field: SortField) => {
			if (sortField === field) {
				setSortOrder((prev) => (prev === "desc" ? "asc" : "desc"));
			} else {
				setSortField(field);
				setSortOrder("desc");
			}
		},
		[sortField],
	);

	const sortedRankings = useMemo(() => {
		if (!rankingsData?.rankings) return [];
		return [...rankingsData.rankings].sort((a, b) => {
			const aVal = a[sortField];
			const bVal = b[sortField];
			return sortOrder === "desc" ? (bVal as number) - (aVal as number) : (aVal as number) - (bVal as number);
		});
	}, [rankingsData, sortField, sortOrder]);

	const providerWidth = useMemo(() => providerStackWidth(rankingsData?.rankings ?? []), [rankingsData]);

	const modelLabels = useMemo(() => {
		// The histogram names models that fall outside the ranked rows.
		const labels: Record<string, string> = { ...modelData?.canonical_model_names };
		for (const r of rankingsData?.rankings ?? []) {
			if (r.canonical_model_name) labels[r.model] = r.canonical_model_name;
		}
		return labels;
	}, [rankingsData, modelData]);

	return (
		<div className="flex flex-col gap-4">
			{/* Top Models chart */}
			<TopModelsChart
				modelData={modelData}
				loadingModels={loadingModels}
				rankingsData={rankingsData}
				modelLabels={modelLabels}
				startTime={startTime}
				endTime={endTime}
				controls={<ModelGroupByToggle groupBy={groupBy} onChange={onGroupByChange} />}
			/>

			{/* Rankings table */}
			{loading ? (
				<Card className="rounded-sm p-4 shadow-none">
					<div className="space-y-3">
						<Skeleton className="h-6 w-48" />
						<Skeleton className="h-[300px] w-full" />
					</div>
				</Card>
			) : !rankingsData?.rankings?.length ? (
				<Card className="rounded-sm p-4 shadow-none">
					<div className="text-muted-foreground flex h-[200px] items-center justify-center text-sm">{t("dashboard.noModelUsage")}</div>
				</Card>
			) : (
				<Card className="rounded-sm p-2 shadow-none" data-testid="dashboard-model-rankings-table">
					<span className="text-primary pl-2 text-sm font-medium">{t("dashboard.tabs.modelRankings")}</span>
					<Table>
						<TableHeader>
							<TableRow>
								<TableHead className="w-12">#</TableHead>
								<TableHead>{t("labels.model")}</TableHead>
								<TableHead className="text-right">
									<SortableHeader
										label={t("labels.requests")}
										field="total_requests"
										currentSort={sortField}
										currentOrder={sortOrder}
										onSort={handleSort}
									/>
								</TableHead>
								<TableHead className="text-right">
									<SortableHeader
										label={t("dashboard.rankings.successRate")}
										field="success_rate"
										currentSort={sortField}
										currentOrder={sortOrder}
										onSort={handleSort}
									/>
								</TableHead>
								<TableHead className="text-right">
									<SortableHeader
										label={t("labels.tokens")}
										field="total_tokens"
										currentSort={sortField}
										currentOrder={sortOrder}
										onSort={handleSort}
									/>
								</TableHead>
								<TableHead className="text-right">
									<SortableHeader
										label={t("labels.cost")}
										field="total_cost"
										currentSort={sortField}
										currentOrder={sortOrder}
										onSort={handleSort}
									/>
								</TableHead>
								<TableHead className="text-right">
									<SortableHeader
										label={t("dashboard.rankings.avgLatency")}
										field="avg_latency"
										currentSort={sortField}
										currentOrder={sortOrder}
										onSort={handleSort}
									/>
								</TableHead>
								<TableHead className="text-right">
									<SortableHeader
										label={t("labels.throughput")}
										field="throughput"
										currentSort={sortField}
										currentOrder={sortOrder}
										onSort={handleSort}
									/>
								</TableHead>
							</TableRow>
						</TableHeader>
						<TableBody>
							{sortedRankings.map((entry: ModelRankingEntry, index: number) => (
								<TableRow key={entry.providers ? entry.model : `${entry.provider}:${entry.model}`}>
									<TableCell className="text-muted-foreground font-mono text-xs">{index + 1}</TableCell>
									<TableCell>
										<div className="flex items-center gap-2">
											{entry.providers ? (
												<ProviderIconStack providers={entry.providers} width={providerWidth} />
											) : (
												<ProviderBadge provider={entry.provider} />
											)}
											<span className="font-medium">{displayModelLabel(entry.model, modelLabels)}</span>
											{!entry.providers && entry.canonical_model_name && entry.canonical_model_name !== entry.model && (
												<span className="text-muted-foreground truncate font-mono text-xs">{entry.model}</span>
											)}
										</div>
									</TableCell>
									<TableCell className="text-right">
										<div className="flex items-center justify-end gap-2">
											<span>{formatNumber(entry.total_requests)}</span>
											<TrendBadge value={entry.trend.requests_trend} isNew={!entry.trend.has_previous_period} />
										</div>
									</TableCell>
									<TableCell className="text-right">
										<span
											className={
												entry.success_rate >= 99
													? "text-chart-success-ink"
													: entry.success_rate >= 95
														? "text-yellow-600 dark:text-yellow-400"
														: "text-chart-error-ink"
											}
										>
											{entry.success_rate.toFixed(1)}%
										</span>
									</TableCell>
									<TableCell className="text-right">
										<div className="flex items-center justify-end gap-2">
											<span>{formatNumber(entry.total_tokens)}</span>
											<TrendBadge value={entry.trend.tokens_trend} isNew={!entry.trend.has_previous_period} />
										</div>
									</TableCell>
									<TableCell className="text-right">
										<div className="flex items-center justify-end gap-2">
											<span>{formatCost(entry.total_cost)}</span>
											<TrendBadge value={entry.trend.cost_trend} positiveIsGood={false} isNew={!entry.trend.has_previous_period} />
										</div>
									</TableCell>
									<TableCell className="text-right">
										<div className="flex items-center justify-end gap-2">
											<span>{formatLatency(entry.avg_latency)}</span>
											<TrendBadge value={entry.trend.latency_trend} positiveIsGood={false} isNew={!entry.trend.has_previous_period} />
										</div>
									</TableCell>
									<TableCell className="text-right">
										<div className="flex items-center justify-end gap-2">
											<span>{formatTokensPerSecond(entry.throughput)}</span>
											<TrendBadge value={entry.trend.throughput_trend} isNew={!entry.trend.has_previous_period} />
										</div>
									</TableCell>
								</TableRow>
							))}
						</TableBody>
					</Table>
				</Card>
			)}
		</div>
	);
}
export const ModelRankingsTab = memo(ModelRankingsTabImpl);