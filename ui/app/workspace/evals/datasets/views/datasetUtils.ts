import type { DatasetColumnType, DatasetFile, DatasetImportColumn, DatasetRow, DatasetVersion } from "@/lib/types/evalDatasets";
import { getApiBaseUrl } from "@/lib/utils/port";

// Columns whose cells hold JSON text.
const STRUCTURED_TYPES: DatasetColumnType[] = ["expected_tool_calls", "conversation_history", "tags"];

export function isStructuredColumn(type: DatasetColumnType): boolean {
	return STRUCTURED_TYPES.includes(type);
}

// The evaluator variable each typed column fills. A variable column fills a variable
// with its own name, so it cannot use one of these names.
const TYPED_VARIABLES: Partial<Record<DatasetColumnType, string>> = {
	input: "input",
	expected_output: "expected_output",
	expected_tool_calls: "expected_tool_calls",
	expected_steps: "expected_steps",
	conversation_history: "history",
	scenario: "scenario",
	output: "output",
};

export function isReservedVariableName(name: string): boolean {
	return Object.values(TYPED_VARIABLES).includes(name.trim());
}

// columnTypesLeft lists the types a new column can still take: every typed column
// exists at most once, and there can be any number of variable columns.
export function columnTypesLeft(
	all: readonly DatasetColumnType[],
	used: DatasetColumnType[],
	keep?: DatasetColumnType,
): DatasetColumnType[] {
	return all.filter((type) => type === "variable" || type === "file" || type === keep || !used.includes(type));
}

export function parseTags(text: string): string[] {
	return [
		...new Set(
			text
				.split(",")
				.map((tag) => tag.trim())
				.filter(Boolean),
		),
	];
}

export function datasetExportUrl(id: string, format: "csv" | "jsonl", version?: number, splitId?: string): string {
	const params = new URLSearchParams({ format });
	if (version) params.set("version", String(version));
	if (splitId) params.set("split", splitId);
	return `${getApiBaseUrl()}/evals/datasets/${id}/export?${params.toString()}`;
}

// versionLabel is how a version is named in pickers: its number, and its name when it has one.
/**
 * The row counts the split tabs show. The dataset's counts describe the draft; a saved version knows
 * its own row count but not its split counts, so those are left out while it is open.
 */
export function datasetTabCounts(
	dataset: { row_count: number; splits: { id: string; row_count: number }[] },
	viewed: Pick<DatasetVersion, "row_count"> | undefined,
): { all: number; split: (splitId: string) => number | undefined } {
	if (viewed) return { all: viewed.row_count, split: () => undefined };
	return { all: dataset.row_count, split: (splitId) => dataset.splits.find((split) => split.id === splitId)?.row_count };
}

export function versionLabel(version: Pick<DatasetVersion, "number" | "name">): string {
	return version.name ? `v${version.number} · ${version.name}` : `v${version.number}`;
}

// Where one CSV field goes in an import: an existing column, a new column, or nowhere.
export type ImportTarget = { kind: "column"; columnId: string } | { kind: "new"; name: string; type: DatasetColumnType } | { kind: "skip" };

// importMapping turns the user's choices into the mapping the API takes. Skipped
// fields are left out. It returns null when nothing is mapped.
export function importMapping(targets: ImportTarget[]): DatasetImportColumn[] | null {
	const mapping: DatasetImportColumn[] = [];
	targets.forEach((target, index) => {
		if (target.kind === "column") mapping.push({ index, column_id: target.columnId });
		if (target.kind === "new") mapping.push({ index, name: target.name, type: target.type });
	});
	return mapping.length > 0 ? mapping : null;
}

function normalizeField(field: string): string {
	return field
		.trim()
		.toLowerCase()
		.replace(/[\s_-]+/g, "_");
}

