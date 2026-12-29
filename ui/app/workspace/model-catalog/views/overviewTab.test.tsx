// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const mocks = vi.hoisted(() => ({
	providers: [] as { name: string }[],
	allKeys: [] as unknown[],
	modelsQuery: vi.fn(),
	rankings: vi.fn(),
	stats: vi.fn(),
	tableProps: vi.fn(),
}));

vi.mock("@/lib/store", () => ({
	useGetProvidersQuery: () => ({ data: mocks.providers, isLoading: false, error: undefined, refetch: vi.fn() }),
	useGetModelsQuery: (args: unknown) => {
		mocks.modelsQuery(args);
		return { data: { total: 42 } };
	},
	useGetAllKeysQuery: () => ({ data: mocks.allKeys, isLoading: false }),
	useLazyGetLogsStatsQuery: () => [mocks.stats, { data: undefined }],
	useLazyGetModelRankingsQuery: () => [mocks.rankings],
}));
vi.mock("react-i18next", () => ({ useTranslation: () => ({ t: (k: string) => k }) }));
vi.mock("@/components/fullPageLoader", () => ({ default: () => null }));
vi.mock("./modelCatalogEmptyState", () => ({ ModelCatalogEmptyState: () => null }));
vi.mock("./modelCatalogTable", () => ({
	default: (props: unknown) => {
		mocks.tableProps(props);
		return null;
	},
}));

import OverviewTab from "./overviewTab";

type TableProps = {
	rows: { providerName: string; modelsUsed: string[]; totalTraffic24h: number; totalCost24h: number }[];
	totalModels: number;
	isLoadingModels: boolean;
};

const lastProps = () => mocks.tableProps.mock.calls[mocks.tableProps.mock.calls.length - 1][0] as TableProps;
const modelsOf = (name: string) => lastProps().rows.find((r) => r.providerName === name)?.modelsUsed;

let root: Root;

async function mount() {
	root = createRoot(document.createElement("div"));
	await act(async () => root.render(<OverviewTab hasAccess />));
}

const unwrapped = <T,>(value: T) => ({ unwrap: () => Promise.resolve(value) });

describe("OverviewTab", () => {
	beforeEach(() => {
		mocks.providers = [{ name: "openai" }, { name: "anthropic" }];
		mocks.allKeys = [];
		mocks.tableProps.mockClear();
		mocks.modelsQuery.mockClear();
		mocks.stats.mockReset();
		mocks.stats.mockReturnValue(unwrapped({ total_requests: 0, total_cost: 0 }));
		mocks.rankings.mockReset();
	});
	afterEach(() => {
		act(() => root.unmount());
	});

	it("groups rankings by provider, dedupes models and skips entries missing provider or model", async () => {
		mocks.rankings.mockReturnValue(
			unwrapped({
				rankings: [
					{ provider: "openai", model: "gpt-4o" },
					{ provider: "openai", model: "gpt-4o" },
					{ provider: "openai", model: "gpt-4o-mini" },
					{ provider: "anthropic", model: "claude" },
					{ provider: "", model: "orphan" },
					{ provider: "openai", model: "" },
				],
			}),
		);
		await mount();
		expect(modelsOf("openai")).toEqual(["gpt-4o", "gpt-4o-mini"]);
		expect(modelsOf("anthropic")).toEqual(["claude"]);
		expect(lastProps().isLoadingModels).toBe(false);
	});

	it("clears the model map and ends loading when a later rankings request fails", async () => {
		mocks.rankings.mockReturnValue(unwrapped({ rankings: [{ provider: "openai", model: "gpt-4o" }] }));
		await mount();
		expect(modelsOf("openai")).toEqual(["gpt-4o"]);

		mocks.rankings.mockReturnValue({ unwrap: () => Promise.reject(new Error("boom")) });
		mocks.providers = [{ name: "openai" }, { name: "anthropic" }];
		await act(async () => root.render(<OverviewTab hasAccess />));
		expect(modelsOf("openai")).toEqual([]);
		expect(modelsOf("anthropic")).toEqual([]);
		expect(lastProps().isLoadingModels).toBe(false);
	});

	it("shows alias names from the all-keys query", async () => {
		mocks.allKeys = [
			{ provider: "openai", aliases: { "my-gpt": "gpt-4o", fancy: { model_id: "gpt-4o-mini" } } },
			{ provider: "anthropic", aliases: { "other-alias": "gpt-4o" } },
		];
		mocks.rankings.mockReturnValue(
			unwrapped({
				rankings: [
					{ provider: "openai", model: "gpt-4o" },
					{ provider: "openai", model: "gpt-4o-mini" },
					{ provider: "openai", model: "plain" },
					{ provider: "anthropic", model: "claude" },
				],
			}),
		);
		await mount();
		expect(modelsOf("openai")).toEqual(["my-gpt", "fancy", "plain"]);
		expect(modelsOf("anthropic")).toEqual(["claude"]);
	});

	it("reads the summary total from modelsData.total and requests a single model row", async () => {
		mocks.rankings.mockReturnValue(unwrapped({ rankings: [] }));
		await mount();
		expect(lastProps().totalModels).toBe(42);
		expect(mocks.modelsQuery).toHaveBeenCalledWith({ unfiltered: true, limit: 1 });
	});

	// Answers the 24-hour request and the 30-day request separately, by the width of the asked window.
	const answerByWindow = (day: () => unknown, month: () => unknown) =>
		mocks.rankings.mockImplementation(({ filters }: { filters: { start_time: string; end_time: string } }) => {
			const hours = (Date.parse(filters.end_time) - Date.parse(filters.start_time)) / 3_600_000;
			return hours < 25 ? day() : month();
		});

	it("sums the last day's requests and cost per provider from one request", async () => {
		answerByWindow(
			() =>
				unwrapped({
					rankings: [
						{ provider: "openai", model: "gpt-4o", total_requests: 3, total_cost: 0.5 },
						{ provider: "openai", model: "gpt-4o-mini", total_requests: 4, total_cost: 0.25 },
					],
				}),
			() => unwrapped({ rankings: [{ provider: "openai", model: "gpt-4o", total_requests: 900, total_cost: 90 }] }),
		);
		await mount();
		expect(lastProps().rows).toMatchObject([
			{ providerName: "openai", totalTraffic24h: 7, totalCost24h: 0.75 },
			{ providerName: "anthropic", totalTraffic24h: 0, totalCost24h: 0 },
		]);
		// One for the day, one for the month, however many providers there are.
		expect(mocks.rankings).toHaveBeenCalledTimes(2);
		expect(mocks.stats).toHaveBeenCalledTimes(1);
	});

	it("still lists the models used when the last day's request fails", async () => {
		answerByWindow(
			() => ({ unwrap: () => Promise.reject(new Error("boom")) }),
			() => unwrapped({ rankings: [{ provider: "openai", model: "gpt-4o" }] }),
		);
		await mount();
		expect(modelsOf("openai")).toEqual(["gpt-4o"]);
		expect(lastProps().rows[0].totalTraffic24h).toBe(0);
	});
});