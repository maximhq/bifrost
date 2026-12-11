import { StartTruncatedLabel } from "@/components/ui/truncatedLabel";
import { useTranslation } from "react-i18next";
import type { ProviderTokenHistogramResponse } from "@/lib/types/logs";
import { formatCompactNumber } from "@/lib/utils/numbers";
import { memo, useMemo } from "react";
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
import { useLocale } from "@/lib/i18n/useLocale";

interface ProviderTokenChartProps {
	data: ProviderTokenHistogramResponse | null;
	chartType: ChartType;
	startTime: number;
	endTime: number;
	selectedProvider: string;
}

function AllProvidersTooltip({ active, payload, displayProviders }: any) {
	if (!active || !payload || !payload.length) return null;

	const data = payload[0]?.payload;
	if (!data) return null;

	return (
		<div className="rounded-sm border border-zinc-200 bg-white px-3 py-2 shadow-lg dark:border-zinc-700 dark:bg-zinc-900">
			<div className="mb-1 text-xs text-zinc-500">{data.rangeLabel ?? formatFullTimestamp(data.timestamp)}</div>
			<div className="space-y-1 text-sm">
				{displayProviders.map((provider: string, idx: number) => {
					const isOther = provider === OTHER_SERIES_KEY;
					const tokens = isOther ? (data[OTHER_SERIES_KEY] ?? 0) : data.by_provider?.[provider]?.total_tokens || 0;
					if (tokens === 0) return null;
					return (
						<div key={provider} className="flex items-center justify-between gap-4">
							<span className="flex items-center gap-1.5">
								<span className="h-2 w-2 rounded-full" style={{ backgroundColor: isOther ? OTHER_SERIES_COLOR : getModelColor(idx) }} />
								<StartTruncatedLabel className="max-w-[220px] text-zinc-600 dark:text-zinc-400">
									{isOther ? getOtherSeriesLabel() : provider}
								</StartTruncatedLabel>
							</span>
							<span className="font-medium">{formatCompactNumber(tokens)}</span>
						</div>
					);
				})}
			</div>
		</div>
	);
}

function SingleProviderTooltip({ active, payload, provider }: any) {
	const { t } = useTranslation("observability");
	if (!active || !payload || !payload.length) return null;

	const data = payload[0]?.payload;
	if (!data) return null;

	const stats = data.by_provider?.[provider];
	if (!stats) return null;

	return (
		<div className="rounded-sm border border-zinc-200 bg-white px-3 py-2 shadow-lg dark:border-zinc-700 dark:bg-zinc-900">
			<div className="mb-1 text-xs text-zinc-500">{data.rangeLabel ?? formatFullTimestamp(data.timestamp)}</div>
			<div className="space-y-1 text-sm">
				<div className="flex items-center justify-between gap-4">
					<span className="flex items-center gap-1.5">
						<span className="h-2 w-2 rounded-full" style={{ backgroundColor: CHART_COLORS.promptTokens }} />
						<span className="text-zinc-600 dark:text-zinc-400">{t("labels.input")}</span>
					</span>
					<span className="font-medium">{formatCompactNumber(stats.prompt_tokens || 0)}</span>
				</div>
				<div className="flex items-center justify-between gap-4">
					<span className="flex items-center gap-1.5">
						<span className="h-2 w-2 rounded-full" style={{ backgroundColor: CHART_COLORS.completionTokens }} />
						<span className="text-zinc-600 dark:text-zinc-400">{t("labels.output")}</span>
					</span>
					<span className="font-medium">{formatCompactNumber(stats.completion_tokens || 0)}</span>
				</div>
				<div className="flex items-center justify-between gap-4 border-t border-zinc-200 pt-1 dark:border-zinc-700">
					<span className="text-zinc-600 dark:text-zinc-400">{t("labels.total")}</span>
					<span className="font-medium">{formatCompactNumber(stats.total_tokens || 0)}</span>
				</div>
			</div>
		</div>
	);
}