// newColumnType decides the type of a column created from a CSV header field. A field
// named like a column type, such as input or expected_output, becomes that typed
// column when the dataset does not have one yet. Any other field becomes a variable
// column. It returns null when no column can be made from the field.
export function newColumnType(field: string, usedTypes: DatasetColumnType[]): DatasetColumnType | null {
	const name = field.trim();
	if (!name) return null;
	const normalized = normalizeField(name);
	const typed = (Object.keys(TYPED_VARIABLES) as DatasetColumnType[]).find(
		(type) => type === normalized || TYPED_VARIABLES[type] === normalized,
	);
	const wanted = typed ?? (normalized === "tags" ? "tags" : undefined);
	if (wanted) return usedTypes.includes(wanted) ? null : wanted;
	return isReservedVariableName(name) ? null : "variable";
}

// Characters a spreadsheet reads as the start of a formula. A CSV export writes a cell that
// starts with one, or with a quote, behind a quote; the same set as the server's.
const CSV_FORMULA_START = /^[=+\-@\t\r\n\uFF1D\uFF0B\uFF0D\uFF20]/;

// unescapeCsvHeader reads a CSV header field as the name it stands for: the quote an export
// put in front of a formula character, or of another quote, is taken off.
export function unescapeCsvHeader(field: string): string {
	const text = field.trim();
	if (text.length >= 2 && text[0] === "'" && (text[1] === "'" || CSV_FORMULA_START.test(text.slice(1)))) return text.slice(1).trim();
	return text;
}

// defaultImportTargets starts from the server's suggestion: a matched column, or a new
// column made from the header field, or skip when no column can be made from it. A new
// column is named as the field reads without an export's escape.
export function defaultImportTargets(header: string[], suggested: string[], existingTypes: DatasetColumnType[] = []): ImportTarget[] {
	const usedTypes = [...existingTypes];
	const taken = new Set<string>();
	return header.map((field, index) => {
		const columnId = suggested[index];
		if (columnId) return { kind: "column", columnId };
		const name = unescapeCsvHeader(field);
		const type = newColumnType(name, usedTypes);
		if (!type || taken.has(name)) return { kind: "skip" };
		taken.add(name);
		if (type !== "variable") usedTypes.push(type);
		return { kind: "new", name, type };
	});
}

// importFieldCount is how many fields an import mapping offers: the header's own length
// when the file has one, and the widest sampled record when it has none, since any later
// record can be wider than the first and the API accepts a mapping for each position. A
// file with no header offers at least one field per dataset column (columnCount), so a
// column that first appears past the sampled records can still be mapped by position.
export function importFieldCount(hasHeader: boolean, header: string[], rows: string[][], columnCount = 0): number {
	if (hasHeader) return header.length;
	return rows.reduce((width, row) => Math.max(width, row.length), Math.max(header.length, columnCount));
}

// positionalImportTargets maps the fields of a file with no header row by position: field
// n goes to the dataset's nth column, and fields past the last column are skipped. It
// suggests no name and makes no new column, since a data row says nothing about either.
export function positionalImportTargets(width: number, columnIds: string[]): ImportTarget[] {
	return Array.from({ length: width }, (_, index): ImportTarget => {
		const columnId = columnIds[index];
		return columnId ? { kind: "column", columnId } : { kind: "skip" };
	});
}
// One row's share of a spreadsheet edit: where the row sits in the grid, its ID, and
// the cells that change, keyed by column ID.
export interface RowCellPatch {
	index: number;
	id: string;
	cells: Record<string, string>;
}

// planCellEdits groups single-cell edits by row, in row order. Each edit names its row by
// ID, taken when the edit was made, so rows that moved since (a deletion above it) do
// not change which row it writes. `indexOf` gives a row's grid index now, or -1 when it
// is not loaded: such an edit is still saved, just not redrawn. Edits that point at a
// missing column are dropped.
export function planCellEdits(
	edits: { col: number; id: string; value: string }[],
	columnIds: string[],
	indexOf: (id: string) => number,
): RowCellPatch[] {
	const byRow = new Map<string, RowCellPatch>();
	for (const edit of edits) {
		const columnId = columnIds[edit.col];
		if (!columnId) continue;
		let patch = byRow.get(edit.id);
		if (!patch) {
			patch = { index: indexOf(edit.id), id: edit.id, cells: {} };
			byRow.set(edit.id, patch);
		}
		patch.cells[columnId] = edit.value;
	}
	return [...byRow.values()].sort((a, b) => a.index - b.index);
}

