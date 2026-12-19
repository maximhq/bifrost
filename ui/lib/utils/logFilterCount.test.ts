import { describe, expect, it } from "vitest";
import { countActiveLogFilters } from "./logFilterCount";

describe("countActiveLogFilters", () => {
	it("is zero when only the time range and timezone are set", () => {
		expect(countActiveLogFilters({ timezone: "Asia/Kolkata", period: "24h" })).toBe(0);
		expect(
			countActiveLogFilters({
				timezone: "UTC",
				start_time: "2026-12-01T00:00:00Z",
				end_time: "2026-12-02T00:00:00Z",
				content_search: "hi",
			}),
		).toBe(0);
	});

	it("counts each selected value, scalar filters and metadata values", () => {
		expect(
			countActiveLogFilters({
				timezone: "UTC",
				providers: ["openai", "anthropic"],
				status: [],
				min_cost: 1,
				missing_cost_only: false,
				metadata_filters: { env: ["prod", "staging"] },
			}),
		).toBe(5);
	});
});