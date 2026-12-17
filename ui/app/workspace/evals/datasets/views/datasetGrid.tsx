import { useToast } from "@/hooks/use-toast";
import {
	getErrorMessage,
	useAddEvalDatasetRowsMutation,
	useDeleteEvalDatasetRowsMutation,
	useEditEvalDatasetCellsMutation,
	useLazyGetEvalDatasetRowsQuery,
} from "@/lib/store";
import type { DatasetColumn, DatasetRow, DatasetVersionColumn } from "@/lib/types/evalDatasets";
import {
	type CellArray,
	CompactSelection,
	DataEditor,
	type DataEditorRef,
	type EditListItem,
	type GridCell,
	GridCellKind,
	type GridColumn,
	type GridKeyEventArgs,
	type GridSelection,
	type Item,
	type Rectangle,
	type Theme,
} from "@maximai/glide-data-grid";
import "@maximai/glide-data-grid/dist/index.css";
import { Button } from "@/components/ui/button";
import { Plus } from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { useTranslation } from "react-i18next";
import { fileCell, fileCellRenderer } from "./datasetFileCell";
import { jsonCell, jsonCellRenderer } from "./datasetJsonCell";
import {
	type CellChange,
	deleteInChunks,
	dropUnchangedEdits,
	insertAddedRows,
	isStructuredColumn,
	loadInBatches,
	mergePageRows,
	dropRowsFrom,
	visibleTotal,
	onlyPlaceholders,
	pagesCovering,
	pagesHolding,
	planCellEdits,
	deleteTargetRemoved,
	pasteTargetRemoved,
	planPaste,
	previousCells,
	rangeLoaded,
	readAfterLoad,
	removeAt,
	removalMovesRows,
	renameRowIds,
	type RowCellPatch,
	selectedLoadedRowIds,
	selectedRowIds,
	savedRowIndex,
	sendInChunks,
	totalAfterRemoval,
	UndoHistory,
	withoutRows,
} from "./datasetUtils";

// Rows are read a page at a time, by row position, as Maxim's datasheet does.
const PAGE_SIZE = 100;
// How many pages are read at once when a range spans several.
const MAX_CONCURRENT_PAGES = 3;
// A row the user just added, shown before the server has given it an ID.
const PENDING_ROW = "pending-";
const DEFAULT_COLUMN_WIDTH = 300;
// The same row and header heights as Maxim's datasheet.
const ROW_HEIGHT = 45;
const HEADER_HEIGHT = 36;
// The most rows one save call takes.
const MAX_ROWS_PER_CALL = 1000;
const customRenderers = [jsonCellRenderer, fileCellRenderer];

const emptySelection: GridSelection = { columns: CompactSelection.empty(), rows: CompactSelection.empty() };

// toRgb resolves any CSS color to an opaque rgb(), since the grid's own color math reads only
// hex and rgb. A translucent color is painted over `over` first: the dark theme's border is
// white at 10% opacity, and reading it without a backdrop would give plain white.
function toRgb(context: CanvasRenderingContext2D, color: string, fallback: string, over?: string): string {
	if (!color) return fallback;
	context.clearRect(0, 0, 1, 1);
	if (over) {
		context.fillStyle = over;
		context.fillRect(0, 0, 1, 1);
	}
	context.fillStyle = fallback;
	context.fillStyle = color;
	context.fillRect(0, 0, 1, 1);
	const [r, g, b] = context.getImageData(0, 0, 1, 1).data;
	return `rgb(${r}, ${g}, ${b})`;
}

// useGridTheme builds the grid theme from the app's design tokens, and rebuilds it when
// the light or dark class on the document changes.
function useGridTheme(): Partial<Theme> {
	const [revision, setRevision] = useState(0);
	useEffect(() => {
		const observer = new MutationObserver(() => setRevision((value) => value + 1));
		observer.observe(document.documentElement, { attributes: true, attributeFilter: ["class", "data-theme"] });
		return () => observer.disconnect();
	}, []);
	return useMemo(() => {
		const context = document.createElement("canvas").getContext("2d", { willReadFrequently: true });
		if (!context) return {};
		const styles = getComputedStyle(document.documentElement);
		const token = (name: string, fallback: string, over?: string) => toRgb(context, styles.getPropertyValue(name).trim(), fallback, over);
		const card = token("--card", "#ffffff");
		const foreground = token("--foreground", "#09090b");
		const muted = token("--muted", "#f4f4f5", card);
		const mutedForeground = token("--muted-foreground", "#52525b", card);
		const border = token("--border", "#e4e4e7", card);
		const primary = token("--primary", "#18181b");
		const accent = token("--accent", "#f4f4f5", card);
		return {
			accentColor: primary,
			accentLight: accent,
			textDark: foreground,
			textMedium: mutedForeground,
			textLight: mutedForeground,
			textHeader: mutedForeground,
			textBubble: foreground,
			bgIconHeader: mutedForeground,
			fgIconHeader: card,
			bgCell: card,
			bgCellMedium: muted,
			bgHeader: muted,
			bgHeaderHasFocus: accent,
			bgHeaderHovered: accent,
			bgBubble: muted,
			bgSearchResult: accent,
			borderColor: border,
			horizontalBorderColor: border,
			drilldownBorder: border,
			linkColor: primary,
			baseFontStyle: "13px",
			headerFontStyle: "500 12px",
			editorFontSize: "13px",
			lineHeight: 1.5,
			cellHorizontalPadding: 10,
			cellVerticalPadding: 8,
			fontFamily: styles.getPropertyValue("font-family") || "ui-sans-serif, system-ui, sans-serif",
		};
		// revision is the only input: it changes when the document theme does.
		// eslint-disable-next-line react-hooks/exhaustive-deps
	}, [revision]);
}

export interface DatasetGridColumnMenu {
	column: DatasetColumn;
	bounds: Rectangle;
}

interface DatasetGridProps {
	datasetId: string;
	columns: (DatasetColumn | DatasetVersionColumn)[];
	// A saved version to show read-only. 0 shows the draft, which can be edited.
	version: number;
	splitId?: string;
	search?: string;
	// Bump to reload the rows after a change made outside the grid.
	reloadKey: number;
	canEdit: boolean;
	onSelectedRowsChange: (rowIds: string[]) => void;
	onTotalChange?: (total: number) => void;
	onAddColumn?: () => void;
	onColumnMenu?: (menu: DatasetGridColumnMenu) => void;
	onColumnsReordered?: (columnIds: string[]) => void;
	// Called after an edit the server saved as a version, so the page can refresh its counters.
	onEdited?: () => void;
}