// dropUnchangedEdits leaves out edits whose value is what the cell holds when the edit's turn
// to be saved comes, not when it was typed: an earlier edit of the same cell may still be
// queued then. cellOf gives the cell's text, or undefined for a row that is not loaded,
// whose edit is kept.
export function dropUnchangedEdits<E extends { col: number; id: string; value: string }>(
	edits: E[],
	cellOf: (id: string, col: number) => string | undefined,
): E[] {
	return edits.filter((edit) => cellOf(edit.id, edit.col) !== edit.value);
}

// pasteTargetRemoved reports whether the dataset shrank under a paste aimed at existing
// rows: the `total` it holds now is below the `startTotal` rows it held when the paste
// began. A row's position is all the grid knows of an unread row, so a removal above the
// target moves another row into it, and the count is the only sign of that. A paste that
// only appends (it starts at or past `startTotal`) keeps every position it names.
export function pasteTargetRemoved(target: readonly [number, number], startTotal: number, total: number): boolean {
	return target[1] < startTotal && total < startTotal;
}

// deleteTargetRemoved reports whether the dataset shrank under a delete of the rows at
// `indexes`: the same count test as pasteTargetRemoved, since a removal above a selected
// row moves another row into its position before its ID is read.
export function deleteTargetRemoved(indexes: readonly number[], startTotal: number, total: number): boolean {
	if (indexes.length === 0) return false;
	// A loop, not Math.max(...indexes): a Select All on a large dataset has more indexes than
	// a call can take as arguments.
	let highest = indexes[0];
	for (const index of indexes) if (index > highest) highest = index;
	return pasteTargetRemoved([0, highest], startTotal, total);
}

// planPaste lays pasted lines over the grid from `target` ([column, row]). Lines that
// land on existing rows become patches; lines past the last row (`total`, the row count
// when the paste began, not a later one that rows added meanwhile raised) become new
// rows. Values to the right of the last column are dropped. It returns null when a
// line lands on an existing row that is not loaded: saving the rest would leave a
// gap, and pasting again would append the new rows twice.
export function planPaste(
	target: readonly [number, number],
	values: readonly (readonly string[])[],
	columnIds: string[],
	rowIds: (string | undefined)[],
	total: number,
): { updates: RowCellPatch[]; rows: Record<string, string>[] } | null {
	const [startCol, startRow] = target;
	for (let index = startRow; index < Math.min(startRow + values.length, total); index++) {
		if (!rowIds[index]) return null;
	}
	const updates: RowCellPatch[] = [];
	const rows: Record<string, string>[] = [];
	values.forEach((line, offset) => {
		const cells: Record<string, string> = {};
		line.forEach((value, column) => {
			const columnId = columnIds[startCol + column];
			if (columnId) cells[columnId] = value;
		});
		if (Object.keys(cells).length === 0) return;
		const index = startRow + offset;
		if (index >= total) {
			rows.push(cells);
			return;
		}
		updates.push({ index, id: rowIds[index] as string, cells });
	});
	return { updates, rows };
}
// Cells of one row, keyed by column ID, as an edit sets them.
export interface CellChange {
	id: string;
	cells: Record<string, string>;
}

