// @vitest-environment jsdom
import type { LogEntry } from "@/lib/types/logs";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

type QueryState = { data?: Partial<LogEntry>; isLoading?: boolean; isFetching?: boolean; isError?: boolean; requestId?: string };
let queryState: QueryState = {};
const queryOptions: Array<Record<string, unknown>> = [];
const refetch = vi.fn();

vi.mock("@/lib/store/apis/logsApi", () => ({
	useGetLogByIdQuery: (_arg: unknown, options: Record<string, unknown>) => {
		queryOptions.push(options);
		return { isLoading: false, isFetching: false, isError: false, refetch, ...queryState };
	},
}));
vi.mock("@/lib/store/apis/promptsApi", () => ({ useGetPromptQuery: () => ({ data: undefined }) }));
vi.mock("@/hooks/useSheetNavigation", () => ({ useSheetNavigation: () => ({ prev: [], next: [] }) }));
vi.mock("@/components/sheetNavigationButtons", () => ({ SheetNavigationButtons: () => null }));
vi.mock("./logDetailView", () => ({ LogDetailView: () => <div data-testid="detail" /> }));
vi.mock("@/components/ui/sheet", () => ({
	Sheet: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
	SheetContent: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
	SheetTitle: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
}));

const { LogDetailSheet } = await import("./logDetailsSheet");

const log = { id: "log-1", timestamp: "2026-01-01T00:00:00Z", status: "processing" } as LogEntry;
let container: HTMLDivElement | null = null;
let root: Root | null = null;

function render(state: QueryState) {
	queryState = state;
	if (!container) {
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container);
	}
	act(() => {
		root!.render(<LogDetailSheet log={log} open onOpenChange={() => {}} />);
	});
}

const polling = () => queryOptions.at(-1)?.pollingInterval;

beforeEach(() => {
	queryOptions.length = 0;
	refetch.mockClear();
});

afterEach(() => {
	act(() => root?.unmount());
	container?.remove();
	container = null;
	root = null;
});

describe("LogDetailSheet polling", () => {
	it("stops after three failed requests even though each retry passes through pending", () => {
		render({ isFetching: true, requestId: "r1" });
		for (const id of ["r1", "r2", "r3"]) {
			render({ isFetching: true, requestId: id });
			render({ isError: true, requestId: id });
		}
		expect(polling()).toBe(0);
	});

	it("keeps polling between failures until the third one", () => {
		render({ isError: true, requestId: "r1" });
		expect(polling()).toBe(2000);
		render({ isFetching: true, requestId: "r2" });
		render({ isError: true, requestId: "r2" });
		expect(polling()).toBe(2000);
	});

	it("stops after three failures of a log whose cached copy is still processing", () => {
		const processing = { id: "log-1", status: "processing" } as Partial<LogEntry>;
		render({ data: processing, requestId: "r0" });
		expect(polling()).toBe(2000);
		for (const id of ["r1", "r2", "r3"]) {
			render({ data: processing, isFetching: true, requestId: id });
			render({ data: processing, isError: true, requestId: id });
		}
		expect(polling()).toBe(0);
	});

	it("keeps polling a healthy processing log and stops once it completes", () => {
		render({ data: { id: "log-1", status: "processing" }, requestId: "r1" });
		expect(polling()).toBe(2000);
		render({ data: { id: "log-1", status: "processing" }, isFetching: true, requestId: "r2" });
		render({ data: { id: "log-1", status: "processing" }, requestId: "r2" });
		expect(polling()).toBe(2000);
		render({ data: { id: "log-1", status: "success" }, requestId: "r3" });
		expect(polling()).toBe(0);
	});

	it("pauses polling in a hidden tab and refetches when the tab regains focus", () => {
		render({ data: { id: "log-1", status: "processing" }, requestId: "r1" });
		expect(queryOptions.at(-1)).toMatchObject({ skipPollingIfUnfocused: true, refetchOnFocus: true });
	});

	it("says it stopped refreshing after three failures and resumes polling on retry", () => {
		const processing = { id: "log-1", status: "processing" } as Partial<LogEntry>;
		render({ data: processing, requestId: "r0" });
		expect(container!.querySelector('[data-testid="log-detail-refresh-stopped"]')).toBeNull();
		for (const id of ["r1", "r2", "r3"]) {
			render({ data: processing, isFetching: true, requestId: id });
			render({ data: processing, isError: true, requestId: id });
		}
		expect(polling()).toBe(0);
		expect(container!.querySelector('[data-testid="log-detail-refresh-stopped"]')).not.toBeNull();

		act(() => container!.querySelector<HTMLButtonElement>('[data-testid="log-detail-refresh-retry"]')!.click());
		expect(refetch).toHaveBeenCalledTimes(1);
		expect(polling()).toBe(2000);
		expect(container!.querySelector('[data-testid="log-detail-refresh-stopped"]')).toBeNull();
	});
});