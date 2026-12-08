import { describe, expect, it } from "vitest";
import { DATASET_COLUMN_TYPES } from "@/lib/types/evalDatasets";
import {
	columnTypesLeft,
	datasetTabCounts,
	datasetExportUrl,
	defaultImportTargets,
	importMapping,
	isReservedVariableName,
	isStructuredColumn,
	newColumnType,
	parseTags,
	planCellEdits,
	deleteTargetRemoved,
	pasteTargetRemoved,
	planPaste,
	versionLabel,
	previousCells,
	UndoHistory,
	removeAt,
	pagesCovering,
	pagesHolding,
	loadInBatches,
	selectedRowIds,
	renameRowIds,
	buildDatasetTree,
	folderWithDescendants,
	parseFileCell,
	fileCellText,
	isImageFile,
	dropUnchangedEdits,
	deleteInChunks,
	mergePageRows,
	onlyPlaceholders,
	insertAddedRows,
	dropRowsFrom,
	visibleTotal,
	selectedLoadedRowIds,
	sendInChunks,
	removalMovesRows,
	savedRowIndex,
	totalAfterRemoval,
	rangeLoaded,
	readAfterLoad,
	withoutRows,
	unescapeCsvHeader,
	importFieldCount,
	positionalImportTargets,
	changedFields,
	inRowBatches,
} from "./datasetUtils";

describe("datasetUtils", () => {
	it("knows which columns hold JSON", () => {
		expect(isStructuredColumn("expected_tool_calls")).toBe(true);
		expect(isStructuredColumn("conversation_history")).toBe(true);
		expect(isStructuredColumn("tags")).toBe(true);
		expect(isStructuredColumn("input")).toBe(false);
		expect(isStructuredColumn("variable")).toBe(false);
	});

	it("reserves the variable names typed columns fill", () => {
		expect(isReservedVariableName("input")).toBe(true);
		expect(isReservedVariableName(" history ")).toBe(true);
		expect(isReservedVariableName("conversation_history")).toBe(false);
		expect(isReservedVariableName("context")).toBe(false);
	});

	it("offers each typed column once and variable always", () => {
		const left = columnTypesLeft(DATASET_COLUMN_TYPES, ["input", "variable", "tags"]);
		expect(left).not.toContain("input");
		expect(left).not.toContain("tags");
		expect(left).toContain("variable");
		expect(left).toContain("output");
		// A column being edited keeps its own type on offer.
		expect(columnTypesLeft(DATASET_COLUMN_TYPES, ["input"], "input")).toContain("input");
	});

	it("parses tags without blanks or repeats", () => {
		expect(parseTags(" golden, support ,,golden")).toEqual(["golden", "support"]);
		expect(parseTags("")).toEqual([]);
	});

	it("builds export links", () => {
		expect(datasetExportUrl("d1", "csv")).toMatch(/\/evals\/datasets\/d1\/export\?format=csv$/);
		expect(datasetExportUrl("d1", "jsonl", 3, "s1")).toMatch(/format=jsonl&version=3&split=s1$/);
	});

	it("labels versions", () => {
		expect(versionLabel({ number: 4 })).toBe("v4");
		expect(versionLabel({ number: 5, name: "Baseline" })).toBe("v5 · Baseline");
	});

	it("starts an import from the suggested mapping", () => {
		const targets = defaultImportTargets(["Question", "persona", "output", "", "persona"], ["c1", "", "", "", ""], ["input"]);
		expect(targets).toEqual([
			{ kind: "column", columnId: "c1" },
			{ kind: "new", name: "persona", type: "variable" },
			// A field named like a column type becomes that typed column.
			{ kind: "new", name: "output", type: "output" },
			{ kind: "skip" },
			// The same new name is used once.
			{ kind: "skip" },
		]);
		expect(importMapping(targets)).toEqual([
			{ index: 0, column_id: "c1" },
			{ index: 1, name: "persona", type: "variable" },
			{ index: 2, name: "output", type: "output" },
		]);
		expect(importMapping([{ kind: "skip" }])).toBeNull();
	});

	it("types the columns of an empty dataset from the CSV header", () => {
		const targets = defaultImportTargets(["input", "Expected Output", "history", "input", "notes"], ["", "", "", "", ""]);
		expect(targets).toEqual([
			{ kind: "new", name: "input", type: "input" },
			{ kind: "new", name: "Expected Output", type: "expected_output" },
			{ kind: "new", name: "history", type: "conversation_history" },
			// A dataset has one column of each type, so a second input is left out.
			{ kind: "skip" },
			{ kind: "new", name: "notes", type: "variable" },
		]);
		expect(newColumnType("input", ["input"])).toBeNull();
		expect(newColumnType("  ", [])).toBeNull();
		expect(newColumnType("tags", [])).toBe("tags");
	});
});
describe("planCellEdits", () => {
	const columnIds = ["c-in", "c-out"];
	const rows = ["r0", "r1", undefined];
	const indexOf = (id: string) => rows.indexOf(id);

	it("groups edits of the same row into one patch and keeps row order", () => {
		const plan = planCellEdits(
			[
				{ col: 1, id: "r1", value: "b" },
				{ col: 0, id: "r0", value: "a" },
				{ col: 0, id: "r1", value: "" },
			],
			columnIds,
			indexOf,
		);
		expect(plan).toEqual([
			{ index: 0, id: "r0", cells: { "c-in": "a" } },
			{ index: 1, id: "r1", cells: { "c-out": "b", "c-in": "" } },
		]);
	});

	it("saves an edit to the row it was made on after the rows above it moved", () => {
		// r0 was deleted while the edit of r1 waited: r1 is now first and r2 second.
		const moved = ["r1", "r2"];
		expect(planCellEdits([{ col: 0, id: "r1", value: "x" }], columnIds, (id) => moved.indexOf(id))).toEqual([
			{ index: 0, id: "r1", cells: { "c-in": "x" } },
		]);
	});

	it("keeps an edit to a row that is no longer loaded, and drops one to a missing column", () => {
		expect(
			planCellEdits(
				[
					{ col: 5, id: "r0", value: "x" },
					{ col: 0, id: "gone", value: "y" },
				],
				columnIds,
				indexOf,
			),
		).toEqual([{ index: -1, id: "gone", cells: { "c-in": "y" } }]);
	});
});