// previousCells is the inverse of a set of changes: for every cell a change sets, what
// that cell holds now. `cellsOf` returns a row's current cells; a row it does not know
// is left out.
export function previousCells(changes: CellChange[], cellsOf: (id: string) => Record<string, string> | undefined): CellChange[] {
	const previous: CellChange[] = [];
	for (const change of changes) {
		const current = cellsOf(change.id);
		if (!current) continue;
		const cells: Record<string, string> = {};
		for (const columnId of Object.keys(change.cells)) cells[columnId] = current[columnId] ?? "";
		previous.push({ id: change.id, cells });
	}
	return previous;
}

// UndoHistory is the pair of stacks behind undo and redo. A new step clears redo, and
// the oldest step is dropped once there are more than `limit`. Each clear starts a new
// epoch: a write that names the epoch it was started in (a save that finished after the
// history was cleared) is dropped when that epoch has ended.
export class UndoHistory<T> {
	private undo: T[] = [];
	private redo: T[] = [];
	private cleared = 0;

	constructor(private readonly limit = 100) {}

	// epoch is the number of the current history, moved on by every clear.
	get epoch(): number {
		return this.cleared;
	}

	private stale(epoch: number | undefined): boolean {
		return epoch !== undefined && epoch !== this.cleared;
	}

	// push records a step the user just made.
	push(step: T, epoch?: number): void {
		if (this.stale(epoch)) return;
		this.pushUndo(step);
		this.redo = [];
	}

	// pushUndo puts back a step that was redone, keeping the redo stack.
	pushUndo(step: T, epoch?: number): void {
		if (this.stale(epoch)) return;
		this.undo.push(step);
		if (this.undo.length > this.limit) this.undo.shift();
	}

	pushRedo(step: T, epoch?: number): void {
		if (this.stale(epoch)) return;
		this.redo.push(step);
	}

	takeUndo(): T | undefined {
		return this.undo.pop();
	}

	takeRedo(): T | undefined {
		return this.redo.pop();
	}

	clear(): void {
		this.undo = [];
		this.redo = [];
		this.cleared += 1;
	}

	// map rewrites every step on both stacks.
	map(rewrite: (step: T) => T, epoch?: number): void {
		if (this.stale(epoch)) return;
		this.undo = this.undo.map(rewrite);
		this.redo = this.redo.map(rewrite);
	}
}

// renameRowIds points changes made on a row at the ID it has now. A row that is
// removed and added again gets a new ID; `renamed` maps the old ID to the new one.
export function renameRowIds(changes: CellChange[], renamed: Map<string, string>): CellChange[] {
	if (renamed.size === 0) return changes;
	return changes.map((change) => {
		const id = renamed.get(change.id);
		return id ? { ...change, id } : change;
	});
}

// selectedLoadedRowIds reads the rows at the selected positions only, so a selection costs
// what it selects, not what is loaded. ids lists the rows the server has confirmed; unloaded
// lists the positions with no row yet. A row that is not confirmed (isPending) is in neither.
export function selectedLoadedRowIds(
	indexes: number[],
	rows: readonly ({ id: string } | undefined)[],
	isPending: (id: string) => boolean,
): { ids: string[]; unloaded: number[] } {
	const ids: string[] = [];
	const unloaded: number[] = [];
	for (const index of indexes) {
		const row = rows[index];
		if (!row) unloaded.push(index);
		else if (!isPending(row.id)) ids.push(row.id);
	}
	return { ids, unloaded };
}

// selectedRowIds gives the ID of the row at each selected position, and lists the
// positions whose row is not loaded, so that an action on the selection can refuse
// to run on part of it.
export function selectedRowIds(indexes: number[], rowIds: (string | undefined)[]): { ids: string[]; missing: number[] } {
	const ids: string[] = [];
	const missing: number[] = [];
	for (const index of indexes) {
		const id = rowIds[index];
		if (id) ids.push(id);
		else missing.push(index);
	}
	return { ids, missing };
}

