import {
	buildPinStyle,
	type ColumnConfigEntry,
	DraggableColumnHeader,
	PIN_SHADOW_LEFT,
	PIN_SHADOW_RIGHT,
	useHeaderCellRefs,
	usePinOffsets,
	visiblePinning,
} from "@/components/table";
import { Button } from "@/components/ui/button";
import { ComboboxSelect, type ComboboxSelectOption } from "@/components/ui/combobox";
import { Table, TableBody, TableCell, TableRow } from "@/components/ui/table";
import { DEFAULT_PAGE_SIZE_OPTIONS, useTablePageSizePreference } from "@/lib/hooks/useTablePageSizePreference";
import { cn } from "@/lib/utils";
import type { ColumnOrderState, ColumnPinningState, VisibilityState } from "@tanstack/react-table";
import { ColumnDef, flexRender, getCoreRowModel, SortingState, useReactTable } from "@tanstack/react-table";
import { ChevronLeft, ChevronRight, Loader2, RefreshCw } from "lucide-react";
import { useCallback, useEffect, useMemo, useRef } from "react";
import { useTranslation } from "react-i18next";
import { getLocale } from "@/lib/i18n";
import { pageOffsets, paginationForSort, storedPageSize } from "../traceTree";

// Fixed content height for every body cell, as in the LLM logs table: 32px plus
// the cell's py-1.5 makes every body row exactly 44px, whatever it holds.
const ROW_CONTENT_HEIGHT = "h-[32px]";

/** The page and sort state the table reads and writes, as the log tables keep it in the URL. */
export interface LogsTablePagination {
	limit: number;
	offset: number;
	sort_by: string;
	order: "asc" | "desc";
}

interface DataTableProps<TData> {
	columns: ColumnDef<TData>[];
	data: TData[];
	getRowId: (row: TData) => string;
	/** Where the rows-per-page choice is remembered, one key per list. */
	pageSizeStorageKey: string;
	/** Prefix of the table's test ids, e.g. "traces". */
	testIdPrefix: string;
	/** The line shown in the status row while the list polls for new rows. */
	waitingLabel: string;
	totalItems: number;
	loading?: boolean;
	/** The list request failed. Rows already loaded stay; with none, the table says so. */
	loadFailed?: boolean;
	pagination: LogsTablePagination;
	/** Whether the URL names the page size. A named page size wins over the stored preference. */
	limitInUrl: boolean;
	/** The endpoint answers a fixed page size: the rows-per-page choice is hidden and never stored. */
	fixedPageSize?: boolean;
	onPaginationChange: (pagination: LogsTablePagination) => void;
	onRowClick?: (row: TData, columnId: string) => void;
	onRefresh?: () => void;
	polling?: boolean;
	/** Column config — computed by the parent via useColumnConfig */
	columnEntries: ColumnConfigEntry[];
	columnOrder: ColumnOrderState;
	columnVisibility: VisibilityState;
	columnPinning: ColumnPinningState;
	onToggleColumnVisibility: (id: string) => void;
	onTogglePin: (id: string, side: "left" | "right") => void;
	onReorderColumns: (entries: ColumnConfigEntry[]) => void;
}

/**
 * The log pages' data table, generic over its rows: a status bar column, fixed 44px rows, sortable
 * and draggable headers, pinning, and the rows-per-page footer. Copied from the relay logs table so
 * every list on the Traces page reads like the other log screens.
 */
