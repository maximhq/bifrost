import type { ModelProvider } from "@/lib/types/config";
import { describe, expect, it } from "vitest";
import { buildProviderUpdatePayload, toClientDisconnectPolicy } from "./utils";

const provider = {
	name: "openai",
	provider_status: "active",
	injected_tools: [{ name: "web_search", mcp_client_name: "tavily", tool_name: "search" }],
	passthrough: { allowed_routes: [{ methods: ["POST"], path: "/v1/chat/completions" }] },
} as ModelProvider;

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

describe("on_client_disconnect", () => {
	it("sends null when both modes cancel, so the server default applies", () => {
		expect(toClientDisconnectPolicy("cancel", "cancel")).toBeNull();
	});
	it("sends both modes when either differs from cancel", () => {
		expect(toClientDisconnectPolicy("complete_if_billed", "cancel")).toEqual({ unary: "complete_if_billed", stream: "cancel" });
	});
	it("keeps the saved policy when the update does not mention it, and clears it on null", () => {
		const saved = { ...provider, on_client_disconnect: { unary: "complete" } } as ModelProvider;
		expect(buildProviderUpdatePayload(saved, {}).on_client_disconnect).toEqual({ unary: "complete" });
		expect(buildProviderUpdatePayload(saved, { on_client_disconnect: null }).on_client_disconnect).toBeNull();
	});
});