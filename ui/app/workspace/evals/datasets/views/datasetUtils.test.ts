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
		history.map((step) => `${step}!`, epoch);
		expect(history.takeUndo()).toBeUndefined();
		expect(history.takeRedo()).toBeUndefined();
		history.push("b", history.epoch);
		history.pushRedo("c", history.epoch);
		history.map((step) => `${step}!`, history.epoch);
		expect(history.takeUndo()).toBe("b!");
		expect(history.takeRedo()).toBe("c!");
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