export function LogsDataTable<TData>({
	columns,
	data,
	getRowId,
	pageSizeStorageKey,
	testIdPrefix,
	waitingLabel,
	totalItems,
	loading = false,
	loadFailed = false,
	pagination,
	limitInUrl,
	fixedPageSize = false,
	onPaginationChange,
	onRowClick,
	onRefresh,
	polling = false,
	columnEntries,
	columnOrder,
	columnVisibility,
	columnPinning,
	onToggleColumnVisibility,
	onTogglePin,
	onReorderColumns,
}: DataTableProps<TData>) {
	const { t } = useTranslation("observability");
	// Derived from the URL-backed pagination, so browser navigation that restores a sort shows it.
	const sorting = useMemo<SortingState>(
		() => [{ id: pagination.sort_by, desc: pagination.order === "desc" }],
		[pagination.sort_by, pagination.order],
	);
	const [pageSizePref, setPageSizePref, pageSizeHydrated] = useTablePageSizePreference(pageSizeStorageKey);

	const fixedColumnIds = useMemo(() => new Set<string>(["actions", "status"]), []);

	// Measure actual header cell widths for pixel-perfect pin offsets
	const { headerCellRefs, setHeaderCellRef } = useHeaderCellRefs();
	// Only pins that are shown count: a hidden column has no header cell to measure.
	const shownPinning = useMemo(() => visiblePinning(columnPinning, columnVisibility), [columnPinning, columnVisibility]);
	const pinOffsets = usePinOffsets(headerCellRefs, shownPinning);

	// Shadow on the edge of pinned groups
	const lastLeftPinId = shownPinning.left?.at(-1);
	const firstRightPinId = shownPinning.right?.at(0);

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

	// Refs so the page-size effect never closes over a stale pagination or callback.
	const paginationRef = useRef(pagination);
	const onPaginationChangeRef = useRef(onPaginationChange);
	paginationRef.current = pagination;
	onPaginationChangeRef.current = onPaginationChange;

	// Apply the stored page-size preference as the `limit` query param once localStorage loads,
	// unless the URL already names a page size: a shared or reloaded link keeps its page.
	const limitInUrlRef = useRef(limitInUrl);
	limitInUrlRef.current = limitInUrl;
	useEffect(() => {
		if (fixedPageSize) return;
		const limit = storedPageSize({
			hydrated: pageSizeHydrated,
			limitInUrl: limitInUrlRef.current,
			preference: pageSizePref,
			limit: paginationRef.current.limit,
		});
		if (limit !== null) onPaginationChangeRef.current({ ...paginationRef.current, limit });
	}, [pageSizePref, pageSizeHydrated, fixedPageSize]);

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
		if (newSorting.length > 0) {
			const { id, desc } = newSorting[0];
			onPaginationChange(paginationForSort(pagination, id, desc));
		}
	};

	const table = useReactTable({
		data,
		columns,
		getRowId,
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
	});

	const hasItems = totalItems > 0;
	const currentPage = hasItems ? Math.floor(pagination.offset / pagination.limit) + 1 : 0;
	const totalPages = hasItems ? Math.ceil(totalItems / pagination.limit) : 0;
	const startItem = hasItems ? pagination.offset + 1 : 0;
	const endItem = hasItems ? Math.min(pagination.offset + pagination.limit, totalItems) : 0;

	const { previous, next } = pageOffsets({ offset: pagination.offset, limit: pagination.limit, total: totalItems });
	const goToOffset = (offset: number) => onPaginationChange({ ...pagination, offset });

	return (
		<div className="flex min-h-0 flex-1 flex-col gap-2 px-4 pb-2">
			<div className="min-h-0 flex-1 overflow-hidden rounded-md border">
				<Table containerClassName="@container/logs-data-table h-full overflow-auto">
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
									data-testid={`${testIdPrefix}-table-status-row`}
								>
									{loading ? (
										<>
											<RefreshCw className="h-4 w-4 animate-spin" />
											{t("logs.loading")}
										</>
									) : polling ? (
										<>
											<RefreshCw className="h-4 w-4 animate-spin" />
											{waitingLabel}
										</>
									) : (
										<Button
											type="button"
											onClick={onRefresh}
											data-testid={`${testIdPrefix}-table-refresh-btn`}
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
							table.getRowModel().rows.map((row) => (
								<TableRow
									key={row.id}
									data-testid={`${testIdPrefix}-row`}
									data-row-id={row.id}
									className="hover:bg-muted/50 group/table-row min-h-[40px] cursor-pointer"
								>
									{row.getVisibleCells().map((cell) => {
										const pinned = cell.column.getIsPinned();
										const size = cell.column.getSize();
										return (
											<TableCell
												onClick={() => onRowClick?.(row.original, cell.column.id)}
												key={cell.id}
												style={{ width: size, minWidth: size, maxWidth: size, ...buildPinStyle(cell.column, pinOffsets) }}
												className={cn(
													"py-1.5 align-middle",
													pinned && "bg-card",
													cell.column.id === lastLeftPinId && PIN_SHADOW_LEFT,
													cell.column.id === firstRightPinId && PIN_SHADOW_RIGHT,
													"group-hover/table-row:bg-[#f7f7f7] dark:group-hover/table-row:bg-[#232327]",
												)}
											>
												{/* The status bar overflows the cell's padding on purpose, so it stays
												    unwrapped. Everything else sits in a fixed-height box so every row
												    is the same height whatever it holds. */}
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
							))
						) : loading ? null : loadFailed ? (
							<TableRow>
								<TableCell colSpan={columns.length} className="h-24 text-center" data-testid={`${testIdPrefix}-table-load-failed`}>
									<div className="flex flex-col items-center gap-2">
										<span className="text-muted-foreground">{t("tracing.table.loadFailed")}</span>
										{onRefresh && (
											<Button variant="outline" size="sm" data-testid={`${testIdPrefix}-table-retry-btn`} onClick={onRefresh}>
												{t("retry", { ns: "common" })}
											</Button>
										)}
									</div>
								</TableCell>
							</TableRow>
						) : (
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
			<div className="flex shrink-0 items-center justify-between text-xs" data-testid={`${testIdPrefix}-pagination`}>
				<div className="text-muted-foreground flex items-center gap-2">
					{t("logs.entryRange", {
						start: startItem.toLocaleString(getLocale()),
						end: endItem.toLocaleString(getLocale()),
						total: totalItems.toLocaleString(getLocale()),
					})}
				</div>

				<div className="flex items-center gap-3">
					{!fixedPageSize && (
						<div className="flex items-center gap-1.5">
							<span className="text-muted-foreground">{t("logs.rowsPerPage")}</span>
							<ComboboxSelect
								options={pageSizeOptions}
								value={String(pagination.limit)}
								onValueChange={handlePageSizeChange}
								disableSearch
								hideClear
								className="h-7 w-fit gap-1 text-xs"
								aria-label={t("logs.rowsPerPage")}
								data-testid={`${testIdPrefix}-page-size-select`}
							/>
						</div>
					)}

					<div className="flex items-center gap-2">
						<Button
							variant="ghost"
							size="sm"
							onClick={() => previous !== null && goToOffset(previous)}
							disabled={previous === null}
							data-testid={`${testIdPrefix}-prev-page`}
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
							onClick={() => next !== null && goToOffset(next)}
							disabled={next === null}
							data-testid={`${testIdPrefix}-next-page`}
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