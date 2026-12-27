import {
	buildPinStyle,
	type ColumnConfigEntry,
	DraggableColumnHeader,
	PIN_SHADOW_LEFT,
	PIN_SHADOW_RIGHT,
	useHeaderCellRefs,
	usePinOffsets,
} from "@/components/table";
import { Button } from "@/components/ui/button";
import { ComboboxSelect, type ComboboxSelectOption } from "@/components/ui/combobox";
import { Table, TableBody, TableCell, TableRow } from "@/components/ui/table";
import { DEFAULT_PAGE_SIZE_OPTIONS, useTablePageSizePreference } from "@/lib/hooks/useTablePageSizePreference";
import { getLocale } from "@/lib/i18n";
import type { DisplayLogEntry, LogEntry, Pagination } from "@/lib/types/logs";
import { cn } from "@/lib/utils";
import type { ColumnOrderState, ColumnPinningState, Row, TableMeta, VisibilityState } from "@tanstack/react-table";
import { ColumnDef, flexRender, getCoreRowModel, SortingState, useReactTable } from "@tanstack/react-table";
import { ChevronLeft, ChevronRight, Loader2, RefreshCw } from "lucide-react";
import { memo, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

// Fixed content height for every body cell: 32px here plus the cell's py-1.5
// makes every body row exactly 44px, whatever it holds. It is a single-column
// grid rather than a flex row so cells lay out horizontally exactly as they did
// when they were direct children of the cell — the column track is
// minmax(0,1fr), so truncation still kicks in at the same width.
const ROW_CONTENT_HEIGHT = "h-[32px]";

interface LogsTableRowProps {
	row: Row<LogEntry>;
	log: LogEntry;
	columns: ColumnDef<LogEntry>[];
	columnOrder: ColumnOrderState;
	columnVisibility: VisibilityState;
	columnPinning: ColumnPinningState;
	pinOffsets: Map<string, number>;
	lastLeftPinId: string | undefined;
	firstRightPinId: string | undefined;
	tableMeta: TableMeta<LogEntry> | undefined;
	onCellClick: (log: LogEntry, columnId: string) => void;
}

function areLogsRowPropsEqual(prev: LogsTableRowProps, next: LogsTableRowProps): boolean {
	return (
		prev.log === next.log &&
		prev.columns === next.columns &&
		prev.columnOrder === next.columnOrder &&
		prev.columnVisibility === next.columnVisibility &&
		prev.columnPinning === next.columnPinning &&
		prev.pinOffsets === next.pinOffsets &&
		prev.lastLeftPinId === next.lastLeftPinId &&
		prev.firstRightPinId === next.firstRightPinId &&
		prev.tableMeta === next.tableMeta &&
		prev.onCellClick === next.onCellClick
	);
}

const LogsTableRow = memo(function LogsTableRow({ row, log, pinOffsets, lastLeftPinId, firstRightPinId, onCellClick }: LogsTableRowProps) {
	const display = log as DisplayLogEntry;
	return (
		<TableRow className={cn("hover:bg-muted/50 group/table-row min-h-[40px] cursor-pointer", display.__chainChild && "bg-muted/30")}>
			{row.getVisibleCells().map((cell, cellIndex) => {
				const pinned = cell.column.getIsPinned();
				const size = cell.column.getSize();
				// The nesting marker on a child row is an inset shadow on the
				// leading cell rather than a border on the row: a real border
				// takes width from the first cell and shifts the whole row's
				// content sideways as it expands. Session members are blue and
				// chain rows grey, so the kind reads even with the expand
				// column scrolled away; a chain under a session member is wider.
				const nestingMarker =
					display.__chainChild && cellIndex === 0
						? display.__rowKind === "session-member"
							? "shadow-[inset_2px_0_0_0_#93c5fd] dark:shadow-[inset_2px_0_0_0_#1d4ed8]"
							: display.__depth === 2
								? "shadow-[inset_4px_0_0_0_#a1a1aa] dark:shadow-[inset_4px_0_0_0_#71717a]"
								: "shadow-[inset_2px_0_0_0_#d4d4d8] dark:shadow-[inset_2px_0_0_0_#52525b]"
						: undefined;
				return (
					<TableCell
						onClick={() => onCellClick(log, cell.column.id)}
						key={cell.id}
						style={{
							width: size,
							minWidth: size,
							maxWidth: size,
							...buildPinStyle(cell.column, pinOffsets),
						}}
						className={cn(
							"py-1.5 align-middle",
							// The expander's control fills its cell and lays out its own
							// padding, and the tree lines it draws are positioned against
							// the cell's full height so they meet across rows.
							cell.column.id === "expand" ? "relative px-0 py-0" : undefined,
							pinned && "bg-card",
							cell.column.id === lastLeftPinId && PIN_SHADOW_LEFT,
							cell.column.id === firstRightPinId && PIN_SHADOW_RIGHT,
							"group-hover/table-row:bg-[#f7f7f7] dark:group-hover/table-row:bg-[#232327]",
							nestingMarker,
						)}
					>
						{/* The status bar draws itself against the cell box and
						    deliberately overflows the cell's padding, so it keeps
						    rendering unwrapped. Everything else goes in a
						    fixed-height box, so a row is the same height whatever
						    it holds and expanding a group never pushes the table
						    around. */}
						{cell.column.id === "status" ? (
							flexRender(cell.column.columnDef.cell, cell.getContext())
						) : (
							<div className={cn("relative grid grid-cols-[minmax(0,1fr)] items-center overflow-hidden", ROW_CONTENT_HEIGHT)}>
								{flexRender(cell.column.columnDef.cell, cell.getContext())}
							</div>
						)}
					</TableCell>
				);
			})}
		</TableRow>
	);
}, areLogsRowPropsEqual);

interface DataTableProps {
	columns: ColumnDef<LogEntry>[];
	data: LogEntry[];
	totalItems: number;
	pagination: Pagination;
	onPaginationChange: (pagination: Pagination) => void;
	onRowClick?: (log: LogEntry, columnId: string) => void;
	polling: boolean;
	loading?: boolean;
	onRefresh: () => void;
	/** Column config — computed by the parent via useColumnConfig */
	columnEntries: ColumnConfigEntry[];
	columnOrder: ColumnOrderState;
	columnVisibility: VisibilityState;
	columnPinning: ColumnPinningState;
	onToggleColumnVisibility: (id: string) => void;
	onTogglePin: (id: string, side: "left" | "right") => void;
	onReorderColumns: (entries: ColumnConfigEntry[]) => void;
	/** Table meta consumed by the expand column in grouped view */
	tableMeta?: TableMeta<LogEntry>;
}

export function LogsDataTable({
	columns,
	data,
	totalItems,
	pagination,
	onPaginationChange,
	onRowClick,
	polling,
	loading,
	onRefresh,
	columnEntries,
	columnOrder,
	columnVisibility,
	columnPinning,
	onToggleColumnVisibility,
	onTogglePin,
	onReorderColumns,
	tableMeta,
}: DataTableProps) {
	const { t } = useTranslation("observability");
	const [sorting, setSorting] = useState<SortingState>([{ id: pagination.sort_by, desc: pagination.order === "desc" }]);
	const [pageSizePref, setPageSizePref, pageSizeHydrated] = useTablePageSizePreference("bifrost.logs.pageSize");

	const fixedColumnIds = useMemo(() => new Set<string>(["expand", "actions"]), []);

	// Measure actual header cell widths for pixel-perfect pin offsets
	const { headerCellRefs, setHeaderCellRef } = useHeaderCellRefs();
	const pinOffsets = usePinOffsets(headerCellRefs, columnPinning);

	// Shadow on the edge of pinned groups
	const lastLeftPinId = columnPinning.left?.at(-1);
	const firstRightPinId = columnPinning.right?.at(0);

	// Handle native drag-and-drop reorder
	const handleColumnDrop = useCallback(
		(draggedId: string, targetId: string) => {
			const newEntries = [...columnEntries];
			const draggedIdx = newEntries.findIndex((e) => e.id === draggedId);
			const targetIdx = newEntries.findIndex((e) => e.id === targetId);
			if (draggedIdx === -1 || targetIdx === -1) return;
			const [moved] = newEntries.splice(draggedIdx, 1);
			newEntries.splice(targetIdx, 0, moved);
			onReorderColumns(newEntries);
		},
		[columnEntries, onReorderColumns],
	);

	// Refs to avoid stale closures in the page size effect and row click handler
	const paginationRef = useRef(pagination);
	const onPaginationChangeRef = useRef(onPaginationChange);
	const onRowClickRef = useRef(onRowClick);
	paginationRef.current = pagination;
	onPaginationChangeRef.current = onPaginationChange;
	onRowClickRef.current = onRowClick;

	const handleCellClick = useCallback((log: LogEntry, columnId: string) => {
		onRowClickRef.current?.(log, columnId);
	}, []);

	// Apply the page-size preference as the `limit` query param. Wait until the
	// localStorage value has hydrated — writing the pre-hydration default would
	// clobber an explicit `limit` already present in the URL (nuqs clears the
	// default from the URL), causing the param to flip-flop across refreshes.
	useEffect(() => {
		if (!pageSizeHydrated) return;
		if (paginationRef.current.limit !== pageSizePref) {
			onPaginationChangeRef.current({
				...paginationRef.current,
				limit: pageSizePref,
				offset: 0,
			});
		}
	}, [pageSizePref, pageSizeHydrated]);

	const pageSizeOptions = useMemo<ComboboxSelectOption[]>(
		() => DEFAULT_PAGE_SIZE_OPTIONS.map((size) => ({ label: String(size), value: String(size) })),
		[],
	);

	const handlePageSizeChange = useCallback(
		(value: string | null) => {
			if (!value) return;
			const next = Number(value);
			setPageSizePref(next);
			onPaginationChange({ ...pagination, limit: next, offset: 0 });
		},
		[onPaginationChange, pagination, setPageSizePref],
	);

	const handleSortingChange = (updaterOrValue: SortingState | ((old: SortingState) => SortingState)) => {
		const newSorting = typeof updaterOrValue === "function" ? updaterOrValue(sorting) : updaterOrValue;
		setSorting(newSorting);
		if (newSorting.length > 0) {
			const { id, desc } = newSorting[0];
			onPaginationChange({
				...pagination,
				sort_by: id as "timestamp" | "latency" | "tokens" | "cost",
				order: desc ? "desc" : "asc",
			});
		}
	};

	const table = useReactTable({
		data,
		columns,
		// A log can appear both as its own row and inside an expanded chain or session, so the
		// expansion kind is part of the row id.
		getRowId: (row) => {
			const kind = (row as DisplayLogEntry).__rowKind;
			return kind ? `${kind}:${row.id}` : row.id;
		},
		getCoreRowModel: getCoreRowModel(),
		manualPagination: true,
		manualSorting: true,
		manualFiltering: true,
		pageCount: Math.ceil(totalItems / pagination.limit),
		state: {
			sorting,
			columnOrder,
			columnVisibility,
			columnPinning,
		},
		onSortingChange: handleSortingChange,
		meta: tableMeta,
	});

	const hasItems = totalItems > 0;
	const currentPage = hasItems ? Math.floor(pagination.offset / pagination.limit) + 1 : 0;
	const totalPages = hasItems ? Math.ceil(totalItems / pagination.limit) : 0;
	const startItem = hasItems ? pagination.offset + 1 : 0;
	const endItem = hasItems ? Math.min(pagination.offset + pagination.limit, totalItems) : 0;

	const goToPage = (page: number) => {
		const newOffset = (page - 1) * pagination.limit;
		onPaginationChange({
			...pagination,
			offset: newOffset,
		});
	};

	return (
		<div className="flex h-full flex-col gap-2">
			<div className="min-h-0 flex-1 overflow-hidden rounded-sm border">
				<Table containerClassName="@container/logs-table h-full overflow-auto" data-testid="logs-table">
					<thead className={cn("[&_tr]:border-b px-2 sticky top-0 z-10 bg-[#f9f9f9] dark:bg-[#27272a]")}>
						{table.getHeaderGroups().map((headerGroup) => (
							<tr
								key={headerGroup.id}
								className="hover:bg-muted/50 dark:hover:bg-muted/75 data-[state=selected]:bg-muted border-b transition-colors"
							>
								{headerGroup.headers.map((header) => (
									<DraggableColumnHeader
										key={header.id}
										header={header}
										isConfigurable={!fixedColumnIds.has(header.column.id)}
										pinStyle={buildPinStyle(header.column, pinOffsets)}
										pinnedHeaderClassName="bg-[#f9f9f9] dark:bg-[#27272a]"
										className={cn(
											header.column.id === lastLeftPinId && PIN_SHADOW_LEFT,
											header.column.id === firstRightPinId && PIN_SHADOW_RIGHT,
										)}
										onHide={onToggleColumnVisibility}
										onPin={onTogglePin}
										onDrop={handleColumnDrop}
										cellRef={setHeaderCellRef(header.column.id)}
									/>
								))}
							</tr>
						))}
					</thead>
					<TableBody>
						<TableRow className="hover:bg-transparent">
							<TableCell colSpan={columns.length} className="h-12 text-center">
								{/* The row spans the whole scrollable table, so centring within it lands
								    off to the right; sticking to the visible width keeps it in view. */}
								<div
									className="text-muted-foreground sticky left-4 flex w-[calc(100cqw-2rem)] items-center justify-center gap-2 text-sm"
									data-testid="logs-table-status-row"
								>
									{loading ? (
										<>
											<RefreshCw className="h-4 w-4 animate-spin" />
											{t("logs.loading")}
										</>
									) : polling ? (
										<>
											<RefreshCw className="h-4 w-4 animate-spin" />
											{t("logs.waitingForNew")}
										</>
									) : (
										<Button
											type="button"
											onClick={onRefresh}
											data-testid="logs-table-refresh-btn"
											className="hover:text-foreground inline-flex items-center gap-1.5 transition-colors"
											variant={"ghost"}
										>
											{loading ? <Loader2 className="h-4 w-4 animate-spin" /> : <RefreshCw className="h-4 w-4" />}
											{t("labels.refresh")}
										</Button>
									)}
								</div>
							</TableCell>
						</TableRow>
						{table.getRowModel().rows.length ? (
							table
								.getRowModel()
								.rows.map((row) => (
									<LogsTableRow
										key={row.id}
										row={row}
										log={row.original}
										columns={columns}
										columnOrder={columnOrder}
										columnVisibility={columnVisibility}
										columnPinning={columnPinning}
										pinOffsets={pinOffsets}
										lastLeftPinId={lastLeftPinId}
										firstRightPinId={firstRightPinId}
										tableMeta={tableMeta}
										onCellClick={handleCellClick}
									/>
								))
						) : loading ? null : (
							<TableRow>
								<TableCell colSpan={columns.length} className="h-24 text-center">
									{t("mcpLogs.noResults")}
								</TableCell>
							</TableRow>
						)}
					</TableBody>
				</Table>
			</div>

			{/* Pagination Footer */}
			<div className="flex shrink-0 items-center justify-between text-xs" data-testid="pagination">
				<div className="text-muted-foreground flex items-center gap-2">
					{t("logs.entryRange", {
						start: startItem.toLocaleString(getLocale()),
						end: endItem.toLocaleString(getLocale()),
						total: totalItems.toLocaleString(getLocale()),
					})}
				</div>

				<div className="flex items-center gap-3">
					<div className="flex items-center gap-1.5">
						<span className="text-muted-foreground">{t("logs.rowsPerPage")}</span>
						<ComboboxSelect
							options={pageSizeOptions}
							value={String(pageSizePref)}
							onValueChange={handlePageSizeChange}
							disableSearch
							hideClear
							className="h-7 w-fit gap-1 text-xs"
							aria-label={t("logs.rowsPerPage")}
							data-testid="page-size-select"
						/>
					</div>

					<div className="flex items-center gap-2">
						<Button
							variant="ghost"
							size="sm"
							onClick={() => goToPage(currentPage - 1)}
							disabled={currentPage <= 1}
							data-testid="prev-page"
							aria-label={t("labels.previousPage")}
						>
							<ChevronLeft className="size-3" />
						</Button>

						<div className="flex items-center gap-1">
							<span>{t("logs.pageRange", { page: currentPage, total: totalPages })}</span>
						</div>

						<Button
							variant="ghost"
							size="sm"
							onClick={() => goToPage(currentPage + 1)}
							disabled={totalPages === 0 || currentPage >= totalPages}
							data-testid="next-page"
							aria-label={t("labels.nextPage")}
						>
							<ChevronRight className="size-3" />
						</Button>
					</div>
				</div>
			</div>
		</div>
	);
}