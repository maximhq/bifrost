import { describe, expect, it } from "vitest";
import type { EntityType } from "@/lib/types/entities";
import type { CostHistogramResponse, DimensionRankingsResponse, ModelHistogramResponse } from "@/lib/types/logs";
import {
	type DashboardData,
	dashboardExportTabs,
	entityRankingsTab,
	getCSVSections,
	overviewCostToCSV,
	overviewModelUsageToCSV,
	resolveDashboardTab,
} from "./exportUtils";

const names = { tzi1q8m9dx0d: "anthropic.claude-haiku-5-5" };

describe("model histogram CSV headers", () => {
	it("prefixes aliased models with their canonical name and leaves others as they are", () => {
		const data: ModelHistogramResponse = {
			buckets: [{ timestamp: "2026-12-17T00:00:00Z", by_model: { tzi1q8m9dx0d: { total: 3, success: 2, error: 1, cancelled: 0 } } }],
			bucket_size_seconds: 3600,
			models: ["tzi1q8m9dx0d", "claude-opus-5-5"],
			canonical_model_names: names,
		};
		const { headers, rows } = overviewModelUsageToCSV(data);
		expect(headers.slice(1, 3)).toEqual([
			"anthropic.claude-haiku-5-5 (tzi1q8m9dx0d) Total",
			"anthropic.claude-haiku-5-5 (tzi1q8m9dx0d) Success",
		]);
		expect(headers[5]).toBe("claude-opus-5-5 Total");
		expect(rows[0].slice(1, 5)).toEqual([3, 2, 1, 0]);
	});

	it("keeps model keys when the response has no canonical names", () => {
		const data: ModelHistogramResponse = { buckets: [], bucket_size_seconds: 3600, models: ["tzi1q8m9dx0d"] };
		expect(overviewModelUsageToCSV(data).headers[1]).toBe("tzi1q8m9dx0d Total");
	});
});

describe("cost histogram CSV headers", () => {
	it("prefixes aliased models with their canonical name", () => {
		const data: CostHistogramResponse = {
			buckets: [{ timestamp: "2026-12-17T00:00:00Z", total_cost: 0.5, by_model: { tzi1q8m9dx0d: 0.5 } }],
			bucket_size_seconds: 3600,
			models: ["tzi1q8m9dx0d", "claude-opus-5-5"],
			canonical_model_names: names,
		};
		const { headers, rows } = overviewCostToCSV(data);
		expect(headers).toEqual(["Timestamp", "Total Cost", "anthropic.claude-haiku-5-5 (tzi1q8m9dx0d)", "claude-opus-5-5"]);
		expect(rows[0]).toEqual(["2026-12-17T00:00:00Z", 0.5, 0.5, 0]);
	});
});

describe("entity type ranking tabs", () => {
	const type = (slug: string, name: string) => ({ slug, name }) as EntityType;
	const types = [type("team", "Team"), type("squad", "Squad")];

	it("keeps the tab names links to the built-in types use", () => {
		expect(["team", "customer", "business_unit"].map(entityRankingsTab)).toEqual(["team-rankings", "customer-rankings", "bu-rankings"]);
	});

	it("gives a type named like a fixed tab a tab of its own", () => {
		expect(entityRankingsTab("user")).not.toBe("user-rankings");
	});

	it("exports one tab per type, in display order", () => {
		const tabs = dashboardExportTabs(types).map((tab) => tab.value);
		expect(tabs.filter((tab) => types.some((tp) => entityRankingsTab(tp.slug) === tab))).toEqual([
			"team-rankings",
			"entity-squad-rankings",
		]);
		expect(new Set(tabs).size).toBe(tabs.length);
	});

	it("resolves a link only to a tab that exists", () => {
		expect(resolveDashboardTab("team-rankings", types)).toBe("team-rankings");
		expect(resolveDashboardTab("project-rankings", types)).toBe("project-rankings");
		expect(resolveDashboardTab("bu-rankings", types)).toBeUndefined();
	});

	it("writes each type's rankings as its own CSV section", () => {
		const rankings = { rankings: [], dimension: "entity:squad" } as DimensionRankingsResponse;
		const data = {
			entityRankings: [
				{ tab: "team-rankings", typeName: "Team", data: null },
				{ tab: "entity-squad-rankings", typeName: "Squad", data: rankings },
			],
		} as unknown as DashboardData;
		const sections = getCSVSections(data, "entity-squad-rankings");
		expect(sections.map((section) => section.name)).toEqual(["entity-squad-rankings"]);
		expect(sections[0].csv.headers[0]).toBe("Squad ID");
	});
});