describe("pasteTargetRemoved", () => {
	it("is true when the total fell below what it was when the paste began", () => {
		expect(pasteTargetRemoved([0, 100], 101, 100)).toBe(true);
		expect(pasteTargetRemoved([0, 99], 101, 100)).toBe(true);
	});

	it("is true when a row above the target was removed, which moves a row into the target", () => {
		expect(pasteTargetRemoved([0, 98], 101, 100)).toBe(true);
		expect(pasteTargetRemoved([0, 100], 102, 101)).toBe(true);
	});

	it("is false when the total is unchanged or grew", () => {
		expect(pasteTargetRemoved([0, 99], 101, 101)).toBe(false);
		expect(pasteTargetRemoved([0, 99], 101, 102)).toBe(false);
	});

	it("keeps appending lines that start past the last row", () => {
		expect(pasteTargetRemoved([0, 101], 101, 100)).toBe(false);
		expect(pasteTargetRemoved([0, 101], 101, 101)).toBe(false);
	});
});

describe("deleteTargetRemoved", () => {
	it("is true when the total fell while a selected row was among the rows counted at the start", () => {
		expect(deleteTargetRemoved([3, 100], 101, 100)).toBe(true);
		expect(deleteTargetRemoved([0], 101, 100)).toBe(true);
	});

	it("is false when the total is unchanged or grew, or nothing is selected", () => {
		expect(deleteTargetRemoved([3, 100], 101, 101)).toBe(false);
		expect(deleteTargetRemoved([3], 101, 102)).toBe(false);
		expect(deleteTargetRemoved([], 101, 100)).toBe(false);
	});

	it("ignores rows selected past the rows counted at the start", () => {
		expect(deleteTargetRemoved([101], 101, 100)).toBe(false);
	});

	it("takes a selection of every row of a very large dataset", () => {
		const all = Array.from({ length: 600_000 }, (_, index) => index);
		expect(deleteTargetRemoved(all, 600_000, 599_999)).toBe(true);
		expect(deleteTargetRemoved(all, 600_000, 600_000)).toBe(false);
	});
});

