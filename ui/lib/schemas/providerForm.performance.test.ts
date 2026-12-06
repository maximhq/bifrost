import { DefaultNetworkConfig } from "@/lib/constants/config";
import { expect, it } from "vitest";
import { ProviderFormSchema } from "./providerForm";

it("validates worker concurrency and queue capacity independently", () => {
	const parse = (concurrency: number, buffer_size: number) =>
		ProviderFormSchema.safeParse({
			selectedProvider: "github-copilot",
			isDirty: true,
			networkConfig: DefaultNetworkConfig,
			keys: [{ id: "k1", name: "copilot", value: "github_pat_abc", models: ["*"], weight: 1 }],
			performanceConfig: { concurrency, buffer_size },
		});

	expect(parse(7, 1).success).toBe(true);
	const invalid = parse(0, 0);
	expect(invalid.error?.issues.map((issue) => issue.path)).toEqual([
		["performanceConfig", "concurrency"],
		["performanceConfig", "buffer_size"],
	]);
});