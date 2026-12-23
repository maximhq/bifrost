import { StartTruncatedLabel } from "@/components/ui/truncatedLabel";
import type { ModelHistogramResponse } from "@/lib/types/logs";
import { formatCompactNumber } from "@/lib/utils/numbers";
import { memo, useMemo } from "react";
import { useTranslation } from "react-i18next";
import { Area, AreaChart, Bar, BarChart, CartesianGrid, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import {
	CHART_COLORS,
	computeDisplaySeries,
	formatBucketRange,
	formatFullTimestamp,
	formatTimestamp,
	getModelColor,
	OTHER_SERIES_COLOR,
	OTHER_SERIES_KEY,
	getOtherSeriesLabel,
} from "../../utils/chartUtils";
import { CappedBarStack } from "./barShape";
import { ChartErrorBoundary } from "./chartErrorBoundary";
import type { ChartType } from "./chartTypeToggle";
import { NoChartData } from "./noChartData";
import { getLocale } from "@/lib/i18n";
import { useLocale } from "@/lib/i18n/useLocale";

// Sanitize model names to avoid Recharts interpreting dots/brackets as path separators
function sanitizeModelKey(model: string): string {
	return model.replace(/[.\[\]]/g, "_");
}

interface ModelUsageChartProps {
	data: ModelHistogramResponse | null;
	chartType: ChartType;
	startTime: number;
	endTime: number;
	selectedModel: string;
}

function CustomTooltip({ active, payload, selectedModel, displayModels }: any) {
	const { t } = useTranslation("observability");
	if (!active || !payload || !payload.length) return null;

	const data = payload[0]?.payload;
	if (!data) return null;

	return (
		<div className="rounded-sm border border-zinc-200 bg-white px-3 py-2 shadow-lg dark:border-zinc-700 dark:bg-zinc-900">
			<div className="mb-1 text-xs text-zinc-500">{data.rangeLabel ?? formatFullTimestamp(data.timestamp)}</div>
			<div className="space-y-1 text-sm">
				{selectedModel === "all" ? (
					<>
						{displayModels.map((model: string, idx: number) => {
							const isOther = model === OTHER_SERIES_KEY;
							const total = isOther ? (data[OTHER_SERIES_KEY] ?? 0) : (data.by_model?.[model]?.total ?? 0);
							if (total === 0) return null;
							return (
								<div key={model} className="flex items-center justify-between gap-4">
									<span className="flex items-center gap-1.5">
										<span className="h-2 w-2 rounded-full" style={{ backgroundColor: isOther ? OTHER_SERIES_COLOR : getModelColor(idx) }} />
										<StartTruncatedLabel className="max-w-[220px] text-zinc-600 dark:text-zinc-400">
											{isOther ? getOtherSeriesLabel() : model}
										</StartTruncatedLabel>
									</span>
									<span className="font-medium" style={{ color: isOther ? OTHER_SERIES_COLOR : getModelColor(idx) }}>
										{total.toLocaleString(getLocale())}
									</span>
								</div>
							);
						})}
					</>
				) : (
					<>
						<div className="flex items-center justify-between gap-4">
							<span className="flex items-center gap-1.5">
								<span className="bg-chart-success h-2 w-2 rounded-full" />
								<span className="text-zinc-600 dark:text-zinc-400">{t("labels.success")}</span>
							</span>
							<span className="text-chart-success-ink font-medium">
								{(data.by_model?.[selectedModel]?.success || 0).toLocaleString(getLocale())}
							</span>
						</div>
						<div className="flex items-center justify-between gap-4">
							<span className="flex items-center gap-1.5">
								<span className="bg-chart-error h-2 w-2 rounded-full" />
								<span className="text-zinc-600 dark:text-zinc-400">{t("labels.error")}</span>
							</span>
							<span className="text-chart-error-ink font-medium">
								{(data.by_model?.[selectedModel]?.error || 0).toLocaleString(getLocale())}
							</span>
						</div>
						<div className="flex items-center justify-between gap-4">
							<span className="flex items-center gap-1.5">
								<span className="h-2 w-2 rounded-full" style={{ backgroundColor: CHART_COLORS.cancelled }} />
								<span className="text-zinc-600 dark:text-zinc-400">{t("labels.cancelled")}</span>
							</span>
							<span className="font-medium text-zinc-600 dark:text-zinc-400">
								{(data.by_model?.[selectedModel]?.cancelled || 0).toLocaleString(getLocale())}
							</span>
						</div>
					</>
				)}
			</div>
		</div>
	);
}

function ModelUsageChartImpl({ data, chartType, startTime, endTime, selectedModel }: ModelUsageChartProps) {
	const locale = useLocale();
	const { chartData, displayModels } = useMemo(() => {
		if (!data?.buckets || !data.bucket_size_seconds) {
			return { chartData: [], displayModels: [] };
		}

		let displayList: string[];
		let topSet: Set<string> | null = null;
		if (selectedModel === "all") {
			displayList = computeDisplaySeries(data.buckets, data.models, (b, m) => b.by_model?.[m]?.total ?? 0);
			const hasOther = displayList[displayList.length - 1] === OTHER_SERIES_KEY;
			topSet = hasOther ? new Set(displayList.slice(0, -1)) : null;
		} else {
			displayList = data.models;
		}

		const processed = data.buckets.map((bucket, index) => {
			const item: any = {
				...bucket,
				index,
				formattedTime: formatTimestamp(bucket.timestamp, data.bucket_size_seconds),
				rangeLabel: formatBucketRange(data.buckets, index, data.bucket_size_seconds, {
					windowStart: startTime,
					windowEnd: endTime,
					locale,
				}),
			};

			if (selectedModel === "all") {
				let otherTotal = 0;
				if (topSet && bucket.by_model) {
					for (const model of data.models) {
						if (!topSet.has(model)) otherTotal += bucket.by_model[model]?.total ?? 0;
					}
					item[OTHER_SERIES_KEY] = otherTotal;
				}
				displayList.forEach((model) => {
					if (model === OTHER_SERIES_KEY) {
						item[`model_${sanitizeModelKey(model)}`] = otherTotal;
					} else {
						item[`model_${sanitizeModelKey(model)}`] = bucket.by_model?.[model]?.total || 0;
					}
				});
			} else {
				// For specific model, show success/error/cancelled breakdown
				const stats = bucket.by_model?.[selectedModel];
				item.success = stats?.success || 0;
				item.error = stats?.error || 0;
				item.cancelled = stats?.cancelled || 0;
			}
			return item;
		});

		return { chartData: processed, displayModels: displayList };
	}, [data, selectedModel, startTime, endTime, locale]);

	if (!data?.buckets || chartData.length === 0) {
		return <NoChartData />;
	}

	const commonProps = {
		data: chartData,
		margin: { top: 6, right: 4, left: 4, bottom: 0 },
	};

	return (
		<ChartErrorBoundary resetKey={`${startTime}-${endTime}-${chartData.length}-${selectedModel}`}>
			<ResponsiveContainer width="100%" height="100%" initialDimension={{ width: 1, height: 1 }}>
				{chartType === "bar" ? (
					<BarChart {...commonProps} barCategoryGap={1}>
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
							width={44}
							tickFormatter={(v) => formatCompactNumber(v)}
							domain={[0, (dataMax: number) => Math.max(dataMax, 1)]}
							allowDataOverflow={false}
						/>
						<Tooltip
							content={<CustomTooltip selectedModel={selectedModel} displayModels={displayModels} />}
							cursor={{ fill: "#8c8c8f", fillOpacity: 0.15 }}
						/>
						{selectedModel === "all" ? (
							<CappedBarStack buckets={chartData.length}>
								{displayModels.map((model, idx) => (
									<Bar
										isAnimationActive={false}
										key={model}
										dataKey={`model_${sanitizeModelKey(model)}`}
										fill={model === OTHER_SERIES_KEY ? OTHER_SERIES_COLOR : getModelColor(idx)}
										fillOpacity={0.9}
										barSize={30}
									/>
								))}
							</CappedBarStack>
						) : (
							<CappedBarStack buckets={chartData.length}>
								<Bar isAnimationActive={false} dataKey="success" fill={CHART_COLORS.success} fillOpacity={0.9} barSize={30} />
								<Bar isAnimationActive={false} dataKey="error" fill={CHART_COLORS.error} fillOpacity={0.9} barSize={30} />
								<Bar isAnimationActive={false} dataKey="cancelled" fill={CHART_COLORS.cancelled} fillOpacity={0.9} barSize={30} />
							</CappedBarStack>
						)}
					</BarChart>
				) : (
					<AreaChart {...commonProps}>
						<CartesianGrid strokeDasharray="3 3" vertical={false} className="stroke-zinc-200 dark:stroke-zinc-700" />
						<XAxis
							dataKey="index"
							type="number"
							domain={[-0.5, chartData.length - 0.5]}
							tick={{ fontSize: 11, className: "fill-zinc-500" }}
							tickLine={false}
							axisLine={false}
							tickFormatter={(idx) => chartData[Math.round(idx)]?.formattedTime || ""}
							interval="preserveStartEnd"
						/>
						<YAxis
							tick={{ fontSize: 11, className: "fill-zinc-500" }}
							tickLine={false}
							axisLine={false}
							width={44}
							tickFormatter={(v) => formatCompactNumber(v)}
							domain={[0, (dataMax: number) => Math.max(dataMax, 1)]}
							allowDataOverflow={false}
						/>
						<Tooltip
							content={<CustomTooltip selectedModel={selectedModel} displayModels={displayModels} />}
							cursor={{ fill: "#8c8c8f", fillOpacity: 0.15 }}
						/>
						{selectedModel === "all" ? (
							displayModels.map((model, idx) => {
								const color = model === OTHER_SERIES_KEY ? OTHER_SERIES_COLOR : getModelColor(idx);
								return (
									<Area
										isAnimationActive={false}
										key={model}
										type="monotone"
										dataKey={`model_${sanitizeModelKey(model)}`}
										stackId="1"
										stroke={color}
										fill={color}
										fillOpacity={0.7}
									/>
								);
							})
						) : (
							<>
								<Area
									isAnimationActive={false}
									type="monotone"
									dataKey="success"
									stackId="1"
									stroke={CHART_COLORS.success}
									fill={CHART_COLORS.success}
									fillOpacity={0.7}
								/>
								<Area
									isAnimationActive={false}
									type="monotone"
									dataKey="error"
									stackId="1"
									stroke={CHART_COLORS.error}
									fill={CHART_COLORS.error}
									fillOpacity={0.7}
								/>
								<Area
									isAnimationActive={false}
									type="monotone"
									dataKey="cancelled"
									stackId="1"
									stroke={CHART_COLORS.cancelled}
									fill={CHART_COLORS.cancelled}
									fillOpacity={0.7}
								/>
							</>
						)}
					</AreaChart>
				)}
			</ResponsiveContainer>
		</ChartErrorBoundary>
	);
}

export const ModelUsageChart = memo(ModelUsageChartImpl);