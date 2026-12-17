// @vitest-environment jsdom
import type { ColumnConfigEntry } from "@/components/table";
import type { LogEntry, MCPToolLogEntry, Pagination } from "@/lib/types/logs";
import * as mcpPresentation from "@/lib/utils/mcpLogPresentation";
import type { ColumnDef } from "@tanstack/react-table";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { I18nextProvider } from "react-i18next";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "@/lib/i18n";
import { createMCPColumns } from "@/app/workspace/mcp-logs/views/columns";
import { MCPLogsDataTable } from "@/app/workspace/mcp-logs/views/mcpLogsTable";
import { RELATIVE_TIME_TICK_MS } from "@/lib/hooks/useRelativeTimeTick";
import { LogTimeCell } from "./columns";
import { LogsDataTable } from "./logsTable";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function createMemoryStorage(): Storage {
	const data = new Map<string, string>();
	return {
		get length() {
			return data.size;
		},
		clear: () => data.clear(),
		getItem: (key: string) => data.get(key) ?? null,
		key: (index: number) => Array.from(data.keys())[index] ?? null,
		removeItem: (key: string) => {
			data.delete(key);
		},
		setItem: (key: string, value: string) => {
			data.set(key, String(value));
		},
	};
}

const makeLog = (id: string): LogEntry =>
	({
		id,
		timestamp: "2026-06-01T12:00:00Z",
		object: "chat.completion",
		provider: "openai",
		model: "gpt-4o",
		status: "success",
	}) as LogEntry;

const makeMCPLog = (id: string): MCPToolLogEntry =>
	({
		id,
		timestamp: "2026-06-01T12:00:00Z",
		tool_name: "search_docs",
		server_label: "docs",
		source: "mcp",
		status: "success",
		arguments: JSON.stringify({ query: "bifrost gateway" }),
		latency: 42,
	}) as MCPToolLogEntry;