describe("planPaste", () => {
	const columnIds = ["c-in", "c-out"];

	it("writes over existing rows and appends what runs past the last row", () => {
		const plan = planPaste(
			[1, 1],
			[
				["x", "ignored: no third column"],
				["y", ""],
				["z", ""],
			],
			columnIds,
			["r0", "r1"],
			2,
		);
		expect(plan?.updates).toEqual([{ index: 1, id: "r1", cells: { "c-out": "x" } }]);
		expect(plan?.rows).toEqual([{ "c-out": "y" }, { "c-out": "z" }]);
	});

	it("refuses the whole paste when a row inside the dataset is not loaded", () => {
		expect(planPaste([0, 0], [["a"], ["b"]], columnIds, ["r0", undefined], 2)).toBeNull();
		expect(planPaste([0, 0], [["a"], ["b"], ["c"]], columnIds, ["r0", undefined], 2)).toBeNull();
	});

	it("keeps lines past the starting count as appends when the grid holds more rows by then", () => {
		const loaded = ["r0", "r1", "r2"];
		const plan = planPaste([0, 1], [["a"], ["b"]], ["c-in"], loaded, 2);
		expect(plan?.updates).toEqual([{ index: 1, id: "r1", cells: { "c-in": "a" } }]);
		expect(plan?.rows).toEqual([{ "c-in": "b" }]);
	});

	it("turns a paste to the right of the last column into nothing", () => {
		expect(planPaste([2, 0], [["a"]], columnIds, ["r0"], 1)).toEqual({ updates: [], rows: [] });
	});
});
describe("previousCells", () => {
	it("captures what each changed cell held, with an empty string for a cell that was empty", () => {
		const rows: Record<string, Record<string, string>> = { r0: { a: "old", b: "keep" } };
		expect(
			previousCells(
				[
					{ id: "r0", cells: { a: "new", c: "added" } },
					{ id: "gone", cells: { a: "x" } },
				],
				(id) => rows[id],
			),
		).toEqual([{ id: "r0", cells: { a: "old", c: "" } }]);
	});
});

describe("UndoHistory", () => {
	it("moves steps between undo and redo, and a new step clears redo", () => {
		const history = new UndoHistory<string>(2);
		history.push("a");
		history.push("b");
		history.push("c");
		expect(history.takeUndo()).toBe("c");
		history.pushRedo("c");
		expect(history.takeRedo()).toBe("c");
		history.pushUndo("c");
		expect(history.takeUndo()).toBe("c");
		history.pushRedo("c");
		history.push("d");
		expect(history.takeRedo()).toBeUndefined();
		expect(history.takeUndo()).toBe("d");
		expect(history.takeUndo()).toBe("b");
		// The limit of two dropped the oldest step.
		expect(history.takeUndo()).toBeUndefined();
	});

	it("renames a row in every step, so a step made on a row that is added again finds it", () => {
		type Step = { before: { id: string; cells: Record<string, string> }[]; after: { id: string; cells: Record<string, string> }[] };
		const history = new UndoHistory<Step>();
		const typed: Step = { before: [{ id: "r1", cells: { a: "" } }], after: [{ id: "r1", cells: { a: "typed" } }] };
		const other: Step = { before: [{ id: "r0", cells: { a: "" } }], after: [{ id: "r0", cells: { a: "x" } }] };
		history.push(other);
		history.pushRedo(typed);
		const renamed = new Map([["r1", "r2"]]);
		history.map((step) => ({ before: renameRowIds(step.before, renamed), after: renameRowIds(step.after, renamed) }));
		expect(history.takeRedo()).toEqual({ before: [{ id: "r2", cells: { a: "" } }], after: [{ id: "r2", cells: { a: "typed" } }] });
		expect(history.takeUndo()).toEqual(other);
	});

	it("drops a step written for a history that was cleared since", () => {
		const history = new UndoHistory<string>();
		history.push("a");
		const epoch = history.epoch;
		history.clear();
		history.push("late", epoch);
		history.pushUndo("late", epoch);
		history.pushRedo("late", epoch);
		expect(history.takeUndo()).toBeUndefined();
		expect(history.takeRedo()).toBeUndefined();
		// A rewrite for the old history leaves the steps of the new one as they are.
		history.push("b", history.epoch);
		history.pushRedo("c", history.epoch);
		history.map((step) => `${step}!`, epoch);
		expect(history.takeUndo()).toBe("b");
		expect(history.takeRedo()).toBe("c");
		history.push("d", history.epoch);
		history.pushRedo("e", history.epoch);
		history.map((step) => `${step}!`, history.epoch);
		expect(history.takeUndo()).toBe("d!");
		expect(history.takeRedo()).toBe("e!");
	});
});

describe("selectedRowIds", () => {
	it("gives the ID of every selected row and names the positions that are not loaded", () => {
		const rowIds: (string | undefined)[] = ["r0", undefined, "r2"];
		expect(selectedRowIds([0, 2], rowIds)).toEqual({ ids: ["r0", "r2"], missing: [] });
		expect(selectedRowIds([0, 1, 5], rowIds)).toEqual({ ids: ["r0"], missing: [1, 5] });
	});
});

describe("pagesHolding", () => {
	it("lists each page that holds one of the positions once, in order", () => {
		expect(pagesHolding([250, 3, 99, 100, 101], 100)).toEqual([0, 1, 2]);
		expect(pagesHolding([], 100)).toEqual([]);
	});
});
describe("removeAt", () => {
	it("moves later rows up and keeps the gaps of rows that are not loaded", () => {
		const rows: (string | undefined)[] = ["a", "b"];
		rows[3] = "d";
		rows[5] = "f";
		const next = removeAt(rows, [1, 3]);
		expect(next[0]).toBe("a");
		expect(1 in next).toBe(false);
		expect(2 in next).toBe(false);
		expect(next[3]).toBe("f");
		expect(next.length).toBe(4);
	});
});

