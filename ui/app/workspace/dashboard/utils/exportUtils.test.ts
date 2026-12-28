import { describe, expect, it } from "vitest";
import type { CostHistogramResponse, ModelHistogramResponse } from "@/lib/types/logs";
import { overviewCostToCSV, overviewModelUsageToCSV } from "./exportUtils";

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
		expect(headers.slice(1, 3)).toEqual(["anthropic.claude-haiku-5-5 (tzi1q8m9dx0d) Total", "anthropic.claude-haiku-5-5 (tzi1q8m9dx0d) Success"]);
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