// pagesHolding lists the pages that hold the given row positions, each once, in order.
export function pagesHolding(indexes: number[], pageSize: number): number[] {
	return [...new Set(indexes.map((index) => Math.floor(index / pageSize)))].sort((a, b) => a - b);
}
// removeAt takes the items at `indexes` out of a list that may have gaps (rows that
// are not loaded). Later items move up, and gaps stay gaps.
export function removeAt<T>(items: (T | undefined)[], indexes: number[]): (T | undefined)[] {
	const drop = new Set(indexes);
	const next: (T | undefined)[] = [];
	let removed = 0;
	for (let index = 0; index < items.length; index++) {
		if (drop.has(index)) {
			removed++;
			continue;
		}
		if (index in items) next[index - removed] = items[index];
	}
	return next;
}

// deleteInChunks deletes ids `size` at a time, one call after another, and stops at the first
// call that fails. done lists the IDs the calls before it deleted, which stay deleted. Before
// each call it asks `current` whether the view the IDs were picked in is still shown, and
// stops when it is not: complete is false whenever not every ID was sent.
export async function deleteInChunks(
	ids: string[],
	size: number,
	remove: (part: string[]) => Promise<unknown>,
	current: () => boolean = () => true,
): Promise<{ done: string[]; failed: boolean; error: unknown; complete: boolean }> {
	const done: string[] = [];
	for (let start = 0; start < ids.length; start += size) {
		if (!current()) return { done, failed: false, error: undefined, complete: false };
		const part = ids.slice(start, start + size);
		try {
			await remove(part);
		} catch (error) {
			return { done, failed: true, error, complete: false };
		}
		done.push(...part);
	}
	return { done, failed: false, error: undefined, complete: true };
}

// sendInChunks makes `count` calls one after another. It stops at a call that send reports
// as failed, and before any call once `current` says the view the calls were planned in is
// gone. sent is how many calls send made; complete is true when every one was made and took.
export async function sendInChunks(
	count: number,
	send: (call: number) => Promise<boolean>,
	current: () => boolean,
): Promise<{ sent: number; complete: boolean }> {
	for (let call = 0; call < count; call++) {
		if (!current()) return { sent: call, complete: false };
		if (!(await send(call))) return { sent: call + 1, complete: false };
	}
	return { sent: count, complete: true };
}

// totalAfterRemoval is the row count after removing `requested` rows of which `loaded` were
// found in the grid. Only those are subtracted: a row that was not found may not be in this
// view at all. When some were not found, reread says the count must be read again.
export function totalAfterRemoval(total: number, loaded: number, requested: number): { total: number; reread: boolean } {
	return { total: Math.max(0, total - loaded), reread: loaded < requested };
}

// removalMovesRows reports whether a removal can have moved the rows the selection names by
// position: rows found here were taken out, a failed call may have committed, or a removed row
// that was not loaded here (so the count is read again) could have sat above the selection.
export function removalMovesRows(found: number, failed: boolean, reread: boolean): boolean {
	return found > 0 || failed || reread;
}

// savedRowIndex finds where the row a save returned sits now. The index taken when the save
// was planned is tried first; a row that moved since (a page read placed it elsewhere) is
// found by its ID, and one that is not loaded answers -1, so nothing is written for it.
export function savedRowIndex(rows: readonly ({ id: string } | undefined)[], planned: number, id: string): number {
	if (rows[planned]?.id === id) return planned;
	return rows.findIndex((row) => row?.id === id);
}

// rangeLoaded reports whether every row from first to last, inclusive, is held. A copy that
// reaches a row a failed page load left out must not hand the grid's placeholder over as text.
export function rangeLoaded(rows: readonly unknown[], first: number, last: number): boolean {
	for (let row = first; row <= last; row++) if (rows[row] === undefined) return false;
	return true;
}

// readAfterLoad waits for load and then reads, unless `current` says the view changed while it
// waited: what read would see then belongs to the new view, so it answers `empty`.
export async function readAfterLoad<T>(load: () => Promise<unknown>, current: () => boolean, read: () => T, empty: T): Promise<T> {
	await load();
	return current() ? read() : empty;
}

