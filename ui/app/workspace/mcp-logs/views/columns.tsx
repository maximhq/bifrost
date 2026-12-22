import { useRelativeTimeTick } from "@/lib/hooks/useRelativeTimeTick";
import { getMCPLogPresentation, getMCPArgumentPreview, getMCPReadKind } from "@/lib/utils/mcpLogPresentation";
import { AttributionCell } from "@/components/logAttributionCell";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdownMenu";
import { TruncatedLabel } from "@/components/ui/truncatedLabel";
import { mapAppToClientApp, mapUserAgentToApp, MCPStatus, MCPStatuses, StatusBarColors } from "@/lib/constants/logs";
import type { MCPToolLogEntry } from "@/lib/types/logs";
import { ColumnDef, Row } from "@tanstack/react-table";
import { format, formatDistanceToNow, isValid } from "date-fns";
import { ArrowUpDown, MoreHorizontal, Trash2 } from "lucide-react";
import type { TFunction } from "i18next";
import { memo, useMemo } from "react";
import { useTranslation } from "react-i18next";
import { getLocale } from "@/lib/i18n";
import { dateFnsLocale } from "@/lib/i18n/dateLocale";

const MCPLogTimeCell = memo(function MCPLogTimeCell({ timestamp }: { timestamp?: string | null }) {
	const { t, i18n: activeI18n } = useTranslation("observability");
	// Keyed on the resolved locale, not the language code, so the text follows the date-fns
	// locale once its chunk arrives.
	const locale = dateFnsLocale(activeI18n.resolvedLanguage ?? getLocale());
	const date = useMemo(() => {
		if (!timestamp) return null;
		const d = new Date(timestamp);
		return isValid(d) ? d : null;
	}, [timestamp]);
	const displayTime = useMemo(() => (date ? format(date, "MMM dd  HH:mm:ss", { locale }) : null), [date, locale]);
	// Re-renders this cell on the shared tick so the relative time stays current.
	useRelativeTimeTick();
	const formatted = date && displayTime ? { displayTime, relative: formatDistanceToNow(date, { addSuffix: true, locale }) } : null;

	if (!formatted) {
		return <div className="truncate text-xs">{t("mcpLogs.detail.invalidDate")}</div>;
	}
	return (
		<div className="flex flex-col leading-tight">
			<span className="font-mono text-xs tabular-nums">{formatted.displayTime}</span>
			<span className="text-muted-foreground text-[10.5px] tabular-nums">{formatted.relative}</span>
		</div>
	);
});

// Helper function to validate status and return a safe Status value
const getValidatedStatus = (status: string): MCPStatus => {
	// Check if status is a valid MCP status
	if (MCPStatuses.includes(status as MCPStatus)) {
		return status as MCPStatus;
	}
	if (status === "unknown") return "cancelled";
	// Fallback to "processing" for unknown statuses
	return "processing";
};