// The text an edited cell now holds, or null for a cell kind the grid does not edit.
function editedText(item: EditListItem): string | null {
	const value = item.value;
	if (value.kind === GridCellKind.Text) return value.data;
	if (value.kind === GridCellKind.Custom && jsonCellRenderer.isMatch(value)) return value.data.text;
	if (value.kind === GridCellKind.Custom && fileCellRenderer.isMatch(value)) return value.data.text;
	return null;
}

// One step the user can undo: the cells it changed, before and after, and the rows it added.
interface UndoStep {
	before: CellChange[];
	after: CellChange[];
	addedIds: string[];
	addedCells: Record<string, string>[];
	// The IDs the added rows had before an undo removed them. A redo adds them again
	// under new IDs, and every step that names an old ID is pointed at the new one.
	removedIds: string[];
}

const NO_EDIT = { updates: [] as RowCellPatch[], rows: [] as Record<string, string>[] };

// shiftSelection moves the cursor and its range down by `by` rows when the cursor sits at or
// below row `from`, so it stays on the row it was on when rows are put in above it.
function shiftSelection(selection: GridSelection, from: number, by: number): GridSelection {
	const current = selection.current;
	if (!current || current.cell[1] < from) return selection;
	return {
		...selection,
		current: {
			...current,
			cell: [current.cell[0], current.cell[1] + by],
			range: { ...current.range, y: current.range.y + by },
			rangeStack: [],
		},
	};
}

// chunk splits items into lists of at most `size`.
function chunk<T>(items: T[], size: number): T[][] {
	const chunks: T[][] = [];
	for (let start = 0; start < items.length; start += size) chunks.push(items.slice(start, start + size));
	return chunks;
}