// withoutRows drops rows that were deleted from an undo or redo step: their cells from before
// and after, and their IDs from addedIds and removedIds with the addedCells entry each pairs
// with (addedIds on an undo step, removedIds on a redo step). A step that names none of them
// is returned as it is.
export function withoutRows<
	S extends { before: CellChange[]; after: CellChange[]; addedIds: string[]; addedCells: Record<string, string>[]; removedIds: string[] },
>(step: S, removed: Set<string>): S {
	const names = (id: string) => removed.has(id);
	if (
		!step.before.some((c) => names(c.id)) &&
		!step.after.some((c) => names(c.id)) &&
		!step.addedIds.some(names) &&
		!step.removedIds.some(names)
	) {
		return step;
	}
	const paired = step.addedIds.length > 0 ? step.addedIds : step.removedIds;
	return {
		...step,
		before: step.before.filter((change) => !names(change.id)),
		after: step.after.filter((change) => !names(change.id)),
		addedIds: step.addedIds.filter((id) => !names(id)),
		removedIds: step.removedIds.filter((id) => !names(id)),
		addedCells: step.addedCells.filter((_, index) => paired[index] === undefined || !names(paired[index])),
	};
}

// mergePageRows writes a page of rows read from position `start` into rows. A row that
// savedSince says was saved after the page was requested, and that still sits at the same
// position, keeps what rows holds: the page read it before the save. A row whose ID rows
// already holds at another position is skipped, so no ID appears twice. The positions of
// the held IDs are read once and kept current as the page is written, so a page costs the
// cached rows one pass, not one per incoming row.
export function mergePageRows(
	rows: (DatasetRow | undefined)[],
	start: number,
	page: DatasetRow[],
	savedSince: (id: string) => boolean,
): (DatasetRow | undefined)[] {
	const positions = new Map<string, number>();
	rows.forEach((existing, index) => {
		if (existing && !positions.has(existing.id)) positions.set(existing.id, index);
	});
	page.forEach((row, offset) => {
		const at = start + offset;
		const previous = rows[at];
		if (previous?.id === row.id && savedSince(row.id)) return;
		// A row held at another position is not written a second time, so an ID shows once.
		const held = positions.get(row.id);
		if (held !== undefined && held !== at) return;
		if (previous && positions.get(previous.id) === at) positions.delete(previous.id);
		rows[at] = row;
		positions.set(row.id, at);
	});
	return rows;
}

// visibleTotal is the row count the grid shows after a page read: the server's count plus the
// rows added on screen that the server has not answered for. Those rows may already be in the
// server's count, so the sum is a guess while any is open, and the grid reads the last page
// again once none is. With none open the server's count is exact and is the total.
export function visibleTotal(serverTotal: number, pendingOpen: number): number {
	return serverTotal + Math.max(0, pendingOpen);
}

// dropRowsFrom removes the cached rows at position `count` or beyond, in place. The server's
// count is exact once no added row is open, so a row cached past it (held at a position a
// double-counted total reserved) is not a row at that position, and keeping it would make
// mergePageRows skip the same row arriving at its real, lower position.
export function dropRowsFrom(rows: (DatasetRow | undefined)[], count: number): (DatasetRow | undefined)[] {
	if (rows.length > count) rows.length = Math.max(0, count);
	return rows;
}

// onlyPlaceholders returns a copy of rows that holds just the rows isPlaceholder accepts, at
// the positions they hold. A re-read after an uncertain delete starts from it, so the
// positions in the fresh pages replace every cached row, and a row removed on the server
// cannot stay in place or make mergePageRows skip the row that moved up into its position.
export function onlyPlaceholders(rows: (DatasetRow | undefined)[], isPlaceholder: (id: string) => boolean): (DatasetRow | undefined)[] {
	const kept: (DatasetRow | undefined)[] = [];
	rows.forEach((row, index) => {
		if (row && isPlaceholder(row.id)) kept[index] = row;
	});
	return kept;
}