function ProviderTokenChartImpl({ data, chartType, startTime, endTime, selectedProvider }: ProviderTokenChartProps) {
	const locale = useLocale();
	const { chartData, mode, displayProviders } = useMemo(() => {
		if (!data?.buckets || !data.bucket_size_seconds) {
			return { chartData: [], mode: "all" as const, displayProviders: [] };
		}

		const isSingleProvider = selectedProvider !== "all";
		let providers: string[];
		let hasOther = false;
		if (isSingleProvider) {
			providers = [selectedProvider];
		} else {
			providers = computeDisplaySeries(data.buckets, data.providers, (b, p) => b.by_provider?.[p]?.total_tokens ?? 0);
			hasOther = providers[providers.length - 1] === OTHER_SERIES_KEY;
		}
		const topSet = new Set(providers);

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

			if (isSingleProvider) {
				const stats = bucket.by_provider?.[selectedProvider];
				item.prompt_tokens = stats?.prompt_tokens || 0;
				item.completion_tokens = stats?.completion_tokens || 0;
			} else {
				if (hasOther && bucket.by_provider) {
					let otherSum = 0;
					for (const provider of data.providers) {
						if (!topSet.has(provider)) otherSum += bucket.by_provider[provider]?.total_tokens ?? 0;
					}
					item[OTHER_SERIES_KEY] = otherSum;
				}
				providers.forEach((provider, idx) => {
					item[`provider_${idx}`] =
						provider === OTHER_SERIES_KEY ? (item[OTHER_SERIES_KEY] ?? 0) : (bucket.by_provider?.[provider]?.total_tokens ?? 0);
				});
			}

			return item;
		});

		return { chartData: processed, mode: isSingleProvider ? ("single" as const) : ("all" as const), displayProviders: providers };
	}, [data, selectedProvider, startTime, endTime, locale]);

	if (!data?.buckets || chartData.length === 0) {
		return <NoChartData />;
	}

	const commonProps = {
		data: chartData,
		margin: { top: 6, right: 4, left: 4, bottom: 0 },
	};

	return (
		<ChartErrorBoundary resetKey={`${startTime}-${endTime}-${chartData.length}-${selectedProvider}`}>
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
						{mode === "single" ? (
							<>
								<Tooltip content={<SingleProviderTooltip provider={selectedProvider} />} cursor={{ fill: "#8c8c8f", fillOpacity: 0.15 }} />
								<CappedBarStack buckets={chartData.length}>
									<Bar isAnimationActive={false} dataKey="prompt_tokens" fill={CHART_COLORS.promptTokens} fillOpacity={0.9} barSize={30} />
									<Bar
										isAnimationActive={false}
										dataKey="completion_tokens"
										fill={CHART_COLORS.completionTokens}
										fillOpacity={0.9}
										barSize={30}
									/>
								</CappedBarStack>
							</>
						) : (
							<>
								<Tooltip
									content={<AllProvidersTooltip displayProviders={displayProviders} />}
									cursor={{ fill: "#8c8c8f", fillOpacity: 0.15 }}
								/>
								<CappedBarStack buckets={chartData.length}>
									{displayProviders.map((provider, idx) => (
										<Bar
											isAnimationActive={false}
											key={provider}
											dataKey={`provider_${idx}`}
											fill={provider === OTHER_SERIES_KEY ? OTHER_SERIES_COLOR : getModelColor(idx)}
											fillOpacity={0.9}
											barSize={30}
										/>
									))}
								</CappedBarStack>
							</>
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
							width={50}
							tickFormatter={(v) => formatCompactNumber(v)}
							domain={[0, (dataMax: number) => Math.max(dataMax, 1)]}
							allowDataOverflow={false}
						/>
						{mode === "single" ? (
							<>
								<Tooltip content={<SingleProviderTooltip provider={selectedProvider} />} />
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
									dataKey="prompt_tokens"
									stackId="1"
									stroke={CHART_COLORS.promptTokens}
									fill={CHART_COLORS.promptTokens}
									fillOpacity={0.7}
								/>
							</>
						) : (
							<>
								<Tooltip content={<AllProvidersTooltip displayProviders={displayProviders} />} />
								{displayProviders.map((provider, idx) => {
									const color = provider === OTHER_SERIES_KEY ? OTHER_SERIES_COLOR : getModelColor(idx);
									return (
										<Area
											isAnimationActive={false}
											key={provider}
											type="monotone"
											dataKey={`provider_${idx}`}
											stackId="1"
											stroke={color}
											fill={color}
											fillOpacity={0.7}
										/>
									);
								})}
							</>
						)}
					</AreaChart>
				)}
			</ResponsiveContainer>
		</ChartErrorBoundary>
	);
}

export const ProviderTokenChart = memo(ProviderTokenChartImpl);