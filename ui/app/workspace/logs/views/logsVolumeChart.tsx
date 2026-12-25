import { useTranslation } from "react-i18next";
import { Card } from "@/components/ui/card";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Skeleton } from "@/components/ui/skeleton";
import type { LogsHistogramResponse, MCPHistogramResponse } from "@/lib/types/logs";
import { ChevronDown, RotateCcw } from "lucide-react";
import { OptionalChunk } from "@/components/ui/lazyMount";
import { lazy } from "react";

// Lazy-load the Recharts canvas so logs pages render their first paint without waiting for Recharts.
const LogsVolumeChartCanvas = lazy(() => import("./logsVolumeChartCanvas"));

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
						{isOpen && (
							<OptionalChunk fallback={<Skeleton className="h-full w-full" />}>
								<LogsVolumeChartCanvas
									data={data}
									loading={loading}
									onTimeRangeChange={onTimeRangeChange}
									startTime={startTime}
									endTime={endTime}
									period={period}
								/>
							</OptionalChunk>
						)}
					</div>
				</CollapsibleContent>
			</Collapsible>
		</Card>
	);
}