describe("LogsDataTable & MCPLogsDataTable row memoization and getRowId", () => {
	let container: HTMLDivElement;
	let root: Root;
	const originalResizeObserver = globalThis.ResizeObserver;

	beforeEach(() => {
		globalThis.ResizeObserver = class MockResizeObserver {
			observe() {}
			unobserve() {}
			disconnect() {}
		} as unknown as typeof ResizeObserver;
		const storage = createMemoryStorage();
		Object.defineProperty(globalThis, "localStorage", { configurable: true, value: storage });
		Object.defineProperty(window, "localStorage", { configurable: true, value: storage });
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container);
	});

	afterEach(async () => {
		await act(async () => {
			root.unmount();
		});
		container.remove();
		globalThis.ResizeObserver = originalResizeObserver;
		vi.restoreAllMocks();
	});

	it("skips re-rendering unchanged LogsDataTable rows on poll and only renders a newly prepended row", async () => {
		const rowRenders = new Map<string, number>();
		const columns: ColumnDef<LogEntry>[] = [
			{
				id: "model",
				accessorKey: "model",
				header: "Model",
				cell: ({ row }) => {
					const id = row.original.id;
					rowRenders.set(id, (rowRenders.get(id) ?? 0) + 1);
					return <span data-row-id={id}>{row.original.model}</span>;
				},
			},
		];
		const columnEntries: ColumnConfigEntry[] = [{ id: "model", visible: true, pinned: false }];
		const columnOrder = ["model"];
		const columnVisibility = {};
		const columnPinning = {};
		const pagination: Pagination = { limit: 25, offset: 0, sort_by: "timestamp", order: "desc" };
		const noop = () => {};

		const initialRows = Array.from({ length: 20 }, (_, i) => makeLog(`log-${i}`));

		const renderTable = (data: LogEntry[], loading = false) => (
			<I18nextProvider i18n={i18n}>
				<LogsDataTable
					columns={columns}
					data={data}
					totalItems={data.length}
					pagination={pagination}
					onPaginationChange={noop}
					onRowClick={() => {}}
					polling
					loading={loading}
					onRefresh={noop}
					columnEntries={columnEntries}
					columnOrder={columnOrder}
					columnVisibility={columnVisibility}
					columnPinning={columnPinning}
					onToggleColumnVisibility={noop}
					onTogglePin={noop}
					onReorderColumns={noop}
				/>
			</I18nextProvider>
		);

		await act(async () => {
			root.render(renderTable(initialRows, false));
		});
		expect(Array.from(rowRenders.values())).toEqual(Array(20).fill(1));

		// Simulate a poll tick returning the same row references (e.g. loading flag flips and fresh onRowClick closure).
		await act(async () => {
			root.render(renderTable([...initialRows], true));
		});
		expect(Array.from(rowRenders.values())).toEqual(Array(20).fill(1));

		// Simulate a poll tick prepending 1 new row while keeping the 19 existing object references.
		const newRow = makeLog("log-new");
		const nextRows = [newRow, ...initialRows.slice(0, 19)];
		await act(async () => {
			root.render(renderTable(nextRows, false));
		});

		expect(rowRenders.get("log-new")).toBe(1);
		for (let i = 0; i < 19; i++) {
			expect(rowRenders.get(`log-${i}`)).toBe(1);
		}
	});

	it("skips re-rendering unchanged MCPLogsDataTable rows on poll and computes getMCPLogPresentation once per row", async () => {
		const presentationSpy = vi.spyOn(mcpPresentation, "getMCPLogPresentation");
		const previewSpy = vi.spyOn(mcpPresentation, "getMCPArgumentPreview");

		const columns = createMCPColumns(async () => {}, false, {}, i18n.getFixedT("en", "observability"));
		const columnEntries: ColumnConfigEntry[] = [
			{ id: "status", visible: true, pinned: false },
			{ id: "tool_name", visible: true, pinned: false },
			{ id: "latency", visible: true, pinned: false },
		];
		const columnOrder = ["status", "tool_name", "latency"];
		const columnVisibility: Record<string, boolean> = {
			timestamp: false,
			source: false,
			server_label: false,
			app: false,
			cost: false,
			virtual_key: false,
			user: false,
			team: false,
			customer: false,
			business_unit: false,
			project: false,
			device: false,
		};
		const columnPinning = {};
		const pagination: Pagination = { limit: 25, offset: 0, sort_by: "timestamp", order: "desc" };
		const noop = () => {};

		const initialRows = Array.from({ length: 10 }, (_, i) => makeMCPLog(`mcp-${i}`));

		const renderTable = (data: MCPToolLogEntry[], loading = false) => (
			<I18nextProvider i18n={i18n}>
				<MCPLogsDataTable
					columns={columns}
					data={data}
					totalItems={data.length}
					pagination={pagination}
					onPaginationChange={noop}
					onRowClick={() => {}}
					polling
					loading={loading}
					onRefresh={noop}
					columnEntries={columnEntries}
					columnOrder={columnOrder}
					columnVisibility={columnVisibility}
					columnPinning={columnPinning}
					onToggleColumnVisibility={noop}
					onTogglePin={noop}
					onReorderColumns={noop}
				/>
			</I18nextProvider>
		);

		await act(async () => {
			root.render(renderTable(initialRows, false));
		});
		// 10 rows × 3 columns that consume presentation (status, tool_name, latency) = 10 calls total, not 30.
		expect(presentationSpy).toHaveBeenCalledTimes(10);
		expect(previewSpy).toHaveBeenCalledTimes(10);

		// Poll with identical row references: 0 additional calls.
		await act(async () => {
			root.render(renderTable([...initialRows], true));
		});
		expect(presentationSpy).toHaveBeenCalledTimes(10);
		expect(previewSpy).toHaveBeenCalledTimes(10);

		// Poll prepending 1 new row: only +1 call for the new row.
		const nextRows = [makeMCPLog("mcp-new"), ...initialRows.slice(0, 9)];
		await act(async () => {
			root.render(renderTable(nextRows, false));
		});
		expect(presentationSpy).toHaveBeenCalledTimes(11);
		expect(previewSpy).toHaveBeenCalledTimes(11);
	});

	it("renders a log that is both a top-level row and an expanded chain child as two rows", async () => {
		const errorSpy = vi.spyOn(console, "error").mockImplementation(() => {});
		const columns: ColumnDef<LogEntry>[] = [
			{
				id: "model",
				accessorKey: "model",
				header: "Model",
				cell: ({ row }) => <span data-row-id={row.original.id}>{row.original.model}</span>,
			},
		];
		const pagination: Pagination = { limit: 25, offset: 0, sort_by: "timestamp", order: "desc" };
		const noop = () => {};
		const log = makeLog("log-dup");
		const data = [log, { ...log, __rowKind: "chain-child", __chainChild: true, __depth: 1 } as LogEntry];
		await act(async () => {
			root.render(
				<I18nextProvider i18n={i18n}>
					<LogsDataTable
						columns={columns}
						data={data}
						totalItems={data.length}
						pagination={pagination}
						onPaginationChange={noop}
						onRowClick={() => {}}
						polling
						loading={false}
						onRefresh={noop}
						columnEntries={[{ id: "model", visible: true, pinned: false }]}
						columnOrder={["model"]}
						columnVisibility={{}}
						columnPinning={{}}
						onToggleColumnVisibility={noop}
						onTogglePin={noop}
						onReorderColumns={noop}
					/>
				</I18nextProvider>,
			);
		});
		expect(container.querySelectorAll('[data-row-id="log-dup"]')).toHaveLength(2);
		expect(errorSpy.mock.calls.some((c) => String(c[0]).includes("same key"))).toBe(false);
		errorSpy.mockRestore();
	});

	it("renders LogTimeCell with formatted timestamp and aria-label", async () => {
		await act(async () => {
			root.render(
				<I18nextProvider i18n={i18n}>
					<LogTimeCell timestamp="2026-06-01T12:00:00Z" />
				</I18nextProvider>,
			);
		});

		const btn = container.querySelector('[data-testid="logs-row-open-btn"]') as HTMLButtonElement;
		expect(btn).not.toBeNull();
		expect(btn.getAttribute("aria-label")).toContain("Jun 01");
		expect(btn.textContent).toContain("Jun 01");
	});

	it("keeps the relative time current on the shared tick without a parent re-render", async () => {
		vi.useFakeTimers({ now: new Date("2026-06-01T12:00:10Z") });
		try {
			await act(async () => {
				root.render(
					<I18nextProvider i18n={i18n}>
						<LogTimeCell timestamp="2026-06-01T12:00:00Z" />
					</I18nextProvider>,
				);
			});
			const btn = () => container.querySelector('[data-testid="logs-row-open-btn"]') as HTMLButtonElement;
			expect(btn().textContent).toContain("less than a minute ago");

			await act(async () => {
				vi.setSystemTime(new Date("2026-06-01T12:02:30Z"));
				vi.advanceTimersByTime(RELATIVE_TIME_TICK_MS);
			});
			expect(btn().textContent).toContain("3 minutes ago");
			expect(btn().getAttribute("aria-label")).toContain("3 minutes ago");
		} finally {
			vi.useRealTimers();
		}
	});
});