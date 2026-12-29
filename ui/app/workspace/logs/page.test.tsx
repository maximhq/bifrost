// @vitest-environment jsdom
import type { LogEntry } from "@/lib/types/logs";
import { NuqsTestingAdapter } from "nuqs/adapters/testing";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { I18nextProvider } from "react-i18next";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "@/lib/i18n";
import LogsPage from "./page";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const { sheetMounts, logsData } = vi.hoisted(() => ({
	sheetMounts: vi.fn(),
	logsData: { current: undefined as unknown },
}));

// The page is mocked down to its URL-to-sheet wiring: the data hooks, the child
// views and the lazy sheet are stubs, while the page, LazyMount and nuqs are real.
vi.mock("@/app/workspace/logs/sheets/logDetailsSheet", () => ({
	LogDetailSheet: ({ log, open, onOpenChange }: { log: LogEntry | null; open: boolean; onOpenChange: (open: boolean) => void }) => {
		sheetMounts();
		return (
			<div data-testid="log-sheet" data-open={String(open)} data-log-id={log?.id ?? ""}>
				<button data-testid="log-sheet-close" onClick={() => onOpenChange(false)} />
			</div>
		);
	},
}));
vi.mock("@/app/workspace/logs/sheets/sessionDetailsSheet", () => ({ SessionDetailsSheet: () => null }));
vi.mock("@/app/workspace/logs/views/columns", () => ({ createColumns: () => [] }));
vi.mock("@/app/workspace/logs/views/emptyState", () => ({ EmptyState: () => <div data-testid="logs-empty" /> }));
vi.mock("@/app/workspace/logs/views/logsHeaderView", () => ({ LogsHeaderView: () => null }));
vi.mock("@/app/workspace/logs/views/logsVolumeChart", () => ({ LogsVolumeChart: () => null }));
vi.mock("@/app/workspace/logs/views/metricStrip", () => ({ MetricStrip: () => null }));
vi.mock("@/app/workspace/logs/views/logsTable", () => ({
	LogsDataTable: ({ onRowClick }: { onRowClick: (row: { id: string }, columnId: string) => void }) => (
		<button data-testid="row-click" onClick={() => onRowClick({ id: "log-1" }, "input")} />
	),
}));
vi.mock("@/components/filters/logsFilterSidebar", () => ({ LogsFilterSidebar: () => null }));
vi.mock("@/components/table", () => ({
	useColumnConfig: () => ({
		entries: [],
		columnOrder: [],
		columnVisibility: {},
		columnPinning: {},
		toggleVisibility: vi.fn(),
		togglePin: vi.fn(),
		reorder: vi.fn(),
		reset: vi.fn(),
	}),
}));
vi.mock("@/hooks/useCustomAppIcons", () => ({ useCustomAppIcons: () => ({}) }));
vi.mock("@enterprise/lib", () => ({
	RbacOperation: { Delete: "Delete", Reveal: "Reveal" },
	RbacResource: { Logs: "Logs" },
	useRbac: () => true,
}));
vi.mock("@tanstack/react-router", () => ({ useLocation: () => ({ search: {} }) }));
vi.mock("@/lib/store", () => {
	const query = (data?: unknown) => () => ({ data, isFetching: false, isLoading: false, error: undefined, refetch: vi.fn() });
	return {
		getErrorMessage: () => "error",
		useDeleteLogsMutation: () => [vi.fn()],
		useGetAvailableFilterDataQuery: () => ({ data: undefined }),
		useGetLogsQuery: () => ({ data: logsData.current, isFetching: false, error: undefined, refetch: vi.fn() }),
		useGetLogsStatsQuery: query(),
		useGetLogsLatencyHistogramQuery: query(),
		useGetLogsCostHistogramQuery: query(),
		useGetLogsHistogramQuery: query(),
	};
});
vi.mock("@/lib/store/apis/logsApi", () => ({
	useLazyGetLogByIdQuery: () => [() => new Promise(() => {})],
	useLazyGetLogsQuery: () => [vi.fn()],
}));

const log = { id: "log-1", timestamp: "2026-06-01T12:00:00Z" } as LogEntry;

describe("LogsPage selected_log deep link", () => {
	let container: HTMLDivElement;
	let root: Root;
	let urlUpdates: string[];

	beforeEach(() => {
		sheetMounts.mockClear();
		urlUpdates = [];
		logsData.current = { logs: [log], has_logs: true, stats: { total_requests: 1 }, pagination: {} };
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container);
	});

	afterEach(() => {
		act(() => root.unmount());
		container.remove();
	});

	async function render(search: string) {
		await act(async () => {
			root.render(
				<I18nextProvider i18n={i18n}>
					<NuqsTestingAdapter searchParams={search} onUrlUpdate={(e) => urlUpdates.push(e.queryString)}>
						<LogsPage />
					</NuqsTestingAdapter>
				</I18nextProvider>,
			);
			await new Promise((resolve) => setTimeout(resolve, 0));
		});
	}

	const sheet = () => container.querySelector<HTMLElement>('[data-testid="log-sheet"]');

	it("mounts the details sheet open on first load when selected_log is set", async () => {
		await render("?selected_log=log-1");
		expect(sheet()).not.toBeNull();
		expect(sheet()!.dataset.open).toBe("true");
		expect(sheet()!.dataset.logId).toBe("log-1");
	});

	it("mounts nothing without selected_log", async () => {
		await render("");
		expect(container.querySelector('[data-testid="row-click"]')).not.toBeNull();
		expect(sheet()).toBeNull();
		expect(sheetMounts).not.toHaveBeenCalled();
	});

	it("closes through onOpenChange and reopens from a row click", async () => {
		await render("?selected_log=log-1");
		await act(async () => container.querySelector<HTMLElement>('[data-testid="log-sheet-close"]')!.click());
		expect(urlUpdates.some((q) => !q.includes("selected_log=log-1"))).toBe(true);
		expect(sheet()!.dataset.open).toBe("false");

		await act(async () => container.querySelector<HTMLElement>('[data-testid="row-click"]')!.click());
		expect(sheet()!.dataset.open).toBe("true");
		expect(sheet()!.dataset.logId).toBe("log-1");
	});
});