// DatasetGrid is the dataset as a spreadsheet, built the way Maxim's datasheet is: the
// same canvas grid, type to edit, copy and paste of ranges, Delete to clear cells or
// remove selected rows, and fill down or right.
//
// Rows are read by row position, a page at a time, for whatever part of the dataset is
// on screen: a jump to the last row of a large dataset reads one page, not every page
// before it. The rows live in a ref, indexed by position, with gaps where nothing is
// loaded yet. An edit changes one row in place and asks the grid to redraw, so it
// costs the same in a dataset of fifty rows or fifty thousand.
export function DatasetGrid({
	datasetId,
	columns,
	version,
	splitId,
	search,
	reloadKey,
	canEdit,
	onSelectedRowsChange,
	onTotalChange,
	onAddColumn,
	onColumnMenu,
	onColumnsReordered,
	onEdited,
}: DatasetGridProps) {
	const { t } = useTranslation("config");
	const { t: tCommon } = useTranslation("common");
	const { toast } = useToast();
	const theme = useGridTheme();
	const readOnly = !canEdit || version > 0;

	const [fetchRows] = useLazyGetEvalDatasetRowsQuery();
	const [editCells] = useEditEvalDatasetCellsMutation();
	const [addRows] = useAddEvalDatasetRowsMutation();
	const [deleteRows] = useDeleteEvalDatasetRowsMutation();

	const editor = useRef<DataEditorRef>(null);
	// Rows by position. A position with nothing in it is not loaded yet.
	const data = useRef<(DatasetRow | undefined)[]>([]);
	const [total, setTotal] = useState(0);
	// Bumped after every change to `data`, so the grid reads the cells again.
	const [revision, setRevision] = useState(0);
	const redraw = useCallback(() => setRevision((value) => value + 1), []);
	const [selection, setSelection] = useState<GridSelection>(emptySelection);
	const selectionRef = useRef(selection);
	selectionRef.current = selection;
	const [widths, setWidths] = useState<Record<string, number>>({});
	// The pages that are loaded or being loaded. A page is read once.
	const pages = useRef(new Map<number, Promise<void>>());
	const generation = useRef(0);
	const visible = useRef({ first: 0, last: 0 });
	const totalRef = useRef(0);
	// False until the server has said how many rows there are: zero is then really zero.
	const countKnown = useRef(false);
	// Rows added on screen that the server has not confirmed yet.
	const pending = useRef({ next: 0, open: 0, totalStale: false });
	// The ID the server gave each placeholder row, so an edit made on the placeholder
	// is saved under the row's ID.
	const confirmed = useRef(new Map<string, string>());
	// Counts changes that move rows to other positions (rows taken out of the grid). A
	// queued paste or delete names rows by position, so it is dropped when this moved
	// between the user's action and its turn in the queue.
	const layout = useRef(0);
	const history = useRef(new UndoHistory<UndoStep>());
	// Counts saves, and holds for each row the count of its last save, so a page read before
	// a save that lands after it does not put the row's old cells back.
	const saveSeq = useRef(0);
	const rowSavedAt = useRef(new Map<string, number>());
	// Counts the added rows the server has answered for, so a page read before one of them
	// committed, whose count is one short, is noticed when it lands after the answer.
	const appendsSettled = useRef(0);
	// Counts saves that carry new rows and are waiting for the server, and is set when a page
	// read starts or lands during one: such a page may already count and hold the rows the
	// save is about to report, so the save reads the last page again instead of adding them.
	const addsInFlight = useRef(0);
	const pageReadDuringAdds = useRef(false);
	// Set when the first page failed: the grid has no rows to scroll over to try again.
	const [loadFailed, setLoadFailed] = useState(false);
	// Counts selection changes, so that a selection whose rows are still loading is not
	// reported after a newer one.
	const selectionReport = useRef(0);
	// Saves, undo and redo run one after another, in the order the user made them.
	const queue = useRef<Promise<unknown>>(Promise.resolve());
	const enqueue = useCallback(<T,>(work: () => Promise<T>): Promise<T> => {
		const next = queue.current.then(work, work);
		queue.current = next.catch(() => undefined);
		return next;
	}, []);

	const changeTotal = useCallback(
		(next: number) => {
			totalRef.current = next;
			setTotal(next);
			onTotalChange?.(next);
		},
		[onTotalChange],
	);

	const showError = useCallback(
		(error: unknown, title?: string) =>
			toast({ title: title ?? tCommon("error"), description: getErrorMessage(error), variant: "destructive" }),
		[toast, tCommon],
	);

	// reloadLastPage reads the last page again, for a count that may be off by the rows that
	// were added while a page was being read. It is set once forgetPagesFrom exists.
	const reloadLastPage = useRef<() => void>(() => undefined);

	// loadPage reads one page of rows by position. A page that is loaded or on its way
	// is not read again.
	const loadPage = useCallback(
		(page: number): Promise<void> => {
			const known = pages.current.get(page);
			if (known) return known;
			const gen = generation.current;
			const run: Promise<void> = (async () => {
				// A page that was forgotten while it was being read (a filter change, or rows
				// removed above it) holds rows at positions that no longer hold.
				const current = () => gen === generation.current && pages.current.get(page) === run;
				const savedAtStart = saveSeq.current;
				const settledAtStart = appendsSettled.current;
				if (addsInFlight.current > 0) pageReadDuringAdds.current = true;
				try {
					const result = await fetchRows({
						id: datasetId,
						version: version || undefined,
						split: splitId,
						search,
						offset: page * PAGE_SIZE,
						limit: PAGE_SIZE,
					}).unwrap();
					if (addsInFlight.current > 0) pageReadDuringAdds.current = true;
					if (!current()) return;
					// With no added row open the server's count is exact: a row cached past it sits at a
					// position a double-counted total reserved, and would hide the row arriving below.
					if (pending.current.open === 0) dropRowsFrom(data.current, result.total);
					mergePageRows(data.current, page * PAGE_SIZE, result.rows, (id) => (rowSavedAt.current.get(id) ?? 0) > savedAtStart);
					// The server does not know the rows still on their way to it, and a count read
					// before an added row committed is short by it: either way the last page is read
					// again once no row is on its way.
					const countMayBeShort = appendsSettled.current !== settledAtStart;
					if (pending.current.open > 0) pending.current.totalStale = true;
					countKnown.current = true;
					setLoadFailed(false);
					changeTotal(visibleTotal(result.total, pending.current.open));
					redraw();
					if (countMayBeShort && pending.current.open === 0) reloadLastPage.current();
				} catch (error) {
					if (!current()) return;
					// Forget the page, so that the next scroll over it tries again.
					pages.current.delete(page);
					showError(error);
					if (!countKnown.current) setLoadFailed(true);
				}
			})();
			pages.current.set(page, run);
			return run;
		},
		[datasetId, version, splitId, search, fetchRows, changeTotal, redraw, showError],
	);

	// ensurePages loads the given pages, a few at a time. A page that fails to load
	// has shown its error and stays unloaded. Once the view changes (a split, a search, a
	// version), the batches still to come are not requested: they would read the old view.
	const ensurePages = useCallback(
		(list: number[]) => {
			const gen = generation.current;
			return loadInBatches(list, MAX_CONCURRENT_PAGES, loadPage, () => gen === generation.current);
		},
		[loadPage],
	);

	// ensureRange loads the pages that hold rows `first` to `last`.
	const ensureRange = useCallback((first: number, last: number) => ensurePages(pagesCovering(first, last, PAGE_SIZE)), [ensurePages]);

	// loadVisible reads the rows on screen, and half a page either side of them.
	const loadVisible = useCallback(() => {
		const last = Math.min(visible.current.last + PAGE_SIZE / 2, totalRef.current - 1);
		void ensureRange(visible.current.first - PAGE_SIZE / 2, last);
	}, [ensureRange]);

	// forgetPagesFrom drops what is known about `page` and every page after it, and
	// reads again what is on screen. The rows stay on screen until the fresh ones land.
	const forgetPagesFrom = useCallback(
		(page: number) => {
			for (const known of [...pages.current.keys()]) {
				if (known >= page) pages.current.delete(known);
			}
			loadVisible();
		},
		[loadVisible],
	);

	// The last page is read at once: reloading only the visible range would leave the count
	// off while the viewport is away from the end.
	reloadLastPage.current = () => {
		const lastPage = Math.floor(Math.max(0, totalRef.current - 1) / PAGE_SIZE);
		forgetPagesFrom(lastPage);
		void loadPage(lastPage);
	};

	// Undo steps belong to one draft and one split: a redo adds its rows to the split shown.
	// A reload after a change made outside the grid (an import, a restore, a column change)
	// makes them stale.
	useEffect(() => {
		history.current.clear();
	}, [datasetId, version, splitId, reloadKey]);

	// Start over whenever what is being shown changes. The first page gives the row
	// count; the rows on screen are read as well, because the view may be scrolled far
	// down and will not report its position again unless it moves.
	useEffect(() => {
		generation.current += 1;
		pages.current.clear();
		countKnown.current = false;
		data.current = [];
		totalRef.current = 0;
		setTotal(0);
		pending.current = { next: pending.current.next, open: 0, totalStale: false };
		confirmed.current.clear();
		rowSavedAt.current.clear();
		setLoadFailed(false);
		setSelection(emptySelection);
		selectionReport.current += 1;
		onSelectedRowsChange([]);
		redraw();
		// The continuation belongs to the view that started it: loadVisible of an older render would
		// read the pages of its own split, search and version into the new view.
		const gen = generation.current;
		void loadPage(0).then(() => {
			if (gen === generation.current) loadVisible();
		});
		// onSelectedRowsChange is a setter owned by the page; it is not a reason to reload.
		// eslint-disable-next-line react-hooks/exhaustive-deps
	}, [datasetId, version, splitId, search, reloadKey]);

	// A grid that unmounts (another dataset is chosen) ends the queue it started: its queued
	// saves, pastes, deletes, undos and redos check the generation and send nothing more.
	useEffect(
		() => () => {
			generation.current += 1;
		},
		[],
	);

	const columnIds = useMemo(() => columns.map((column) => column.id), [columns]);
	// The ID of every loaded row by its position, with gaps for rows that are not loaded.
	// A row the server has not confirmed has no ID to save under yet.
	const rowIds = useCallback(() => Array.from(data.current, (row) => (row && !row.id.startsWith(PENDING_ROW) ? row.id : undefined)), []);

	const gridColumns: GridColumn[] = useMemo(
		() =>
			columns.map((column) => ({
				id: column.id,
				title: column.name,
				width: widths[column.id] ?? DEFAULT_COLUMN_WIDTH,
				hasMenu: !readOnly && Boolean(onColumnMenu),
			})),
		[columns, widths, readOnly, onColumnMenu],
	);

	const getCellContent = useCallback(
		([col, row]: Item): GridCell => {
			const loaded = data.current[row];
			const column = columns[col];
			if (!loaded || !column) {
				return { kind: GridCellKind.Loading, allowOverlay: false };
			}
			const value = loaded.cells[column.id] ?? "";
			if (column.type === "file") return fileCell(value, datasetId, readOnly);
			if (isStructuredColumn(column.type)) return jsonCell(value, readOnly);
			return { kind: GridCellKind.Text, data: value, displayData: value, allowOverlay: true, readonly: readOnly, allowWrapping: true };
		},
		// revision is here so that a change to `data` gives the grid a new reader.
		// eslint-disable-next-line react-hooks/exhaustive-deps
		[columns, readOnly, revision],
	);
	const readCell = useRef(getCellContent);
	readCell.current = getCellContent;

	// A copy can reach past what is on screen (select all, then copy), so the rows of
	// the range are loaded before their cells are handed over. A range that is already
	// loaded is answered at once.
	const getCellsForSelection = useCallback(
		(range: Rectangle): CellArray | (() => Promise<CellArray>) => {
			const read = (): CellArray => {
				const cells: GridCell[][] = [];
				for (let row = range.y; row < range.y + range.height; row++) {
					const line: GridCell[] = [];
					for (let col = range.x; col < range.x + range.width; col++) line.push(readCell.current([col, row]));
					cells.push(line);
				}
				return cells;
			};
			const last = Math.min(range.y + range.height, totalRef.current) - 1;
			if (rangeLoaded(data.current, range.y, last)) return read();
			// The rows are read after the wait only when the view is the one the copy was made in:
			// after a split, search, version or reload change they would be another view's cells.
			return () => {
				const gen = generation.current;
				const at = layout.current;
				// A page that failed to load leaves its rows out; the copy then reads nothing rather
				// than the placeholder cells, and the page's error toast tells the user why.
				return readAfterLoad(
					() => ensureRange(range.y, last),
					() => gen === generation.current && at === layout.current && rangeLoaded(data.current, range.y, last),
					read,
					[],
				);
			};
		},
		[ensureRange],
	);

	// save writes patches and new rows to the server, at most MAX_ROWS_PER_CALL of each
	// per call. Patched rows show their new cells at once; if a call fails, the rows it
	// carried go back to what they were. Once the view changes (a restore, a reload) no
	// further call is sent: the draft it was planned on is gone. It returns the patches and
	// the new rows the server took.
	const save = useCallback(
		async (patches: RowCellPatch[], newRows: Record<string, string>[]): Promise<{ saved: RowCellPatch[]; added: DatasetRow[] }> => {
			const outcome: { saved: RowCellPatch[]; added: DatasetRow[] } = { saved: [], added: [] };
			if (patches.length === 0 && newRows.length === 0) return outcome;
			const gen = generation.current;
			const before = new Map<string, DatasetRow>();
			for (const patch of patches) {
				rowSavedAt.current.set(patch.id, ++saveSeq.current);
				const row = data.current[patch.index];
				if (!row || row.id !== patch.id) continue;
				before.set(row.id, row);
				data.current[patch.index] = { ...row, cells: { ...row.cells, ...patch.cells } };
			}
			redraw();

			const patchChunks = chunk(patches, MAX_ROWS_PER_CALL);
			const rowChunks = chunk(newRows, MAX_ROWS_PER_CALL);
			const calls = Math.max(patchChunks.length, rowChunks.length);
			await sendInChunks(
				calls,
				async (call) => {
					const updates = patchChunks[call] ?? [];
					const addsRows = (rowChunks[call]?.length ?? 0) > 0;
					if (addsRows) {
						if (addsInFlight.current === 0) pageReadDuringAdds.current = false;
						addsInFlight.current += 1;
					}
					try {
						let result;
						try {
							result = await editCells({
								id: datasetId,
								updates: updates.map(({ id, cells }) => ({ id, cells })),
								rows: rowChunks[call],
								splitId,
							}).unwrap();
						} finally {
							if (addsRows) addsInFlight.current -= 1;
						}
						const raced = addsRows && pageReadDuringAdds.current;
						if (addsInFlight.current === 0) pageReadDuringAdds.current = false;
						outcome.saved.push(...updates);
						outcome.added.push(...result.added);
						if (gen !== generation.current) return true;
						const stored = new Map(result.updated.map((row) => [row.id, row]));
						for (const patch of updates) {
							const row = stored.get(patch.id);
							rowSavedAt.current.set(patch.id, ++saveSeq.current);
							const at = savedRowIndex(data.current, patch.index, patch.id);
							if (row && at >= 0) data.current[at] = row;
						}
						// New rows go after the last row, before the rows added on screen whose save
						// is queued behind this one. Under a search they may not match, so they are
						// not given a place in the grid.
						if (raced && result.added.length > 0 && !search) {
							// A page read during the save may already count and hold these rows: the last
							// page is read again for the server's count, not the rows added a second time.
							reloadLastPage.current();
						} else if (result.added.length > 0 && !search) {
							const shift = result.added.length;
							const { at } = insertAddedRows(data.current, totalRef.current, pending.current.open, result.added);
							changeTotal(totalRef.current + shift);
							if (at < totalRef.current - shift) {
								// Rows below moved: a queued positional paste or delete no longer fits, and
								// the cursor follows the row it was on.
								layout.current += 1;
								setSelection((current) => shiftSelection(current, at, shift));
							}
						}
						return true;
					} catch (error) {
						if (gen !== generation.current) return false;
						for (const patch of patchChunks.slice(call).flat()) {
							const row = before.get(patch.id);
							const at = savedRowIndex(data.current, patch.index, patch.id);
							if (row && at >= 0) data.current[at] = row;
						}
						showError(error, t("evals.datasets.grid.editFailed"));
						return false;
					}
				},
				() => gen === generation.current,
			);
			if (gen === generation.current) redraw();
			onEdited?.();
			return outcome;
		},
		[datasetId, splitId, search, editCells, redraw, changeTotal, showError, onEdited, t],
	);

	// commit saves an edit the user made and records it as one undo step. A step whose
	// save finishes after the history was cleared (a restore, a reload) is not recorded.
	const commit = useCallback(
		(
			plan: () =>
				| { updates: RowCellPatch[]; rows: Record<string, string>[] }
				| Promise<{ updates: RowCellPatch[]; rows: Record<string, string>[] }>,
		) => {
			const epoch = history.current.epoch;
			return enqueue(async () => {
				const { updates, rows } = await plan();
				const cellsNow = new Map(updates.map((patch) => [patch.id, data.current[patch.index]?.cells]));
				const before = previousCells(updates, (id) => cellsNow.get(id));
				const { saved, added } = await save(updates, rows);
				if (saved.length === 0 && added.length === 0) return;
				const savedIds = new Set(saved.map((patch) => patch.id));
				history.current.push(
					{
						before: before.filter((change) => savedIds.has(change.id)),
						after: saved.map(({ id, cells }) => ({ id, cells })),
						addedIds: added.map((row) => row.id),
						addedCells: rows.slice(0, added.length),
						removedIds: [],
					},
					epoch,
				);
			});
		},
		[enqueue, save],
	);

	// removeRows deletes rows on the server and takes them out of the grid. The rows
	// below them move up, so every page from the first removed row on is read again, and the
	// selection, which names rows by position, is cleared. It returns the rows it removed;
	// when a call fails, the rows earlier calls removed are still taken out, every page is
	// read again, since the failed call may have committed, and error says why. Once the
	// view changes (a restore, a reload) no further call is sent, and complete is false.
	const removeRows = useCallback(
		async (ids: string[]): Promise<{ removed: string[]; failed: boolean; error: unknown; complete: boolean }> => {
			const gen = generation.current;
			const { done, failed, error, complete } = await deleteInChunks(
				ids,
				MAX_ROWS_PER_CALL,
				(part) => deleteRows({ id: datasetId, rowIds: part }).unwrap(),
				() => gen === generation.current,
			);
			if (done.length > 0) onEdited?.();
			if (gen !== generation.current) return { removed: done, failed, error, complete };
			const removed = new Set(done);
			const indexes: number[] = [];
			data.current.forEach((row, index) => {
				if (row && removed.has(row.id)) indexes.push(index);
			});
			data.current = removeAt(data.current, indexes);
			// Only the rows found here are taken off the count: one that was not found may not
			// be in this view (a search it does not match).
			const next = totalAfterRemoval(totalRef.current, indexes.length, done.length);
			if (removalMovesRows(indexes.length, failed, next.reread)) {
				// A failed call may have committed with its reply lost, and a removed row that was
				// not loaded here may have sat above the selection, so the positions it names are
				// no longer known to be right.
				layout.current += 1;
				setSelection(emptySelection);
				selectionReport.current += 1;
				onSelectedRowsChange([]);
			}
			changeTotal(next.total);
			redraw();
			if (failed || next.reread) {
				// A removed row that was not loaded here could be anywhere: every page is read
				// again, the first at once, so the server's count replaces this one even at zero.
				// The cached rows go too: the failed call may have committed, so their positions
				// are no longer known to be right, and the fresh pages decide them.
				data.current = onlyPlaceholders(data.current, (id) => id.startsWith(PENDING_ROW));
				pages.current.clear();
				// The count is unknown again until this read lands, so a read that fails shows
				// the load error and its Retry button instead of leaving unloaded cells.
				countKnown.current = false;
				setLoadFailed(false);
				void loadPage(0).then(() => {
					if (gen === generation.current) loadVisible();
				});
			} else if (indexes.length > 0) {
				forgetPagesFrom(Math.floor(indexes[0] / PAGE_SIZE));
			}
			return { removed: done, failed, error, complete };
		},
		[datasetId, deleteRows, changeTotal, redraw, forgetPagesFrom, loadPage, loadVisible, onEdited, onSelectedRowsChange],
	);

	// toPatches finds where each changed row sits in the grid. A row that is not
	// loaded gets index -1: it is still saved, just not redrawn.
	const toPatches = useCallback((changes: CellChange[]): RowCellPatch[] => {
		const indexes = new Map<string, number>();
		data.current.forEach((row, index) => {
			if (row) indexes.set(row.id, index);
		});
		return changes.map((change) => ({ index: indexes.get(change.id) ?? -1, id: change.id, cells: change.cells }));
	}, []);

	// undo puts back the cells of the last step and removes the rows it added. A step that
	// changed nothing on the server, because its first call was refused, stays to be undone
	// again. One the server took only part of is dropped: the history has no step for the
	// part it took. Rows are not removed once the view has changed (a restore): they would
	// be removed from the draft the user went back to.
	const undo = useCallback(() => {
		// Taken when the shortcut is pressed: a step queued under one view does not run in another.
		const epoch = history.current.epoch;
		const gen = generation.current;
		return enqueue(async () => {
			if (gen !== generation.current || epoch !== history.current.epoch) return;
			const step = history.current.takeUndo();
			if (!step) return;
			if (step.before.length > 0) {
				const { saved } = await save(toPatches(step.before), []);
				// A refused save has already shown its error.
				if (saved.length === 0) history.current.pushUndo(step, epoch);
				if (saved.length < step.before.length) return;
			}
			if (gen !== generation.current) return;
			if (step.addedIds.length > 0) {
				const { removed, failed, error, complete } = await removeRows(step.addedIds);
				if (failed) {
					showError(error);
					if (removed.length === 0 && step.before.length === 0) history.current.pushUndo(step, epoch);
					return;
				}
				if (!complete) return;
			}
			history.current.pushRedo({ ...step, addedIds: [], removedIds: step.addedIds }, epoch);
		});
	}, [enqueue, save, toPatches, removeRows, showError]);

	// redo applies the last undone step again. Rows it adds again get new IDs, and the
	// steps that name the rows by their old IDs are pointed at the new ones. A step the
	// server took none of stays to be redone again; one it took only part of is dropped.
	const redo = useCallback(() => {
		const epoch = history.current.epoch;
		const gen = generation.current;
		return enqueue(async () => {
			if (gen !== generation.current || epoch !== history.current.epoch) return;
			const step = history.current.takeRedo();
			if (!step) return;
			const { saved, added } = await save(toPatches(step.after), step.addedCells);
			if (saved.length === 0 && added.length === 0) {
				history.current.pushRedo(step, epoch);
				return;
			}
			if (saved.length < step.after.length || added.length < step.addedCells.length) return;
			history.current.pushUndo({ ...step, addedIds: added.map((row) => row.id), removedIds: [] }, epoch);
			const renamed = new Map<string, string>();
			step.removedIds.forEach((id, index) => {
				if (added[index]) renamed.set(id, added[index].id);
			});
			if (renamed.size > 0) {
				history.current.map(
					(other) => ({
						...other,
						before: renameRowIds(other.before, renamed),
						after: renameRowIds(other.after, renamed),
					}),
					epoch,
				);
			}
		});
	}, [enqueue, save, toPatches]);

	// Every edit the grid makes arrives here as one batch: a typed cell, a cleared
	// range, a fill. Cells that already hold the value when the edit's turn comes are left
	// out. Each edit keeps the ID of the row it was made on, so rows that move before it is
	// saved (a deletion above) do not change where it goes; a row that was just added is
	// still a placeholder and is saved under the ID the server gave it, which it has by the
	// time the save runs.
	// An edit still waiting when the grid reloads (a search or a split change) is dropped.
	const onCellsEdited = useCallback(
		(items: readonly EditListItem[]) => {
			const edits: { col: number; id: string; value: string }[] = [];
			for (const item of items) {
				const value = editedText(item);
				const [col, row] = item.location;
				const columnId = columnIds[col];
				const current = data.current[row];
				if (value === null || !columnId || !current) continue;
				edits.push({ col, id: current.id, value });
			}
			if (edits.length === 0) return true;
			const gen = generation.current;
			void commit(() => {
				if (gen !== generation.current) return NO_EDIT;
				const saved: typeof edits = [];
				for (const edit of edits) {
					// A placeholder whose row was refused has no ID: its edit has nowhere to go.
					const id = edit.id.startsWith(PENDING_ROW) ? confirmed.current.get(edit.id) : edit.id;
					if (id) saved.push({ ...edit, id });
				}
				const indexes = new Map<string, number>();
				data.current.forEach((row, index) => {
					if (row) indexes.set(row.id, index);
				});
				// Unchanged cells are left out now, not when typed: an earlier edit of the same
				// cell that was queued then has applied by now.
				const changed = dropUnchangedEdits(saved, (id, col) => {
					const index = indexes.get(id);
					return index === undefined ? undefined : (data.current[index]?.cells[columnIds[col]] ?? "");
				});
				if (changed.length === 0) return NO_EDIT;
				return { updates: planCellEdits(changed, columnIds, (id) => indexes.get(id) ?? -1), rows: [] };
			});
			return true;
		},
		[columnIds, commit],
	);

	// A paste writes over the cells from the selected one, and adds rows for whatever
	// runs past the last row. The rows it lands on are loaded first, so that a long
	// paste does not skip the ones that were never on screen. If one of them cannot be
	// loaded, the grid reloads meanwhile, or rows move before its turn (a deletion that
	// was still running), nothing is pasted.
	const onPaste = useCallback(
		(target: Item, values: readonly (readonly string[])[]) => {
			const gen = generation.current;
			const at = layout.current;
			void commit(async () => {
				if (gen !== generation.current) return NO_EDIT;
				if (at !== layout.current) {
					toast({ title: t("evals.datasets.grid.notLoaded"), variant: "destructive" });
					return NO_EDIT;
				}
				const startTotal = totalRef.current;
				await ensureRange(target[1], Math.min(target[1] + values.length, startTotal) - 1);
				if (gen !== generation.current) return NO_EDIT;
				// A page read can report fewer rows than the paste began with. A removal above
				// the target moves another row into it, so nothing is pasted.
				if (pasteTargetRemoved(target, startTotal, totalRef.current)) {
					toast({ title: t("evals.datasets.grid.targetGone"), variant: "destructive" });
					return NO_EDIT;
				}
				// Lines past the rows counted at the start stay appends when rows were added meanwhile.
				const plan = planPaste(target, values, columnIds, rowIds(), startTotal);
				if (!plan) {
					toast({ title: t("evals.datasets.grid.notLoaded"), variant: "destructive" });
					return NO_EDIT;
				}
				return plan;
			});
			// The grid must not also apply the paste cell by cell.
			return false;
		},
		[columnIds, rowIds, ensureRange, commit, toast, t],
	);

	// Delete with rows selected removes those rows. Any other selection is cleared
	// cell by cell, which arrives in onCellsEdited. Removing rows is not an undo step:
	// a removed row cannot come back at its place or in its splits, so the way back
	// is to restore a version. Selected rows that were never on screen are loaded
	// first; if one cannot be, the grid reloads meanwhile, or rows move before its turn
	// (an earlier deletion), nothing is removed. The removed rows are taken out of every undo
	// and redo step, so a step that also changed other rows can still put those back.
	const onDelete = useCallback(
		(current: GridSelection): boolean | GridSelection => {
			if (current.rows.length === 0) return true;
			const indexes = current.rows.toArray();
			const gen = generation.current;
			const at = layout.current;
			// The count is taken now, not when the queued delete starts: a page read that
			// lands while the delete waits behind a save can publish a count already lowered.
			const startTotal = totalRef.current;
			const epoch = history.current.epoch;
			void enqueue(async () => {
				try {
					// A delete queued under a view that has changed since does nothing: its load
					// closures hold the old split, search and version.
					if (gen !== generation.current) return;
					if (at !== layout.current) {
						toast({ title: t("evals.datasets.grid.notLoaded"), variant: "destructive" });
						return;
					}
					await ensurePages(pagesHolding(indexes, PAGE_SIZE));
					if (gen !== generation.current) return;
					// A page read can report fewer rows than the delete began with. A removal above
					// a selected row moves another row into its position, so nothing is removed.
					if (deleteTargetRemoved(indexes, startTotal, totalRef.current)) {
						toast({ title: t("evals.datasets.grid.targetGone"), variant: "destructive" });
						return;
					}
					const { ids, missing } = selectedRowIds(indexes, rowIds());
					if (missing.length > 0) {
						toast({ title: t("evals.datasets.grid.notLoaded"), variant: "destructive" });
						return;
					}
					if (ids.length === 0) return;
					const { removed, failed, error } = await removeRows(ids);
					if (removed.length > 0) {
						const gone = new Set(removed);
						history.current.map((step) => withoutRows(step, gone), epoch);
					}
					if (gen !== generation.current) return;
					if (removed.length > 0) toast({ title: t("evals.datasets.grid.rowsDeleted", { count: removed.length }) });
					if (failed) showError(error);
				} catch (error) {
					showError(error);
				}
			});
			setSelection(emptySelection);
			selectionReport.current += 1;
			onSelectedRowsChange([]);
			return false;
		},
		[rowIds, enqueue, ensurePages, removeRows, showError, toast, t, onSelectedRowsChange],
	);

	// appendRow adds an empty row at the end and puts the cursor in it, in the given
	// column, ready to type. The row is on screen and selected before the server
	// answers, so the keyboard never waits: what is typed into it is saved once the
	// row has its ID, because saves run in order.
	const appendRow = useCallback(
		(column: number) => {
			// Until the view's own count arrives the old one is not the end of its rows.
			if (!countKnown.current) return;
			const gen = generation.current;
			const epoch = history.current.epoch;
			// Under a search the new row would not match, so it gets no place in the grid.
			const index = search ? -1 : totalRef.current;
			const placeholder = `${PENDING_ROW}${pending.current.next++}`;
			if (index >= 0) {
				pending.current.open += 1;
				data.current[index] = { id: placeholder, seq: 0, cells: {}, created_at: "" };
				changeTotal(index + 1);
				redraw();
				setSelection({
					current: { cell: [column, index], range: { x: column, y: index, width: 1, height: 1 }, rangeStack: [] },
					rows: CompactSelection.empty(),
					columns: CompactSelection.empty(),
				});
				selectionReport.current += 1;
				onSelectedRowsChange([]);
				// The grid learns of the new row on its next render. Scroll once it has.
				window.requestAnimationFrame(() => {
					editor.current?.scrollTo(column, index);
					editor.current?.focus();
				});
			}
			void enqueue(async () => {
				// A row queued before the view changed (a restore, a reload) is not added: the
				// placeholder went with the old view, and the draft is another one now.
				if (gen !== generation.current) return;
				const settle = () => {
					// After a reload the placeholder is gone, and so is the count it was part of.
					if (index < 0 || gen !== generation.current) return -1;
					pending.current.open -= 1;
					appendsSettled.current += 1;
					return data.current.findIndex((row) => row?.id === placeholder);
				};
				try {
					const result = await addRows({ id: datasetId, rows: [{}], splitId }).unwrap();
					const row = result.rows?.[0];
					if (row && gen === generation.current) confirmed.current.set(placeholder, row.id);
					const at = settle();
					if (row) {
						if (at >= 0) data.current[at] = { ...row, cells: { ...row.cells, ...data.current[at]?.cells } };
						history.current.push({ before: [], after: [], addedIds: [row.id], addedCells: [{}], removedIds: [] }, epoch);
					}
					onEdited?.();
				} catch (error) {
					const at = settle();
					if (at >= 0) {
						data.current = removeAt(data.current, [at]);
						layout.current += 1;
						changeTotal(Math.max(0, totalRef.current - 1));
						// The selection names rows by position, and the rows below moved up.
						setSelection(emptySelection);
						selectionReport.current += 1;
						onSelectedRowsChange([]);
					}
					showError(error);
				}
				if (gen !== generation.current) return;
				redraw();
				// A page that was read while the row was on its way counted it by guess.
				if (pending.current.open === 0 && pending.current.totalStale) {
					pending.current.totalStale = false;
					reloadLastPage.current();
				}
			});
		},
		[addRows, datasetId, splitId, search, enqueue, changeTotal, redraw, onEdited, onSelectedRowsChange, showError],
	);

	// An empty dataset starts its first row on a click anywhere in the grid body. The
	// click may also reach the grid's own "Add row" strip, in either order, so the two
	// are told apart by time and only one row is added.
	const emptyClickAt = useRef(0);
	const onEmptyClick = useCallback(
		(event: React.MouseEvent<HTMLDivElement>) => {
			if (readOnly || search || totalRef.current !== 0 || !countKnown.current) return;
			if ((event.target as HTMLElement).closest("button")) return;
			// The header row is not the body: a click there sorts out columns, not rows.
			if (event.clientY - event.currentTarget.getBoundingClientRect().top <= HEADER_HEIGHT) return;
			emptyClickAt.current = Date.now();
			appendRow(0);
		},
		[readOnly, search, appendRow],
	);
	const onTrailingRow = useCallback(() => {
		if (Date.now() - emptyClickAt.current < 400) return;
		emptyClickAt.current = Date.now();
		appendRow(0);
	}, [appendRow]);

	// onLastRow gives the column of the cursor when it sits on the last row, where
	// moving down starts a new row as in a spreadsheet. It is null anywhere else, and
	// under a search, where a new row would not be shown.
	const onLastRow = useCallback((): number | null => {
		const cell = selectionRef.current.current?.cell;
		const last = totalRef.current - 1;
		if (!cell || search || last < 0 || cell[1] !== last || !data.current[last]) return null;
		return cell[0];
	}, [search]);

	// Arrow down on the last row adds a row and moves into it. A held key adds one row,
	// not one per repeat. Cmd or Ctrl+Z undoes, with Shift it redoes, and Ctrl+Y redoes
	// too. This runs only while the grid has the focus: an open cell editor keeps its
	// own keys.
	const onKeyDown = useCallback(
		(event: GridKeyEventArgs) => {
			if (event.key === "ArrowDown" && !event.metaKey && !event.ctrlKey && !event.altKey && !event.shiftKey) {
				const column = onLastRow();
				if (column === null) return;
				event.cancel();
				event.preventDefault();
				if (!event.rawEvent?.repeat) appendRow(column);
				return;
			}
			if (!(event.metaKey || event.ctrlKey) || event.altKey) return;
			const key = event.key.toLowerCase();
			if (key !== "z" && key !== "y") return;
			event.cancel();
			event.preventDefault();
			void (key === "y" || event.shiftKey ? redo() : undo());
		},
		[undo, redo, onLastRow, appendRow],
	);

	// Enter in an open cell saves it and moves down. On the last row that also starts
	// a new row, so a column can be typed top to bottom without leaving the keyboard.
	// The grid has just moved the cursor one row down, onto the place the new row takes.
	const onFinishedEditing = useCallback(
		(value: GridCell | undefined, movement: Item) => {
			if (value === undefined || movement[0] !== 0 || movement[1] !== 1) return;
			const column = onLastRow();
			if (column !== null) appendRow(column);
		},
		[onLastRow, appendRow],
	);

	// retryLoad reads the first page again after it failed, and then the rows on screen.
	const retryLoad = useCallback(() => {
		setLoadFailed(false);
		const gen = generation.current;
		void loadPage(0).then(() => {
			if (gen === generation.current) loadVisible();
		});
	}, [loadPage, loadVisible]);

	const onVisibleRegionChanged = useCallback(
		(range: Rectangle) => {
			visible.current = { first: range.y, last: range.y + range.height };
			loadVisible();
		},
		[loadVisible],
	);

	// The selected rows are handed to the page by ID, for the actions above the grid.
	// Rows selected without being on screen (select all, a shift-click far down) are
	// loaded first. A selection with a row that cannot be loaded is handed on as empty,
	// so that no action runs on only part of it. A row the server has not confirmed
	// yet is left out.
	const onGridSelectionChange = useCallback(
		(next: GridSelection) => {
			setSelection(next);
			const token = ++selectionReport.current;
			const indexes = next.rows.toArray();
			// A cell selection has no rows: nothing is read.
			if (indexes.length === 0) {
				onSelectedRowsChange([]);
				return;
			}
			const startTotal = totalRef.current;
			const read = () => selectedLoadedRowIds(indexes, data.current, (id) => id.startsWith(PENDING_ROW));
			const report = () => {
				if (token !== selectionReport.current) return;
				const { ids, unloaded } = read();
				// A count below the one at selection means rows were removed while the pages
				// loaded, and the IDs read are those of rows that moved into the positions.
				const shifted = deleteTargetRemoved(indexes, startTotal, totalRef.current);
				onSelectedRowsChange(unloaded.length > 0 || shifted ? [] : ids);
			};
			const missing = read().unloaded;
			if (missing.length === 0) {
				report();
				return;
			}
			// The actions above the grid must not act on the previous selection while this
			// one loads.
			onSelectedRowsChange([]);
			void ensurePages(pagesHolding(missing, PAGE_SIZE)).then(report);
		},
		[ensurePages, onSelectedRowsChange],
	);

	return (
		<div className="relative h-full w-full" data-testid="dataset-grid" role="presentation" onClick={onEmptyClick}>
			{loadFailed && (
				<div
					className="bg-card absolute inset-0 z-10 flex flex-col items-center justify-center gap-3"
					data-testid="dataset-grid-load-error"
				>
					<p className="text-muted-foreground text-sm">{t("evals.datasets.grid.loadFailed")}</p>
					<Button variant="outline" size="sm" onClick={retryLoad} data-testid="dataset-grid-retry-btn">
						{tCommon("retry")}
					</Button>
				</div>
			)}
			<DataEditor
				ref={editor}
				width="100%"
				height="100%"
				theme={theme}
				customRenderers={customRenderers}
				columns={gridColumns}
				rows={total}
				getCellContent={getCellContent}
				onCellsEdited={readOnly ? undefined : onCellsEdited}
				onPaste={readOnly ? false : onPaste}
				onDelete={readOnly ? undefined : onDelete}
				onKeyDown={readOnly ? undefined : onKeyDown}
				onFinishedEditing={readOnly ? undefined : onFinishedEditing}
				gridSelection={selection}
				onGridSelectionChange={onGridSelectionChange}
				rowMarkers={{ kind: readOnly ? "number" : "both", width: 44, checkboxStyle: "square" }}
				rowSelect={readOnly ? "none" : "multi"}
				rowSelectionMode="multi"
				columnSelect="none"
				rangeSelect="multi-rect"
				getCellsForSelection={getCellsForSelection}
				editOnType={!readOnly}
				fillHandle={!readOnly}
				keybindings={{ downFill: true, rightFill: true }}
				smoothScrollX={true}
				smoothScrollY={true}
				rowHeight={ROW_HEIGHT}
				headerHeight={HEADER_HEIGHT}
				experimental={{ hyperWrapping: true }}
				onVisibleRegionChanged={onVisibleRegionChanged}
				onColumnResize={(column, width) => setWidths((current) => ({ ...current, [column.id ?? ""]: width }))}
				onColumnMoved={
					readOnly || !onColumnsReordered
						? undefined
						: (from, to) => {
								const ids = columns.map((column) => column.id);
								const [moved] = ids.splice(from, 1);
								ids.splice(to, 0, moved);
								onColumnsReordered(ids);
							}
				}
				onHeaderMenuClick={
					readOnly || !onColumnMenu
						? undefined
						: (col, bounds) => {
								const column = columns[col];
								if (column && "dataset_id" in column) onColumnMenu({ column, bounds });
							}
				}
				// Under a search a new blank row would not match it, so it would be saved out of sight.
				onRowAppended={readOnly || search ? undefined : onTrailingRow}
				trailingRowOptions={{ sticky: true, tint: true, hint: t("evals.datasets.grid.addRow"), targetColumn: 0 }}
				rightElement={
					!readOnly && onAddColumn ? (
						<button
							type="button"
							onClick={onAddColumn}
							aria-label={t("evals.datasets.columns.add")}
							data-testid="dataset-grid-add-column-btn"
							className="text-muted-foreground hover:bg-accent hover:text-foreground bg-muted flex w-11 items-center justify-center"
							style={{ height: HEADER_HEIGHT }}
						>
							<Plus className="h-4 w-4" />
						</button>
					) : undefined
				}
				rightElementProps={{ fill: false, sticky: false }}
			/>
			{/* The grid mounts its cell editor into an element with this id. */}
			{createPortal(<div id="portal" style={{ position: "fixed", left: 0, top: 0, zIndex: 9999 }} />, document.body)}
		</div>
	);
}