export const createMCPColumns = (
	handleDelete: (log: MCPToolLogEntry) => Promise<void>,
	hasDeleteAccess: boolean,
	customAppIcons: Record<string, string> = {},
	t: TFunction<"observability"> = ((k: string) => k) as TFunction<"observability">,
): ColumnDef<MCPToolLogEntry>[] => {
	// Per-row memo caches scoped to this column set (which already tracks `t`),
	// avoiding 3x getMCPLogPresentation and repeated JSON.parse calls across cells.
	const presentationCache = new WeakMap<MCPToolLogEntry, ReturnType<typeof getMCPLogPresentation>>();
	const argumentPreviewCache = new WeakMap<MCPToolLogEntry, string | undefined>();
	const getPresentation = (log: MCPToolLogEntry) => {
		let cached = presentationCache.get(log);
		if (!cached) {
			cached = getMCPLogPresentation(log, t);
			presentationCache.set(log, cached);
		}
		return cached;
	};
	const getArgumentPreview = (log: MCPToolLogEntry) => {
		if (argumentPreviewCache.has(log)) return argumentPreviewCache.get(log);
		const preview = getMCPArgumentPreview(log);
		argumentPreviewCache.set(log, preview);
		return preview;
	};

	return [
		{
			accessorKey: "status",
			header: "",
			size: 8,
			maxSize: 8,
			cell: ({ row }) => {
				const status = getValidatedStatus(row.original.status);
				const presentation = getPresentation(row.original);
				return (
					<div
						title={presentation.label}
						aria-label={presentation.label}
						className={`h-full min-h-[24px] w-1 rounded-sm ${presentation.approved ? "bg-blue-500" : StatusBarColors[status]}`}
					/>
				);
			},
		},
		{
			accessorKey: "timestamp",
			header: ({ column }) => (
				<Button variant="ghost" onClick={() => column.toggleSorting(column.getIsSorted() === "asc")}>
					{t("labels.time")}
					<ArrowUpDown className="ml-2 h-4 w-4" />
				</Button>
			),
			size: 130,
			cell: ({ row }) => <MCPLogTimeCell timestamp={row.original.timestamp} />,
		},
		{
			accessorKey: "tool_name",
			header: t("labels.toolName"),
			size: 300,
			cell: ({ row }) => {
				const toolName = row.getValue("tool_name") as string;
				const presentation = getPresentation(row.original);
				const preview = getArgumentPreview(row.original);
				const readKind = getMCPReadKind(row.original);
				return (
					<div className="flex min-w-0 flex-col leading-tight">
						<div className="flex min-w-0 items-center gap-1.5">
							{readKind && (
								<Badge variant="outline" className="shrink-0 px-1 py-0 text-[10px]" data-testid="mcp-log-read-kind">
									{readKind === "Prompt" ? t("mcpLogs.detail.readKindPrompt") : t("mcpLogs.detail.readKindResource")}
								</Badge>
							)}
							<span className="truncate font-mono text-xs">{toolName}</span>
						</div>
						{preview && (
							<span className="text-muted-foreground truncate text-[10.5px]" title={preview}>
								{preview}
							</span>
						)}
						<span title={presentation.description} className="text-muted-foreground truncate text-[10.5px]">
							{presentation.label}
						</span>
					</div>
				);
			},
		},
		{
			accessorKey: "source",
			header: t("labels.source"),
			size: 90,
			cell: ({ row }) => <Badge variant="secondary">{row.original.source === "native" ? t("mcpLogs.native") : "MCP"}</Badge>,
		},
		{
			accessorKey: "server_label",
			header: t("labels.server"),
			size: 150,
			cell: ({ row }) => {
				const serverLabel = row.original.source === "native" ? t("mcpLogs.local") : (row.getValue("server_label") as string);
				return serverLabel ? (
					<Badge variant="secondary" className="font-mono">
						{serverLabel}
					</Badge>
				) : (
					<span className="text-muted-foreground">-</span>
				);
			},
		},
		{
			id: "app",
			accessorKey: "app",
			header: t("labels.app"),
			size: 140,
			cell: ({ row }) => {
				const appKey = row.original.app || row.original.app_key;
				const app = appKey ? mapAppToClientApp(appKey) : mapUserAgentToApp(row.original.user_agent);
				const icon = appKey ? customAppIcons[appKey] || app.icon : app.icon;
				const userAgent = row.original.user_agent;
				return (
					<div className="flex min-w-0 items-center gap-2">
						{icon ? (
							<img
								src={icon}
								alt={app.name}
								title={userAgent || undefined}
								width={20}
								height={20}
								loading="lazy"
								decoding="async"
								className="shrink-0"
							/>
						) : null}
						<TruncatedLabel
							className="text-[12px]"
							tooltipSide="top"
							tooltip={
								<div className="flex max-w-xs flex-col gap-0.5">
									<span>{app.name}</span>
									{userAgent ? <span className="text-muted-foreground font-mono text-[11px] break-all">{userAgent}</span> : null}
								</div>
							}
						>
							{app.name}
						</TruncatedLabel>
					</div>
				);
			},
		},
		{
			accessorKey: "latency",
			header: ({ column }) => (
				<Button variant="ghost" onClick={() => column.toggleSorting(column.getIsSorted() === "asc")}>
					{t("labels.latency")}
					<ArrowUpDown className="ml-2 h-4 w-4" />
				</Button>
			),
			size: 120,
			cell: ({ row }) => {
				const presentation = getPresentation(row.original);
				const latency = presentation.policy ? presentation.inspectionDuration : (row.original.latency ?? presentation.observedDuration);
				return (
					<div className="flex min-w-0 flex-col pl-4 leading-tight" title={presentation.description}>
						<TruncatedLabel className="font-mono text-xs tabular-nums">
							{latency != null
								? `${latency.toLocaleString(getLocale())}ms`
								: presentation.inspectionDuration != null
									? `${presentation.inspectionDuration}ms`
									: t("mcpLogs.notRecorded")}
						</TruncatedLabel>
						<TruncatedLabel className="text-muted-foreground text-[10.5px]">{presentation.durationLabel}</TruncatedLabel>{" "}
					</div>
				);
			},
		},
		{
			accessorKey: "cost",
			header: t("labels.cost"),
			size: 120,
			cell: ({ row }) => {
				const cost = row.original.cost;
				const isValidNumber = typeof cost === "number" && Number.isFinite(cost);
				return <div className="font-mono text-sm">{isValidNumber ? `${cost.toFixed(4)}` : t("labels.nA")}</div>;
			},
		},
		{
			id: "virtual_key",
			header: t("labels.virtualKey"),
			size: 170,
			cell: ({ row }) => {
				const value = row.original.virtual_key?.name ?? row.original.virtual_key_name ?? row.original.virtual_key_id;
				return <div className="max-w-[180px] truncate font-mono text-xs">{value || "-"}</div>;
			},
		},
		{
			id: "user",
			header: t("labels.user"),
			size: 150,
			cell: ({ row }) => <AttributionCell name={row.original.user_name} id={row.original.user_id} />,
		},
		{
			id: "team",
			header: t("labels.team"),
			size: 150,
			cell: ({ row }) => (
				<AttributionCell
					names={row.original.team_names}
					name={row.original.team_name}
					ids={row.original.team_ids}
					id={row.original.team_id}
				/>
			),
		},
		{
			id: "customer",
			header: t("labels.customer"),
			size: 150,
			cell: ({ row }) => (
				<AttributionCell
					names={row.original.customer_names}
					name={row.original.customer_name}
					ids={row.original.customer_ids}
					id={row.original.customer_id}
				/>
			),
		},
		{
			id: "business_unit",
			header: t("labels.businessUnit"),
			size: 150,
			cell: ({ row }) => (
				<AttributionCell
					names={row.original.business_unit_names}
					name={row.original.business_unit_name}
					ids={row.original.business_unit_ids}
					id={row.original.business_unit_id}
				/>
			),
		},
		{
			id: "project",
			header: t("labels.project"),
			size: 150,
			cell: ({ row }) => <AttributionCell name={row.original.project_name} id={row.original.project_id} />,
		},
		{
			id: "device",
			header: t("labels.device"),
			size: 150,
			cell: ({ row }) => <AttributionCell name={undefined} id={row.original.device_id} />,
		},
		...(hasDeleteAccess
			? [
					{
						id: "actions",
						header: "",
						size: 56,
						cell: ({ row }: { row: Row<MCPToolLogEntry> }) => {
							const log = row.original;
							return (
								<div className="flex justify-center">
									<DropdownMenu>
										<DropdownMenuTrigger asChild onClick={(event) => event.stopPropagation()}>
											<Button
												variant="ghost"
												size="icon"
												data-testid="log-actions-btn"
												aria-label={t("mcpLogs.logActions")}
												className="h-7 w-7"
											>
												<MoreHorizontal className="h-4 w-4" />
											</Button>
										</DropdownMenuTrigger>
										<DropdownMenuContent align="end">
											<DropdownMenuItem
												variant="destructive"
												className="cursor-pointer"
												data-testid="log-delete-btn"
												onClick={(event) => {
													event.stopPropagation();
													void handleDelete(log);
												}}
											>
												<Trash2 className="h-4 w-4" />
												{t("labels.delete")}
											</DropdownMenuItem>
										</DropdownMenuContent>
									</DropdownMenu>
								</div>
							);
						},
					},
				]
			: []),
	];
};