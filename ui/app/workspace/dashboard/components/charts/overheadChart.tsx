import { useTranslation } from "react-i18next";
import type { LatencyHistogramResponse } from "@/lib/types/logs";
import { memo, useMemo } from "react";
import { Area, AreaChart, Bar, BarChart, CartesianGrid, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";
import { formatBucketRange, formatFullTimestamp, formatLatency, formatTimestamp, LATENCY_COLORS } from "../../utils/chartUtils";
import { barShape } from "./barShape";
import { ChartErrorBoundary } from "./chartErrorBoundary";
import type { ChartType } from "./chartTypeToggle";
import { NoChartData } from "./noChartData";
import { getLocale } from "@/lib/i18n";
import { useLocale } from "@/lib/i18n/useLocale";

interface OverheadChartProps {
	data: LatencyHistogramResponse | null;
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
						<span className="h-2 w-2 rounded-full" style={{ backgroundColor: LATENCY_COLORS.avg }} />
						<span className="text-zinc-600 dark:text-zinc-400">{t("labels.avg")}</span>
					</span>
					<span className="font-medium">{formatLatency(data.avg_overhead ?? 0)}</span>
				</div>
				<div className="flex items-center justify-between gap-4">
					<span className="flex items-center gap-1.5">
						<span className="h-2 w-2 rounded-full" style={{ backgroundColor: LATENCY_COLORS.p90 }} />
						<span className="text-zinc-600 dark:text-zinc-400">P90</span>
					</span>
					<span className="font-medium">{formatLatency(data.p90_overhead ?? 0)}</span>
				</div>
				<div className="flex items-center justify-between gap-4">
					<span className="flex items-center gap-1.5">
						<span className="h-2 w-2 rounded-full" style={{ backgroundColor: LATENCY_COLORS.p95 }} />
						<span className="text-zinc-600 dark:text-zinc-400">P95</span>
					</span>
					<span className="font-medium">{formatLatency(data.p95_overhead ?? 0)}</span>
				</div>
				<div className="flex items-center justify-between gap-4">
					<span className="flex items-center gap-1.5">
						<span className="h-2 w-2 rounded-full" style={{ backgroundColor: LATENCY_COLORS.p99 }} />
						<span className="text-zinc-600 dark:text-zinc-400">P99</span>
					</span>
					<span className="font-medium">{formatLatency(data.p99_overhead ?? 0)}</span>
				</div>
				<div className="flex items-center justify-between gap-4 border-t border-zinc-200 pt-1 dark:border-zinc-700">
					<span className="text-zinc-600 dark:text-zinc-400">{t("labels.requests")}</span>
					<span className="font-medium">{(data.total_requests ?? 0).toLocaleString(getLocale())}</span>
				</div>
			</div>
		</div>
	);
}

function OverheadChartImpl({ data, chartType, startTime, endTime }: OverheadChartProps) {
	const locale = useLocale();
	const chartData = useMemo(() => {
		if (!data?.buckets || !data.bucket_size_seconds) {
			return [];
		}

		return data.buckets.map((bucket, index) => ({
			...bucket,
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
							width={55}
							tickFormatter={formatLatency}
							domain={[0, (dataMax: number) => Math.max(dataMax, 1)]}
							allowDataOverflow={false}
						/>
						<Tooltip content={<CustomTooltip />} cursor={{ fill: "#8c8c8f", fillOpacity: 0.15 }} />
						<Bar
							isAnimationActive={false}
							dataKey="avg_overhead"
							fill={LATENCY_COLORS.avg}
							fillOpacity={0.9}
							barSize={8}
							shape={barShape}
						/>
						<Bar
							isAnimationActive={false}
							dataKey="p90_overhead"
							fill={LATENCY_COLORS.p90}
							fillOpacity={0.9}
							barSize={8}
							shape={barShape}
						/>
						<Bar
							isAnimationActive={false}
							dataKey="p95_overhead"
							fill={LATENCY_COLORS.p95}
							fillOpacity={0.9}
							barSize={8}
							shape={barShape}
						/>
						<Bar
							isAnimationActive={false}
							dataKey="p99_overhead"
							fill={LATENCY_COLORS.p99}
							fillOpacity={0.9}
							barSize={8}
							shape={barShape}
						/>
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
							width={55}
							tickFormatter={formatLatency}
							domain={[0, (dataMax: number) => Math.max(dataMax, 1)]}
							allowDataOverflow={false}
						/>
						<Tooltip content={<CustomTooltip />} cursor={{ fill: "#8c8c8f", fillOpacity: 0.15 }} />
						{/* Render P99 first (behind), then overlay in descending order so Avg is in front */}
						<Area
							isAnimationActive={false}
							type="monotone"
							dataKey="p99_overhead"
							stroke={LATENCY_COLORS.p99}
							fill={LATENCY_COLORS.p99}
							fillOpacity={0.15}
						/>
						<Area
							isAnimationActive={false}
							type="monotone"
							dataKey="p95_overhead"
							stroke={LATENCY_COLORS.p95}
							fill={LATENCY_COLORS.p95}
							fillOpacity={0.2}
						/>
						<Area
							isAnimationActive={false}
							type="monotone"
							dataKey="p90_overhead"
							stroke={LATENCY_COLORS.p90}
							fill={LATENCY_COLORS.p90}
							fillOpacity={0.25}
						/>
						<Area
							isAnimationActive={false}
							type="monotone"
							dataKey="avg_overhead"
							stroke={LATENCY_COLORS.avg}
							fill={LATENCY_COLORS.avg}
							fillOpacity={0.4}
						/>
					</AreaChart>
				)}
			</ResponsiveContainer>
		</ChartErrorBoundary>
	);
}
export const OverheadChart = memo(OverheadChartImpl);