// insertAddedRows puts rows the server just added in rows, after the `total` rows shown and
// before the last `pendingOpen` of them, the rows added on screen whose save is still queued
// behind this one: the server stores them after these. It returns rows and the position the
// added rows start at.
export function insertAddedRows(
	rows: (DatasetRow | undefined)[],
	total: number,
	pendingOpen: number,
	added: DatasetRow[],
): { rows: (DatasetRow | undefined)[]; at: number } {
	const at = Math.max(0, total - pendingOpen);
	if (at < rows.length) {
		rows.splice(at, 0, ...added);
	} else {
		added.forEach((row, offset) => {
			rows[at + offset] = row;
		});
	}
	return { rows, at };
}

// loadInBatches loads items `size` at a time, each batch after the previous one has
// settled. Before each batch it asks `current` whether the view the items were listed for
// is still shown, and stops when it is not, so a view change ends the loads started for
// the previous view.
export async function loadInBatches<T>(
	items: T[],
	size: number,
	load: (item: T) => Promise<unknown>,
	current: () => boolean,
): Promise<void> {
	for (let start = 0; start < items.length; start += size) {
		if (!current()) return;
		await Promise.all(items.slice(start, start + size).map(load));
	}
}

// pagesCovering lists the page numbers that hold rows `first` to `last`, both included.
export function pagesCovering(first: number, last: number, pageSize: number): number[] {
	const pages: number[] = [];
	if (last < first) return pages;
	for (let page = Math.floor(Math.max(0, first) / pageSize); page <= Math.floor(last / pageSize); page++) pages.push(page);
	return pages;
}
// One folder in the sidebar tree, with the folders and the datasets directly in it.
export interface DatasetTreeNode<F, D> {
	folder: F;
	folders: DatasetTreeNode<F, D>[];
	datasets: D[];
}

// buildDatasetTree lays folders and datasets out for the sidebar: the top-level
// folders, each with what it holds, then the datasets in no folder (`root`). A folder
// or a dataset whose parent is not in the list is shown at the top level, so nothing
// can go missing. With a search, a folder whose name matches keeps everything under
// it; any other folder keeps only what matches below it, and is left out when
// nothing does.
export function buildDatasetTree<
	F extends { id: string; name: string; parent_id?: string },
	D extends { name: string; folder_id?: string },
>(folders: F[], datasets: D[], search: string): { folders: DatasetTreeNode<F, D>[]; root: D[] } {
	const query = search.trim().toLowerCase();
	const matches = (name: string) => !query || name.toLowerCase().includes(query);
	const known = new Set(folders.map((folder) => folder.id));
	const childFolders = new Map<string, F[]>();
	const top: F[] = [];
	for (const folder of folders) {
		if (!folder.parent_id || !known.has(folder.parent_id) || folder.parent_id === folder.id) {
			top.push(folder);
			continue;
		}
		childFolders.set(folder.parent_id, [...(childFolders.get(folder.parent_id) ?? []), folder]);
	}
	const inFolder = new Map<string, D[]>();
	const root: D[] = [];
	for (const dataset of datasets) {
		if (!dataset.folder_id || !known.has(dataset.folder_id)) {
			if (matches(dataset.name)) root.push(dataset);
			continue;
		}
		inFolder.set(dataset.folder_id, [...(inFolder.get(dataset.folder_id) ?? []), dataset]);
	}
	// `seen` stops a loop in stored data from recursing forever.
	const seen = new Set<string>();
	const build = (folder: F, keepAll: boolean): DatasetTreeNode<F, D> | null => {
		if (seen.has(folder.id)) return null;
		seen.add(folder.id);
		const all = keepAll || (query !== "" && matches(folder.name));
		const nested = (childFolders.get(folder.id) ?? [])
			.map((child) => build(child, all))
			.filter((node): node is DatasetTreeNode<F, D> => node !== null);
		const own = (inFolder.get(folder.id) ?? []).filter((dataset) => all || matches(dataset.name));
		if (query && !all && nested.length === 0 && own.length === 0) return null;
		return { folder, folders: nested, datasets: own };
	};
	return {
		folders: top.map((folder) => build(folder, false)).filter((node): node is DatasetTreeNode<F, D> => node !== null),
		root,
	};
}