describe("loadInBatches", () => {
	it("loads batch after batch, and starts no batch once the view it was for is gone", async () => {
		const loaded: number[] = [];
		let current = true;
		await loadInBatches(
			[0, 1, 2, 3, 4],
			2,
			async (page) => {
				loaded.push(page);
				if (page === 1) current = false;
			},
			() => current,
		);
		expect(loaded).toEqual([0, 1]);
		current = true;
		loaded.length = 0;
		await loadInBatches(
			[0, 1, 2],
			2,
			async (page) => void loaded.push(page),
			() => current,
		);
		expect(loaded).toEqual([0, 1, 2]);
	});

	it("starts the next batch only once the one before it has settled", async () => {
		const loaded: number[] = [];
		let release = () => {};
		const gate = new Promise<void>((resolve) => {
			release = resolve;
		});
		let current = true;
		const load = (page: number) => {
			loaded.push(page);
			return page < 2 ? gate : Promise.resolve();
		};
		const run = loadInBatches([0, 1, 2, 3], 2, load, () => current);
		await Promise.resolve();
		await Promise.resolve();
		expect(loaded).toEqual([0, 1]);
		release();
		await run;
		expect(loaded).toEqual([0, 1, 2, 3]);

		// A view that changes while a batch is held starts no batch after it.
		loaded.length = 0;
		let releaseHeld = () => {};
		const held = new Promise<void>((resolve) => {
			releaseHeld = resolve;
		});
		const stopped = loadInBatches(
			[0, 1, 2, 3],
			2,
			(page) => {
				loaded.push(page);
				return page < 2 ? held : Promise.resolve();
			},
			() => current,
		);
		await Promise.resolve();
		current = false;
		releaseHeld();
		await stopped;
		expect(loaded).toEqual([0, 1]);
	});
});

describe("pagesCovering", () => {
	it("lists the pages a row range touches, and nothing for an empty range", () => {
		expect(pagesCovering(0, 99, 100)).toEqual([0]);
		expect(pagesCovering(-20, 250, 100)).toEqual([0, 1, 2]);
		expect(pagesCovering(100, 100, 100)).toEqual([1]);
		expect(pagesCovering(5, 4, 100)).toEqual([]);
	});
});
describe("buildDatasetTree", () => {
	const folders = [
		{ id: "f1", name: "Support" },
		{ id: "f2", name: "Agents" },
		{ id: "f3", name: "Refunds", parent_id: "f1" },
		{ id: "f4", name: "Lost", parent_id: "gone" },
	];
	const datasets = [
		{ id: "d1", name: "Tickets", folder_id: "f1" },
		{ id: "d2", name: "Smoke" },
		{ id: "d3", name: "Orphan", folder_id: "gone" },
		{ id: "d4", name: "Chargebacks", folder_id: "f3" },
	];
	const shape = (nodes: ReturnType<typeof buildDatasetTree<(typeof folders)[number], (typeof datasets)[number]>>["folders"]): unknown =>
		nodes.map((node) => [node.folder.name, node.datasets.map((dataset) => dataset.id), shape(node.folders)]);

	it("nests folders, and shows anything whose parent is gone at the top level", () => {
		const tree = buildDatasetTree(folders, datasets, "");
		expect(shape(tree.folders)).toEqual([
			["Support", ["d1"], [["Refunds", ["d4"], []]]],
			["Agents", [], []],
			["Lost", [], []],
		]);
		expect(tree.root.map((dataset) => dataset.id)).toEqual(["d2", "d3"]);
	});

	it("keeps the path to a match, and everything under a folder whose name matches", () => {
		expect(shape(buildDatasetTree(folders, datasets, "chargeb").folders)).toEqual([["Support", [], [["Refunds", ["d4"], []]]]]);
		expect(shape(buildDatasetTree(folders, datasets, " SUPP ").folders)).toEqual([["Support", ["d1"], [["Refunds", ["d4"], []]]]]);
		const smoke = buildDatasetTree(folders, datasets, "smoke");
		expect(smoke.folders).toEqual([]);
		expect(smoke.root.map((dataset) => dataset.id)).toEqual(["d2"]);
	});

	it("lists a folder with every folder below it", () => {
		expect([...folderWithDescendants(folders, "f1")].sort()).toEqual(["f1", "f3"]);
		expect([...folderWithDescendants(folders, "f2")]).toEqual(["f2"]);
	});
});
describe("file cells", () => {
	it("reads a cell's list of files and survives a cell that is not one", () => {
		expect(
			parseFileCell(
				'[{"id":"f1","name":"a.png","content_type":"image/png","url":"/api/x"},{"url":"https://example.com/b.pdf","name":"b.pdf"}]',
			),
		).toHaveLength(2);
		expect(parseFileCell("")).toEqual([]);
		expect(parseFileCell("not json")).toEqual([]);
		expect(parseFileCell('{"id":"f1"}')).toEqual([]);
		expect(parseFileCell("[null]")).toEqual([]);
		expect(parseFileCell('[{"name":"a.png"},"x"]')).toEqual([]);
		expect(parseFileCell('[{"name":5}]')).toEqual([]);
		expect(parseFileCell('[{"name":"a.png","size":"big"}]')).toEqual([]);
	});

	it("writes an empty list as an empty cell", () => {
		expect(fileCellText([])).toBe("");
		expect(JSON.parse(fileCellText([{ url: "https://example.com/a.png", name: "a.png" }]))).toEqual([
			{ url: "https://example.com/a.png", name: "a.png" },
		]);
	});

	it("tells images from other files by type, and by extension when there is no type", () => {
		expect(isImageFile({ name: "a.bin", content_type: "image/png" })).toBe(true);
		expect(isImageFile({ name: "photo.JPG" })).toBe(true);
		expect(isImageFile({ name: "doc.pdf", content_type: "application/pdf" })).toBe(false);
		expect(isImageFile({ name: "vector.svg", content_type: "image/svg+xml" })).toBe(false);
	});

	it("lets a dataset have many file columns", () => {
		expect(columnTypesLeft(DATASET_COLUMN_TYPES, ["file", "input"])).toContain("file");
		expect(isStructuredColumn("file")).toBe(false);
	});
});

