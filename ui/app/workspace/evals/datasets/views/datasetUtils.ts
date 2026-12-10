import type { DatasetColumnType, DatasetFile, DatasetImportColumn, DatasetVersion } from "@/lib/types/evalDatasets";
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

// defaultImportTargets starts from the server's suggestion: a matched column, or a new
// column made from the header field, or skip when no column can be made from it.
export function defaultImportTargets(header: string[], suggested: string[], existingTypes: DatasetColumnType[] = []): ImportTarget[] {
	const usedTypes = [...existingTypes];
	const taken = new Set<string>();
	return header.map((field, index) => {
		const columnId = suggested[index];
		if (columnId) return { kind: "column", columnId };
		const name = field.trim();
		const type = newColumnType(name, usedTypes);
		if (!type || taken.has(name)) return { kind: "skip" };
		taken.add(name);
		if (type !== "variable") usedTypes.push(type);
		return { kind: "new", name, type };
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

// planPaste lays pasted lines over the grid from `target` ([column, row]). Lines that
// land on existing rows become patches; lines past the last row (`total`) become new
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
// parseFileCell reads a file cell's list of files. A cell that does not hold one reads as empty.
export function parseFileCell(text: string): DatasetFile[] {
	if (!text) return [];
	try {
		const parsed: unknown = JSON.parse(text);
		return Array.isArray(parsed) ? (parsed as DatasetFile[]) : [];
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