// folderWithDescendants is a folder's ID with the ID of every folder below it: the
// places that folder cannot be moved into.
export function folderWithDescendants(folders: { id: string; parent_id?: string }[], id: string): Set<string> {
	const found = new Set([id]);
	let grew = true;
	while (grew) {
		grew = false;
		for (const folder of folders) {
			if (folder.parent_id && found.has(folder.parent_id) && !found.has(folder.id)) {
				found.add(folder.id);
				grew = true;
			}
		}
	}
	return found;
}
const FILE_STRING_FIELDS = ["id", "name", "content_type", "url"] as const;

function isDatasetFile(entry: unknown): entry is DatasetFile {
	if (typeof entry !== "object" || entry === null || Array.isArray(entry)) return false;
	const file = entry as Record<string, unknown>;
	if (file.size !== undefined && typeof file.size !== "number") return false;
	return FILE_STRING_FIELDS.every((field) => file[field] === undefined || typeof file[field] === "string");
}

// parseFileCell reads a file cell's list of files. A cell that does not hold one, or whose
// list has an entry that is not a file, reads as empty: pasted text is drawn before the
// server checks it.
export function parseFileCell(text: string): DatasetFile[] {
	if (!text) return [];
	try {
		const parsed: unknown = JSON.parse(text);
		return Array.isArray(parsed) && parsed.every(isDatasetFile) ? parsed : [];
	} catch {
		return [];
	}
}

// fileCellText writes a list of files as a cell's text. No files is an empty cell.
export function fileCellText(files: DatasetFile[]): string {
	return files.length === 0 ? "" : JSON.stringify(files);
}

const IMAGE_TYPES = ["image/png", "image/jpeg", "image/gif", "image/webp", "image/avif", "image/bmp"];
const IMAGE_EXTENSIONS = /\.(png|jpe?g|gif|webp|avif|bmp)$/i;

// isImageFile reports whether a file can be shown as a picture: by its type, or by
// its name when it has no type. SVG is left out: it can carry script.
export function isImageFile(file: DatasetFile): boolean {
	if (file.content_type) return IMAGE_TYPES.includes(file.content_type.toLowerCase());
	return IMAGE_EXTENSIONS.test(file.name ?? file.url ?? "");
}
// One field of a row as it was and as it became.
export interface FieldChange {
	columnId: string;
	before?: string;
	after?: string;
}

// changedFields is what differs between two states of a row, field by field. A field
// that is empty on both sides is left out. A row that was added or removed has one
// side only, so every field it holds is listed.
export function changedFields(before: Record<string, string> = {}, after: Record<string, string> = {}): FieldChange[] {
	return [...new Set([...Object.keys(before), ...Object.keys(after)])]
		.filter((columnId) => (before[columnId] ?? "") !== (after[columnId] ?? ""))
		.map((columnId) => ({ columnId, before: before[columnId], after: after[columnId] }));
}
// The most row IDs the gateway takes in one request that deletes rows or changes a
// split's rows.
export const MAX_ROWS_PER_REQUEST = 1000;

// inRowBatches sends a list of row IDs as requests of at most MAX_ROWS_PER_REQUEST
// each, one after another. It stops at the first request that fails.
export async function inRowBatches(ids: string[], send: (part: string[]) => Promise<unknown>): Promise<void> {
	for (let start = 0; start < ids.length; start += MAX_ROWS_PER_REQUEST) {
		await send(ids.slice(start, start + MAX_ROWS_PER_REQUEST));
	}
}