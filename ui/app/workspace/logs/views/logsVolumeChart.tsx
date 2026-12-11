import { useTranslation } from "react-i18next";
import { CappedBarStack } from "@/app/workspace/dashboard/components/charts/barShape";
import { CHART_COLORS } from "@/app/workspace/dashboard/utils/chartUtils";
import { Card } from "@/components/ui/card";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Skeleton } from "@/components/ui/skeleton";
import { getLocale } from "@/lib/i18n";
import type { HistogramBucket, LogsHistogramResponse, MCPHistogramResponse } from "@/lib/types/logs";
import { bucketSpan, formatBucketRange, formatBucketTick } from "@/lib/utils/bucketTime";
import { getUnixRangeForPeriod } from "@/lib/utils/timeRange";
import { ChevronDown, RotateCcw } from "lucide-react";
import { Component, type ErrorInfo, type ReactNode, useCallback, useMemo, useRef, useState } from "react";
import { Bar, BarChart, CartesianGrid, ReferenceArea, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts";

const requestFormatters = new Map<string, Intl.NumberFormat>();

function formatRequest(requests: number): string {
	const locale = getLocale();
	let formatter = requestFormatters.get(locale);
	if (!formatter) {
		formatter = new Intl.NumberFormat(locale, { notation: "compact", maximumFractionDigits: 1 });
		requestFormatters.set(locale, formatter);
	}
	return formatter.format(requests);
}

// Empty chart placeholder when data fails to render
function EmptyChart() {
	return (
		<ResponsiveContainer width="100%" height="100%" initialDimension={{ width: 1, height: 1 }}>
			<BarChart
				data={[
					{ name: "", value: 0 },
					{ name: " ", value: 0 },
				]}
			>
				<CartesianGrid strokeDasharray="3 3" vertical={false} className="stroke-zinc-200 dark:stroke-zinc-700" />
				<XAxis dataKey="name" tick={{ fontSize: 13, className: "fill-zinc-500", dy: 5 }} tickLine={false} axisLine={false} />
				<YAxis tick={{ fontSize: 13, className: "fill-zinc-500" }} tickLine={false} axisLine={false} width={40} domain={[0, 1]} />
			</BarChart>
		</ResponsiveContainer>
	);
}

// Error boundary to catch Recharts rendering errors
class ChartErrorBoundary extends Component<{ children: ReactNode; resetKey?: string }, { hasError: boolean }> {
	constructor(props: { children: ReactNode; resetKey?: string }) {
		super(props);
		this.state = { hasError: false };
	}

	static getDerivedStateFromError(_: Error) {
		return { hasError: true };
	}

	static getDerivedStateFromProps(props: { resetKey?: string }, state: { hasError: boolean; prevResetKey?: string }) {
		// Reset error state when resetKey changes
		if (props.resetKey !== state.prevResetKey) {
			return { hasError: false, prevResetKey: props.resetKey };
		}
		return null;
	}

	componentDidCatch(error: Error, _errorInfo: ErrorInfo) {
		console.warn("Chart rendering error:", error.message);
	}

	render() {
		if (this.state.hasError) {
			return <EmptyChart />;
		}
		return this.props.children;
	}
}

interface LogsVolumeChartProps {
	data: LogsHistogramResponse | MCPHistogramResponse | null;
	loading?: boolean;
	onTimeRangeChange: (startTime: number, endTime: number) => void;
	onResetZoom?: () => void;
	isZoomed?: boolean;
	startTime: number; // Unix timestamp in seconds
	endTime: number; // Unix timestamp in seconds
	isOpen: boolean;
	period?: string;
	onOpenChange: (open: boolean) => void;
}

type LogVolumeDataPoint = HistogramBucket & {
	formattedTime: string;
	rangeLabel: string;
	// Unix seconds the bucket ends at: where the next one starts, so a 23- or 25-hour day keeps its length.
	bucketEnd: number;
	index?: number;
};

interface CustomTooltipProps {
	active?: boolean;
	payload?: Array<{ payload?: LogVolumeDataPoint }>;
}

type ChartMouseEvent = { activeTooltipIndex?: number | string | null };

// Custom tooltip component
function CustomTooltip({ active, payload }: CustomTooltipProps) {
	const { t } = useTranslation("observability");
	if (!active || !payload || !payload.length) return null;

	const data = payload[0]?.payload;
	if (!data) return null;

	return (
		<div className="rounded-sm border border-zinc-200 bg-white px-3 py-2 shadow-lg dark:border-zinc-700 dark:bg-zinc-900">
			<div className="mb-1 text-xs text-zinc-500">{data.rangeLabel}</div>
			<div className="space-y-1 text-sm">
				<div className="mt-2 flex items-center justify-between gap-4">
					<span className="flex items-center gap-1.5">
						<span className="bg-chart-seq-1 h-2 w-2 rounded-full" />
						<span className="text-zinc-600 dark:text-zinc-400">{t("logs.stats.tooltipTotal")}</span>
					</span>
					<span className="font-medium">{data.count.toLocaleString(getLocale())}</span>
				</div>
				<div className="flex items-center justify-between gap-4">
					<span className="flex items-center gap-1.5">
						<span className="bg-chart-success h-2 w-2 rounded-full" />
						<span className="text-zinc-600 dark:text-zinc-400">{t("labels.success")}</span>
					</span>
					<span className="text-chart-success-ink font-medium">{data.success.toLocaleString(getLocale())}</span>
				</div>
				<div className="flex items-center justify-between gap-4">
					<span className="flex items-center gap-1.5">
						<span className="bg-chart-error h-2 w-2 rounded-full" />
						<span className="text-zinc-600 dark:text-zinc-400">{t("labels.error")}</span>
					</span>
					<span className="text-chart-error-ink font-medium">{data.error.toLocaleString(getLocale())}</span>
				</div>
				<div className="flex items-center justify-between gap-4">
					<span className="flex items-center gap-1.5">
						<span className="bg-chart-neutral h-2 w-2 rounded-full" />
						<span className="text-zinc-600 dark:text-zinc-400">{t("labels.cancelled")}</span>
					</span>
					<span className="font-medium text-zinc-600 dark:text-zinc-400">{(data.cancelled ?? 0).toLocaleString(getLocale())}</span>
				</div>
			</div>
		</div>
	);
}

export function LogsVolumeChart({
	data,
	loading,
	onTimeRangeChange,
	onResetZoom,
	isZoomed,
	startTime,
	endTime,
	isOpen,
	period,
	onOpenChange,
}: LogsVolumeChartProps) {
	const { t } = useTranslation("observability");
	// State for drag selection
	const [refAreaLeft, setRefAreaLeft] = useState<number | null>(null);
	const [refAreaRight, setRefAreaRight] = useState<number | null>(null);
	const [isSelecting, setIsSelecting] = useState(false);
	// Suppress the Bar onClick that fires immediately after a drag-select mouseUp,
	// otherwise Recharts overwrites the dragged range with a single-bucket zoom.
	const suppressNextBarClickRef = useRef(false);

	const effectingTimeRange = useMemo(() => {
		if (period) {
			const { start, end } = getUnixRangeForPeriod(period);
			return { startTime: start, endTime: end };
		}

		return { startTime, endTime };
	}, [period, startTime, endTime]);

	const locale = getLocale();
	// The server returns every bucket of the window, empty ones included, laid out in the chart's
	// timezone, so the points are its buckets as they are.
	const chartData = useMemo((): LogVolumeDataPoint[] => {
		const size = data?.bucket_size_seconds;
		const buckets = data?.buckets ?? [];
		if (!size || buckets.length === 0 || !effectingTimeRange.startTime || !effectingTimeRange.endTime) {
			return [];
		}
		const points: LogVolumeDataPoint[] = buckets.map((bucket, index) => ({
			...bucket,
			cancelled: bucket.cancelled ?? 0,
			index,
			formattedTime: formatBucketTick(bucket.timestamp, size),
			rangeLabel: formatBucketRange(buckets, index, size, {
				windowStart: effectingTimeRange.startTime,
				windowEnd: effectingTimeRange.endTime,
				locale,
			}),
			bucketEnd: bucketSpan(buckets, index, size).end / 1000,
		}));
		// Recharts needs two points to draw an axis.
		if (points.length === 1) {
			const timestamp = new Date(points[0].bucketEnd * 1000).toISOString();
			points.push({
				timestamp,
				count: 0,
				success: 0,
				error: 0,
				cancelled: 0,
				index: 1,
				formattedTime: formatBucketTick(timestamp, size),
				rangeLabel: formatBucketRange([{ timestamp }], 0, size, { locale }),
				bucketEnd: points[0].bucketEnd + size,
			});
		}
		return points;
	}, [data, effectingTimeRange.startTime, effectingTimeRange.endTime, locale]);

	// Handle mouse down on chart (start selection)
	const handleMouseDown = useCallback((e: ChartMouseEvent) => {
		if (typeof e?.activeTooltipIndex === "number") {
			setRefAreaLeft(e.activeTooltipIndex);
			setIsSelecting(true);
		}
	}, []);

	// Handle mouse move on chart (during selection)
	const handleMouseMove = useCallback(
		(e: ChartMouseEvent) => {
			if (isSelecting && typeof e?.activeTooltipIndex === "number") {
				setRefAreaRight(e.activeTooltipIndex);
			}
		},
		[isSelecting],
	);

	// Handle mouse up on chart (end selection)
	const handleMouseUp = useCallback(() => {
		if (refAreaLeft === null || refAreaRight === null || !data?.bucket_size_seconds || chartData.length === 0) {
			setRefAreaLeft(null);
			setRefAreaRight(null);
			setIsSelecting(false);
			return;
		}

		// Get the buckets by index
		const leftBucket = chartData[refAreaLeft];
		const rightBucket = chartData[refAreaRight];

		if (leftBucket && rightBucket) {
			const leftTime = new Date(leftBucket.timestamp).getTime() / 1000;
			const rightTime = new Date(rightBucket.timestamp).getTime() / 1000;

			// Ensure left < right; the end edge is where the later bucket ends
			const selectionStart = Math.min(leftTime, rightTime);
			const selectionEnd = Math.max(leftBucket.bucketEnd, rightBucket.bucketEnd);

			// Only trigger a range change for real drags (more than one bucket).
			// For single-bucket gestures, let the trailing Bar onClick own the zoom
			// so we don't fire onTimeRangeChange twice with the same range.
			if (refAreaLeft !== refAreaRight && selectionEnd - selectionStart >= data.bucket_size_seconds) {
				suppressNextBarClickRef.current = true;
				onTimeRangeChange(selectionStart, selectionEnd);
			}
		}

		setRefAreaLeft(null);
		setRefAreaRight(null);
		setIsSelecting(false);
	}, [refAreaLeft, refAreaRight, data, chartData, onTimeRangeChange]);

	// Handle click on a bar (zoom into that bucket)
	const handleBarClick = useCallback(
		(barData: LogVolumeDataPoint | undefined) => {
			if (suppressNextBarClickRef.current) {
				suppressNextBarClickRef.current = false;
				return;
			}
			if (!data || !barData?.timestamp) return;

			const startTime = new Date(barData.timestamp).getTime() / 1000;
			const endTime = barData.bucketEnd;

			onTimeRangeChange(startTime, endTime);
		},
		[data, onTimeRangeChange],
	);

	// Check if we have valid data for the chart
	const hasValidData = data && effectingTimeRange.startTime && effectingTimeRange.endTime && chartData.length >= 2;

	return (
		<Card className="rounded-sm px-2 py-2 shadow-none">
			<Collapsible open={isOpen} onOpenChange={onOpenChange}>
				<div className="flex items-center justify-between">
					<CollapsibleTrigger data-testid="logs-volume-chart-trigger" className="flex items-center gap-2 hover:opacity-80">
						<ChevronDown className={`text-muted-foreground h-4 w-4 transition-transform duration-200 ${isOpen ? "" : "-rotate-90"}`} />
						<span className="text-muted-foreground text-sm font-medium">{t("dashboard.charts.requestVolume")}</span>
					</CollapsibleTrigger>
					<div className="mr-2 flex items-center gap-4">
						{isOpen && (
							<div className="flex items-center gap-3 text-xs">
								<span className="flex items-center gap-1.5">
									<span className="bg-chart-success h-2 w-2 rounded-full" />
									<span className="text-muted-foreground">{t("labels.success")}</span>
								</span>
								<span className="flex items-center gap-1.5">
									<span className="bg-chart-error h-2 w-2 rounded-full" />
									<span className="text-muted-foreground">{t("labels.error")}</span>
								</span>
								<span className="flex items-center gap-1.5">
									<span className="bg-chart-neutral h-2 w-2 rounded-full" />
									<span className="text-muted-foreground">{t("labels.cancelled")}</span>
								</span>
							</div>
						)}
						{isZoomed && onResetZoom && (
							<button
								data-testid="logs-volume-chart-reset-zoom"
								onClick={onResetZoom}
								className="text-muted-foreground hover:text-foreground flex items-center gap-1 text-xs transition-colors"
							>
								<RotateCcw className="h-3 w-3" />
								{t("logs.resetZoom")}
							</button>
						)}
					</div>
				</div>
				<CollapsibleContent className="data-[state=closed]:animate-collapse-up data-[state=open]:animate-collapse-down overflow-hidden">
					<div className="mt-2 h-32 select-none">
						{loading ? (
							<Skeleton className="h-full w-full" />
						) : hasValidData ? (
							<ChartErrorBoundary resetKey={`${effectingTimeRange.startTime}-${effectingTimeRange.endTime}-${chartData.length}`}>
								<ResponsiveContainer width="100%" height="100%" initialDimension={{ width: 1, height: 1 }}>
									<BarChart
										data={chartData}
										margin={{ top: 6, right: 4, left: 12, bottom: 0 }}
										onMouseDown={handleMouseDown}
										onMouseMove={handleMouseMove}
										onMouseUp={handleMouseUp}
										onMouseLeave={handleMouseUp}
										barCategoryGap={1}
									>
										<CartesianGrid strokeDasharray="3 3" vertical={false} className="stroke-zinc-200 dark:stroke-zinc-700" />
										<XAxis
											dataKey="index"
											type="number"
											domain={[-0.5, chartData.length - 0.5]}
											tick={{ fontSize: 11, className: "fill-zinc-500", dy: 5 }}
											tickLine={true}
											axisLine={false}
											tickFormatter={(idx) => chartData[Math.round(idx)]?.formattedTime || ""}
											interval="preserveStartEnd"
										/>
										<YAxis
											tick={{ fontSize: 11, className: "fill-zinc-500" }}
											tickLine={false}
											axisLine={false}
											width={40}
											tickFormatter={(v) => formatRequest(v)}
											domain={[0, (dataMax: number) => Math.max(dataMax, 5)]}
											allowDataOverflow={false}
										/>
										<Tooltip content={<CustomTooltip />} cursor={{ fill: "#8c8c8f", fillOpacity: 0.15 }} />
										<CappedBarStack buckets={chartData.length}>
											<Bar
												dataKey="success"
												barSize={30}
												fill={CHART_COLORS.success}
												fillOpacity={0.7}
												cursor="pointer"
												onClick={(data) => handleBarClick(data?.payload as LogVolumeDataPoint | undefined)}
											/>
											<Bar
												dataKey="error"
												fill={CHART_COLORS.error}
												barSize={30}
												fillOpacity={0.7}
												cursor="pointer"
												onClick={(data) => handleBarClick(data?.payload as LogVolumeDataPoint | undefined)}
											/>
											<Bar
												dataKey="cancelled"
												fill={CHART_COLORS.cancelled}
												barSize={30}
												fillOpacity={0.75}
												cursor="pointer"
												onClick={(data) => handleBarClick(data?.payload as LogVolumeDataPoint | undefined)}
											/>
										</CappedBarStack>
										{refAreaLeft !== null && refAreaRight !== null && chartData[refAreaLeft] && chartData[refAreaRight] && (
											<ReferenceArea x1={refAreaLeft} x2={refAreaRight} strokeOpacity={0.3} fill="#6366f1" fillOpacity={0.2} />
										)}
									</BarChart>
								</ResponsiveContainer>
							</ChartErrorBoundary>
						) : (
							<EmptyChart />
						)}
					</div>
				</CollapsibleContent>
			</Collapsible>
		</Card>
	);
}