describe("grid edits", () => {
	it("dropUnchangedEdits keeps only edits that change the cell as it stands when the edit runs", () => {
		const cells: Record<string, Record<string, string>> = { r1: { c: "A" }, r2: { c: "B" } };
		const cellOf = (id: string, col: number) => (cells[id] ? (cells[id][["c"][col]] ?? "") : undefined);
		const edits = [
			{ col: 0, id: "r1", value: "A" },
			{ col: 0, id: "r2", value: "A" },
			{ col: 0, id: "unloaded", value: "A" },
		];
		expect(dropUnchangedEdits(edits, cellOf)).toEqual([
			{ col: 0, id: "r2", value: "A" },
			{ col: 0, id: "unloaded", value: "A" },
		]);
		// A to B was queued and has since applied: going back to A is a change again.
		cells.r1.c = "B";
		expect(dropUnchangedEdits([{ col: 0, id: "r1", value: "A" }], cellOf)).toEqual([{ col: 0, id: "r1", value: "A" }]);
	});

	it("deleteInChunks reports the rows earlier chunks deleted when a later one fails", async () => {
		const calls: string[][] = [];
		const failure = new Error("chunk 2 failed");
		const result = await deleteInChunks(["a", "b", "c", "d", "e"], 2, async (part) => {
			calls.push(part);
			if (calls.length === 2) throw failure;
		});
		expect(calls).toEqual([
			["a", "b"],
			["c", "d"],
		]);
		expect(result).toEqual({ done: ["a", "b"], failed: true, error: failure, complete: false });
		expect(await deleteInChunks(["a", "b", "c"], 2, async () => undefined)).toEqual({
			done: ["a", "b", "c"],
			failed: false,
			error: undefined,
			complete: true,
		});
	});

	it("mergePageRows keeps a row saved after the page was requested", () => {
		const row = (id: string, value: string) => ({ id, seq: 0, cells: { c: value }, created_at: "" });
		const rows = [row("a", "saved"), row("b", "old"), undefined];
		const merged = mergePageRows(rows, 0, [row("a", "stale"), row("b", "fresh"), row("c", "new")], (id) => id === "a");
		expect(merged.map((r) => r?.cells.c)).toEqual(["saved", "fresh", "new"]);
		// A saved row the page holds at another position is not kept in its place.
		const moved = mergePageRows([row("x", "other")], 0, [row("a", "stale")], (id) => id === "a");
		expect(moved[0]?.id).toBe("a");
	});

	it("mergePageRows does not write a row it already holds at another position", () => {
		const row = (id: string, value: string) => ({ id, seq: 0, cells: { c: value }, created_at: "" });
		const rows = [row("a", "a"), row("b", "b"), undefined, row("new", "from paste")];
		const merged = mergePageRows(rows, 0, [row("a", "a"), row("b", "b"), row("new", "from page")], () => false);
		expect(merged.filter((r) => r?.id === "new")).toHaveLength(1);
		expect(merged[3]?.cells.c).toBe("from paste");
	});

	it("mergePageRows looks the cached rows over once for a page, however many rows it holds", () => {
		const row = (id: string) => ({ id, seq: 0, cells: {}, created_at: "" });
		const size = 20_000;
		let touched = 0;
		const rows = new Proxy([] as (ReturnType<typeof row> | undefined)[], {
			get(target, key, receiver) {
				if (typeof key === "string" && /^\d+$/.test(key)) touched += 1;
				return Reflect.get(target, key, receiver);
			},
			has(target, key) {
				if (typeof key === "string" && /^\d+$/.test(key)) touched += 1;
				return Reflect.has(target, key);
			},
		});
		rows[size - 1] = row("last");
		const page = Array.from({ length: 100 }, (_, offset) => row(`p${offset}`));
		touched = 0;
		mergePageRows(rows, 10_000, page, () => false);
		expect(rows[10_050]?.id).toBe("p50");
		expect(touched).toBeLessThan(size * 5);
		// An ID the merge itself wrote is held at that position for the rest of the page.
		const twice = mergePageRows([undefined, undefined, undefined], 0, [row("x"), row("y"), row("x")], () => false);
		expect(twice.map((r) => r?.id)).toEqual(["x", "y", undefined]);
		// A row replaced by the merge no longer counts as held where it was.
		const replaced = mergePageRows([row("a"), row("b")], 0, [row("x"), row("a")], () => false);
		expect(replaced.map((r) => r?.id)).toEqual(["x", "a"]);
	});

	it("a re-read after an uncertain delete shows the rows that moved up and drops the removed one", () => {
		const row = (id: string) => ({ id, seq: 0, cells: {}, created_at: "" });
		const held = [row("a"), row("b"), row("c")];
		// The delete of "b" committed and its reply was lost: the server now holds a, c.
		const stale = mergePageRows([...held], 0, [row("a"), row("c")], () => false);
		expect(stale.map((r) => r?.id)).toEqual(["a", "b", "c"]);
		const fresh = mergePageRows(
			onlyPlaceholders(held, (id) => id.startsWith("pending-")),
			0,
			[row("a"), row("c")],
			() => false,
		);
		expect(fresh.map((r) => r?.id)).toEqual(["a", "c"]);
	});

	it("onlyPlaceholders keeps the rows added on screen at their positions", () => {
		const row = (id: string) => ({ id, seq: 0, cells: {}, created_at: "" });
		const kept = onlyPlaceholders([row("a"), row("pending-1"), row("b")], (id) => id.startsWith("pending-"));
		expect(kept[1]?.id).toBe("pending-1");
		expect(kept[0]).toBeUndefined();
		expect(kept[2]).toBeUndefined();
	});

	it("positionalImportTargets maps fields to columns in order and skips the rest", () => {
		expect(positionalImportTargets(3, ["c1", "c2"])).toEqual([
			{ kind: "column", columnId: "c1" },
			{ kind: "column", columnId: "c2" },
			{ kind: "skip" },
		]);
		expect(positionalImportTargets(0, ["c1"])).toEqual([]);
	});

	it("importFieldCount follows the header, or the widest sampled record without one", () => {
		expect(importFieldCount(true, ["a"], [["1", "2", "3"]])).toBe(1);
		expect(importFieldCount(false, ["a"], [["1", "2"], ["1"]])).toBe(2);
		expect(importFieldCount(false, ["a", "b", "c"], [["1"]])).toBe(3);
	});

	it("importFieldCount offers a position for every dataset column when the sample is narrower", () => {
		const width = importFieldCount(false, ["a"], [["1", "2"]], 4);
		expect(width).toBe(4);
		expect(positionalImportTargets(width, ["c1", "c2", "c3", "c4"])[3]).toEqual({ kind: "column", columnId: "c4" });
		expect(importFieldCount(true, ["a"], [["1", "2"]], 4)).toBe(1);
	});

	it("insertAddedRows places added rows before the rows still on their way to the server", () => {
		const row = (id: string) => ({ id, seq: 0, cells: {}, created_at: "" });
		const rows = [row("a"), row("pending-0")];
		const { rows: next, at } = insertAddedRows(rows, 2, 1, [row("p1"), row("p2")]);
		expect(at).toBe(1);
		expect(next.map((r) => r?.id)).toEqual(["a", "p1", "p2", "pending-0"]);
		// With nothing on its way, they go after the last row, even when the rows before it are not loaded.
		const sparse: ({ id: string; seq: number; cells: Record<string, string>; created_at: string } | undefined)[] = [row("a")];
		const appended = insertAddedRows(sparse, 3, 0, [row("p1")]);
		expect(appended.at).toBe(3);
		expect(appended.rows[3]?.id).toBe("p1");
		expect(appended.rows.length).toBe(4);
	});
});
describe("added rows counted twice", () => {
	const row = (id: string) => ({ id, seq: 0, cells: {}, created_at: "" });
	it("visibleTotal adds each open added row once, and none when none is open", () => {
		expect(visibleTotal(5, 0)).toBe(5);
		expect(visibleTotal(5, 2)).toBe(7);
	});
	it("a confirmed row cached past the server count is dropped so it shows at its real position", () => {
		// Server holds a,b,c (count 3). A double-counted total put the new row at index 4.
		const rows: ReturnType<typeof row>[] = [row("a"), row("b"), row("c")];
		(rows as unknown[])[4] = row("new");
		dropRowsFrom(rows, 3);
		expect(rows.length).toBe(3);
		// The page read now delivers the row at its real position, and it is not skipped.
		mergePageRows(rows, 0, [row("a"), row("b"), row("c"), row("new")], () => false);
		expect(rows[3]?.id).toBe("new");
	});
	it("mergePageRows alone skips a row held at a higher position", () => {
		const rows: (ReturnType<typeof row> | undefined)[] = [row("a")];
		rows[4] = row("new");
		mergePageRows(rows, 0, [row("a"), row("new")], () => false);
		expect(rows[1]).toBeUndefined();
	});
});
describe("grid writes that outlive their view", () => {
	it("selectedLoadedRowIds reads only the selected positions, leaving rows not yet confirmed out of both lists", () => {
		const row = (id: string) => ({ id });
		const rows: ({ id: string } | undefined)[] = [];
		rows[49_999] = row("far");
		expect(selectedLoadedRowIds([], rows, (id) => id.startsWith("pending-"))).toEqual({ ids: [], unloaded: [] });
		const some = [row("r0"), row("pending-1"), undefined, row("r3")];
		expect(selectedLoadedRowIds([0, 1, 2], some, (id) => id.startsWith("pending-"))).toEqual({ ids: ["r0"], unloaded: [2] });
	});

	it("sendInChunks sends no chunk after the view it was for is gone", async () => {
		const sent: number[] = [];
		let current = true;
		const result = await sendInChunks(
			3,
			async (call) => {
				sent.push(call);
				current = false;
				return true;
			},
			() => current,
		);
		expect(sent).toEqual([0]);
		expect(result).toEqual({ sent: 1, complete: false });
		// A chunk that fails stops the rest too.
		sent.length = 0;
		expect(
			await sendInChunks(
				3,
				async (call) => (sent.push(call), call < 1),
				() => true,
			),
		).toEqual({ sent: 2, complete: false });
		expect(sent).toEqual([0, 1]);
		expect(
			await sendInChunks(
				2,
				async () => true,
				() => true,
			),
		).toEqual({ sent: 2, complete: true });
	});

	it("deleteInChunks deletes no chunk after the view it was for is gone", async () => {
		const calls: string[][] = [];
		let current = true;
		const result = await deleteInChunks(
			["a", "b", "c"],
			2,
			async (part) => {
				calls.push(part);
				current = false;
			},
			() => current,
		);
		expect(calls).toEqual([["a", "b"]]);
		expect(result).toEqual({ done: ["a", "b"], failed: false, error: undefined, complete: false });
	});

	it("totalAfterRemoval counts only the rows found here, and reads the count again when some were not", () => {
		expect(totalAfterRemoval(1, 0, 1)).toEqual({ total: 1, reread: true });
		expect(totalAfterRemoval(5, 1, 1)).toEqual({ total: 4, reread: false });
		expect(totalAfterRemoval(0, 1, 1)).toEqual({ total: 0, reread: false });
	});

	it("removalMovesRows clears positions when a removed row was not loaded, even if none was found", () => {
		expect(removalMovesRows(0, false, true)).toBe(true);
		expect(removalMovesRows(1, false, false)).toBe(true);
		expect(removalMovesRows(0, true, false)).toBe(true);
		expect(removalMovesRows(0, false, false)).toBe(false);
	});

	it("savedRowIndex finds a saved row where it sits now and leaves an unloaded one alone", () => {
		const rows: ({ id: string } | undefined)[] = [{ id: "a" }, { id: "b" }];
		expect(savedRowIndex(rows, 1, "b")).toBe(1);
		expect(savedRowIndex(rows, -1, "b")).toBe(1);
		expect(savedRowIndex(rows, 0, "b")).toBe(1);
		const sparse: ({ id: string } | undefined)[] = [];
		sparse[3] = { id: "d" };
		expect(savedRowIndex(sparse, -1, "d")).toBe(3);
		expect(savedRowIndex(sparse, -1, "x")).toBe(-1);
	});

	it("rangeLoaded is true only when every row of the range is held", () => {
		const rows: unknown[] = [];
		rows[0] = {};
		rows[2] = {};
		expect(rangeLoaded(rows, 0, 0)).toBe(true);
		expect(rangeLoaded(rows, 0, 2)).toBe(false);
		expect(rangeLoaded(rows, 2, 2)).toBe(true);
		expect(rangeLoaded(rows, 3, 2)).toBe(true);
	});

	it("readAfterLoad reads nothing when the view changed while rows were loading", async () => {
		let current = true;
		expect(
			await readAfterLoad(
				async () => undefined,
				() => current,
				() => ["cells"],
				[],
			),
		).toEqual(["cells"]);
		expect(
			await readAfterLoad(
				async () => {
					current = false;
				},
				() => current,
				() => ["new view"],
				[],
			),
		).toEqual([]);
	});

	it("withoutRows drops deleted rows from a step, with the added cells that pair with them", () => {
		const step = {
			before: [
				{ id: "A", cells: { x: "a0" } },
				{ id: "B", cells: { x: "b0" } },
			],
			after: [
				{ id: "A", cells: { x: "a1" } },
				{ id: "B", cells: { x: "b1" } },
			],
			addedIds: ["A", "P"],
			addedCells: [{ x: "a" }, { x: "p" }],
			removedIds: [] as string[],
		};
		expect(withoutRows(step, new Set(["A"]))).toEqual({
			before: [{ id: "B", cells: { x: "b0" } }],
			after: [{ id: "B", cells: { x: "b1" } }],
			addedIds: ["P"],
			addedCells: [{ x: "p" }],
			removedIds: [],
		});
		// On a redo step the added cells pair with the removed IDs.
		const redo = { before: [], after: [], addedIds: [] as string[], addedCells: [{ x: "a" }, { x: "p" }], removedIds: ["A", "P"] };
		expect(withoutRows(redo, new Set(["P"]))).toEqual({ before: [], after: [], addedIds: [], addedCells: [{ x: "a" }], removedIds: ["A"] });
		expect(withoutRows(step, new Set(["Z"]))).toBe(step);
	});
});

