import type { ModelProvider } from "@/lib/types/config";
import { describe, expect, it } from "vitest";
import { buildProviderUpdatePayload } from "./utils";

const provider = {
	name: "openai",
	provider_status: "active",
	openai_config: { disable_store: false, video_generation_json: true },
	injected_tools: [{ name: "web_search", mcp_client_name: "tavily", tool_name: "search" }],
	passthrough: { allowed_routes: [{ methods: ["POST"], path: "/v1/chat/completions" }] },
} as ModelProvider;

describe("buildProviderUpdatePayload openai_config", () => {
	it("preserves JSON video mode when the OpenAI tab saves Disable Store", () => {
		const payload = buildProviderUpdatePayload(provider, { openai_config: { disable_store: true } });
		expect(payload.openai_config).toEqual({ disable_store: true, video_generation_json: true });
	});
});

describe("buildProviderUpdatePayload injected_tools", () => {
	it("echoes the saved list when another tab saves", () => {
		expect(buildProviderUpdatePayload(provider, { prompt_cache: { auto_inject: true } }).injected_tools).toEqual(provider.injected_tools);
	});

	it("sends an explicit null so the server clears the list", () => {
		expect(buildProviderUpdatePayload(provider, { injected_tools: null }).injected_tools).toBeNull();
	});

	it("replaces the list with the one supplied", () => {
		const next = [
			{ name: "web_search", mcp_client_name: "exa", tool_name: "web_search_exa" },
			{ name: "read_page", mcp_client_name: "exa", tool_name: "crawl" },
		];
		expect(buildProviderUpdatePayload(provider, { injected_tools: next }).injected_tools).toEqual(next);
	});
});
describe("buildProviderUpdatePayload passthrough", () => {
	it("echoes the saved policy when another tab saves", () => {
		expect(buildProviderUpdatePayload(provider, { prompt_cache: { auto_inject: true } }).passthrough).toEqual(provider.passthrough);
	});

	it("sends an explicit null so the server resets the provider default", () => {
		const payload = buildProviderUpdatePayload(provider, { passthrough: null });
		expect(payload.passthrough).toBeNull();
		expect(JSON.stringify(payload)).toContain('"passthrough":null');
	});

	it("replaces the policy with the one supplied", () => {
		const next = { allowed_routes: [{ methods: ["GET", "POST"], path: "/v1/files" }, { path: "/v1/batches/**" }] };
		expect(buildProviderUpdatePayload(provider, { passthrough: next }).passthrough).toEqual(next);
	});

	it("leaves the key out when the provider has no policy, so the server keeps its own", () => {
		const bare = { name: "openai", provider_status: "active" } as ModelProvider;
		expect(JSON.parse(JSON.stringify(buildProviderUpdatePayload(bare, { prompt_cache: { auto_inject: true } })))).not.toHaveProperty(
			"passthrough",
		);
	});
});
describe("buildProviderUpdatePayload safeguards_classifier", () => {
	const classifier = { classifier: { provider: "openai", model: "fast" }, reviewer: { provider: "openai", model: "review" } };
	const saved = { ...provider, safeguards_classifier: classifier };
	it("preserves the pair when another tab saves", () => {
		expect(buildProviderUpdatePayload(saved, {}).safeguards_classifier).toEqual(classifier);
	});
	it("sends the replacement pair", () => {
		const next = { ...classifier, reviewer: { provider: "other", model: "ns/review" } };
		expect(buildProviderUpdatePayload(saved, { safeguards_classifier: next }).safeguards_classifier).toEqual(next);
	});
	it("sends an explicit null when cleared", () => {
		expect(buildProviderUpdatePayload(saved, { safeguards_classifier: null }).safeguards_classifier).toBeNull();
	});
});
