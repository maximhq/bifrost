import { useTranslation } from "react-i18next";
import type { TokenHistogramResponse } from "@/lib/types/logs";
import { memo, useMemo } from "react";
import { Area, AreaChart, Bar, BarChart, CartesianGrid, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import { formatCompactNumber } from "@/lib/utils/numbers";
import { CHART_COLORS, formatBucketRange, formatFullTimestamp, formatTimestamp } from "../../utils/chartUtils";
import { CappedBarStack } from "./barShape";
import { ChartErrorBoundary } from "./chartErrorBoundary";
import type { ChartType } from "./chartTypeToggle";
import { NoChartData } from "./noChartData";
import { getLocale } from "@/lib/i18n";
import { useLocale } from "@/lib/i18n/useLocale";

interface TokenUsageChartProps {
	data: TokenHistogramResponse | null;
	chartType: ChartType;
	startTime: number;
	endTime: number;
}

function CustomTooltip({ active, payload }: any) {
	const { t } = useTranslation("observability");
	if (!active || !payload || !payload.length) return null;

	const data = payload[0]?.payload;
	if (!data) return null;

	return (
		<div className="rounded-sm border border-zinc-200 bg-white px-3 py-2 shadow-lg dark:border-zinc-700 dark:bg-zinc-900">
			<div className="mb-1 text-xs text-zinc-500">{data.rangeLabel ?? formatFullTimestamp(data.timestamp)}</div>
			<div className="space-y-1 text-sm">
				<div className="flex items-center justify-between gap-4">
					<span className="flex items-center gap-1.5">
						<span className="bg-chart-token-input h-2 w-2 rounded-full" />
						<span className="text-zinc-600 dark:text-zinc-400">{t("labels.input")}</span>
					</span>
					<span className="font-medium">{data.prompt_tokens.toLocaleString(getLocale())}</span>
				</div>
				<div className="flex items-center justify-between gap-4">
					<span className="flex items-center gap-1.5">
						<span className="bg-chart-token-output h-2 w-2 rounded-full" />
						<span className="text-zinc-600 dark:text-zinc-400">{t("labels.output")}</span>
					</span>
					<span className="font-medium">{data.completion_tokens.toLocaleString(getLocale())}</span>
				</div>
				{data.cached_read_tokens > 0 && (
					<div className="flex items-center justify-between gap-4">
						<span className="flex items-center gap-1.5">
							<span className="h-2 w-2 rounded-full" style={{ backgroundColor: CHART_COLORS.cachedReadTokens }} />
							<span className="text-zinc-600 dark:text-zinc-400">{t("labels.cached")}</span>
						</span>
						<span className="font-medium">{data.cached_read_tokens.toLocaleString(getLocale())}</span>
					</div>
				)}
				<div className="flex items-center justify-between gap-4 border-t border-zinc-200 pt-1 dark:border-zinc-700">
					<span className="text-zinc-600 dark:text-zinc-400">{t("labels.total")}</span>
					<span className="font-medium">{data.total_tokens.toLocaleString(getLocale())}</span>
				</div>
			</div>
		</div>
	);
}

function TokenUsageChartImpl({ data, chartType, startTime, endTime }: TokenUsageChartProps) {
	const locale = useLocale();
	const chartData = useMemo(() => {
		if (!data?.buckets || !data.bucket_size_seconds) {
			return [];
		}

		return data.buckets.map((bucket, index) => ({
			...bucket,
			uncached_prompt_tokens: Math.max(bucket.prompt_tokens - bucket.cached_read_tokens, 0),
			index,
			formattedTime: formatTimestamp(bucket.timestamp, data.bucket_size_seconds),
			rangeLabel: formatBucketRange(data.buckets, index, data.bucket_size_seconds, { windowStart: startTime, windowEnd: endTime, locale }),
		}));
	}, [data, startTime, endTime, locale]);

	if (!data?.buckets || chartData.length === 0) {
		return <NoChartData />;
	}

	const commonProps = {
		data: chartData,
		margin: { top: 6, right: 4, left: 4, bottom: 0 },
	};

	return (
		<ChartErrorBoundary resetKey={`${startTime}-${endTime}-${chartData.length}`}>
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
							width={50}
							tickFormatter={(v) => formatCompactNumber(v)}
							domain={[0, (dataMax: number) => Math.max(dataMax, 1)]}
							allowDataOverflow={false}
						/>
						<Tooltip content={<CustomTooltip />} cursor={{ fill: "#8c8c8f", fillOpacity: 0.15 }} />
						<CappedBarStack buckets={chartData.length}>
							<Bar
								isAnimationActive={false}
								dataKey="uncached_prompt_tokens"
								fill={CHART_COLORS.promptTokens}
								fillOpacity={0.9}
								barSize={30}
							/>
							<Bar
								isAnimationActive={false}
								dataKey="completion_tokens"
								fill={CHART_COLORS.completionTokens}
								fillOpacity={0.9}
								barSize={30}
							/>
							<Bar
								isAnimationActive={false}
								dataKey="cached_read_tokens"
								fill={CHART_COLORS.cachedReadTokens}
								fillOpacity={0.9}
								barSize={30}
							/>
						</CappedBarStack>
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
							width={50}
							tickFormatter={(v) => formatCompactNumber(v)}
							domain={[0, (dataMax: number) => Math.max(dataMax, 1)]}
							allowDataOverflow={false}
						/>
						<Tooltip content={<CustomTooltip />} />
						<Area
							isAnimationActive={false}
							type="monotone"
							dataKey="uncached_prompt_tokens"
							stackId="1"
							stroke={CHART_COLORS.promptTokens}
							fill={CHART_COLORS.promptTokens}
							fillOpacity={0.7}
						/>
						<Area
							isAnimationActive={false}
							type="monotone"
							dataKey="completion_tokens"
							stackId="1"
							stroke={CHART_COLORS.completionTokens}
							fill={CHART_COLORS.completionTokens}
							fillOpacity={0.7}
						/>
						<Area
							isAnimationActive={false}
							type="monotone"
							dataKey="cached_read_tokens"
							stackId="1"
							stroke={CHART_COLORS.cachedReadTokens}
							fill={CHART_COLORS.cachedReadTokens}
							fillOpacity={0.7}
						/>
					</AreaChart>
				)}
			</ResponsiveContainer>
		</ChartErrorBoundary>
	);
}
export const TokenUsageChart = memo(TokenUsageChartImpl);