describe("CSV headers", () => {
	it("proposes new column names without the export's formula escape", () => {
		expect(unescapeCsvHeader("''notes")).toBe("'notes");
		expect(unescapeCsvHeader("'-id")).toBe("-id");
		expect(unescapeCsvHeader(" '=sum ")).toBe("=sum");
		expect(unescapeCsvHeader("'quoted")).toBe("'quoted");
		expect(defaultImportTargets(["''notes", "'-id", "city"], ["", "", ""])).toEqual([
			{ kind: "new", name: "'notes", type: "variable" },
			{ kind: "new", name: "-id", type: "variable" },
			{ kind: "new", name: "city", type: "variable" },
		]);
	});
});

describe("changedFields", () => {
	it("lists only the fields that differ", () => {
		expect(changedFields({ a: "1", b: "same" }, { a: "2", b: "same" })).toEqual([{ columnId: "a", before: "1", after: "2" }]);
	});

	it("lists every filled field of an added or removed row", () => {
		expect(changedFields(undefined, { a: "1", b: "" })).toEqual([{ columnId: "a", before: undefined, after: "1" }]);
		expect(changedFields({ a: "1" }, undefined)).toEqual([{ columnId: "a", before: "1", after: undefined }]);
	});
});
describe("inRowBatches", () => {
	it("sends a long list of rows as several requests of at most the limit, in order", async () => {
		const ids = Array.from({ length: 2501 }, (_, index) => `r${index}`);
		const sent: string[][] = [];
		await inRowBatches(ids, async (part) => {
			sent.push(part);
		});
		expect(sent.map((part) => part.length)).toEqual([1000, 1000, 501]);
		expect(sent.flat()).toEqual(ids);
	});

	it("stops at the first request that fails", async () => {
		const ids = Array.from({ length: 2500 }, (_, index) => `r${index}`);
		let calls = 0;
		await expect(
			inRowBatches(ids, async () => {
				calls++;
				throw new Error("refused");
			}),
		).rejects.toThrow("refused");
		expect(calls).toBe(1);
	});
});

describe("datasetTabCounts", () => {
	const dataset = { row_count: 1, splits: [{ id: "s1", row_count: 1 }] };
	it("counts the draft's rows and splits when no saved version is open", () => {
		const counts = datasetTabCounts(dataset, undefined);
		expect(counts.all).toBe(1);
		expect(counts.split("s1")).toBe(1);
	});
	it("counts a saved version's rows and leaves split counts out, which only the draft has", () => {
		const counts = datasetTabCounts(dataset, { row_count: 2 });
		expect(counts.all).toBe(2);
		expect(counts.split("s1")).toBeUndefined();
	});
});