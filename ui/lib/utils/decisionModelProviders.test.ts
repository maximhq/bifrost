import type { ModelProvider } from "@/lib/types/config";
import { describe, expect, test } from "vitest";
import {
	clefModelFromProvider,
	decisionProviderIconKey,
	defaultDecisionModel,
	groupDecisionModels,
	isDecisionProvider,
	listsDecisionModels,
	selfHostedModelGroups,
	servesDecisionsOnEveryModel,
} from "./decisionModelProviders";

const CLEF_URL = "https://api.cloudflare.com/client/v4/accounts/acct/ai/run/@cf/cloudflare/clef";

// custom builds a custom provider on the given base format, optionally with a decisions URL override.
const custom = (name: string, base: string, decisionsURL?: string) =>
	({
		name,
		custom_provider_config: {
			base_provider_type: base,
			...(decisionsURL && { request_path_overrides: { decisions: decisionsURL } }),
		},
	}) as unknown as ModelProvider;

describe("decisionProviderIconKey", () => {
	test("picks the model family of a Typesafe-based custom provider", () => {
		expect(decisionProviderIconKey(custom("Laya", "typesafe"))).toBe("laya");
		expect(decisionProviderIconKey(custom("nimble-gpu", "typesafe"))).toBe("nimble");
		expect(decisionProviderIconKey(custom("anything", "typesafe", CLEF_URL))).toBe("clef");
	});

	test("keeps the standard icon when the name says nothing about the model", () => {
		expect(decisionProviderIconKey(custom("my-gpu", "typesafe"))).toBeUndefined();
		expect(decisionProviderIconKey(custom("laya-nimble", "typesafe"))).toBeUndefined();
	});

	test("leaves custom providers on other base formats alone, even with a matching name or URL", () => {
		expect(decisionProviderIconKey(custom("nimble-gpu", "openai"))).toBeUndefined();
		expect(decisionProviderIconKey(custom("Laya", "bedrock"))).toBeUndefined();
		expect(decisionProviderIconKey(custom("cf", "openai", CLEF_URL))).toBeUndefined();
	});

	test("ignores built-in providers", () => {
		expect(decisionProviderIconKey({ name: "typesafe" } as ModelProvider)).toBeUndefined();
		expect(decisionProviderIconKey({ name: "openrouter" } as ModelProvider)).toBeUndefined();
	});
});

describe("decision model provider helpers", () => {
	const provider = (overrides: Partial<ModelProvider>) => ({ provider_status: "active", ...overrides }) as ModelProvider;
	const custom = (name: string, decisionsURL?: string) =>
		provider({
			name,
			custom_provider_config: {
				base_provider_type: "typesafe",
				...(decisionsURL && { request_path_overrides: { decisions: decisionsURL } }),
			},
		} as Partial<ModelProvider>);
	const typesafe = provider({ name: "typesafe" } as Partial<ModelProvider>);
	const openrouter = provider({ name: "openrouter" } as Partial<ModelProvider>);
	const openai = provider({ name: "openai" } as Partial<ModelProvider>);
	const cloudflare = provider({ name: "cloudflare" } as Partial<ModelProvider>);
	const perplexity = provider({ name: "perplexity" } as Partial<ModelProvider>);
	const ollama = provider({ name: "ollama" } as Partial<ModelProvider>);
	const fireworks = provider({ name: "fireworks" } as Partial<ModelProvider>);
	const azure = provider({ name: "azure" } as Partial<ModelProvider>);
	const databricks = provider({ name: "databricks" } as Partial<ModelProvider>);
	const baseten = provider({ name: "baseten" } as Partial<ModelProvider>);
	const vllm = provider({ name: "vllm" } as Partial<ModelProvider>);
	const sgl = provider({ name: "sgl" } as Partial<ModelProvider>);
	const gemini = provider({ name: "gemini" } as Partial<ModelProvider>);
	const laya = custom("Laya");
	const clef = custom("cloudflare clev", "https://api.cloudflare.com/client/v4/accounts/acct/ai/run/@cf/cloudflare/clef");
	const clefFlash = custom("clef-flash", "https://api.cloudflare.com/client/v4/accounts/acct/ai/run/@cf/cloudflare/clef-flash/");

	const vertex = provider({ name: "vertex" } as Partial<ModelProvider>);
	const anthropic = provider({ name: "anthropic" } as Partial<ModelProvider>);
	const customOpenAI = (name: string) =>
		provider({ name, custom_provider_config: { base_provider_type: "openai" } } as Partial<ModelProvider>);
	const customGemini = (name: string) =>
		provider({ name, custom_provider_config: { base_provider_type: "gemini" } } as Partial<ModelProvider>);
	// What GET /api/models?decisions=true lists for a gateway with these providers configured.
	const listing = groupDecisionModels([
		{ name: "~typesafe/jev-latest", provider: "openrouter" },
		{ name: "gpt-6-luna", provider: "openai" },
		{ name: "gemini-decision-1", provider: "gemini" },
		{ name: "gemini-decision-2", provider: "gemini" },
		{ name: "gemini-decision-2", provider: "vertex" },
		{ name: "@cf/cloudflare/clef-flash", provider: "cloudflare" },
		{ name: "pplx-decider-latest", provider: "perplexity" },
		{ name: "nimble", provider: "ollama" },
		{ name: "accounts/fireworks/models/rune", provider: "fireworks" },
		{ name: "Microsoft-Decision-1", provider: "azure" },
		{ name: "ai_decide", provider: "databricks" },
		{ name: "decision-models/system-one", provider: "baseten" },
		{ name: "my-decider", provider: "my-openai" },
		{ name: "gemini-decision-2", provider: "my-gemini" },
	]);

	test("groups the decisions listing by provider, in the gateway's order", () => {
		expect(listing.get("gemini")).toEqual(["gemini-decision-1", "gemini-decision-2"]);
		expect(listing.get("vertex")).toEqual(["gemini-decision-2"]);
		expect(listing.get("anthropic")).toBeUndefined();
		expect(groupDecisionModels(undefined).size).toBe(0);
	});

	test("offers every provider the gateway lists a decision model for", () => {
		for (const candidate of [openrouter, openai, gemini, vertex, cloudflare, perplexity, ollama, fireworks, azure, databricks, baseten])
			expect(isDecisionProvider(candidate, listing)).toBe(true);
		expect(isDecisionProvider(customOpenAI("my-openai"), listing)).toBe(true);
		expect(isDecisionProvider(customGemini("my-gemini"), listing)).toBe(true);
		// Baseten mixes decision deployments with chat models, so its picker lists only the decision ones.
		expect(listsDecisionModels(baseten)).toBe(true);
		expect(defaultDecisionModel(baseten)).toBe("");
		// A provider the gateway lists no decision model for would only emulate decisions through chat.
		expect(isDecisionProvider(anthropic, listing)).toBe(false);
		expect(isDecisionProvider(customOpenAI("other-openai"), listing)).toBe(false);
		// Any provider the listing names is offered, with no name of its own to add here.
		expect(isDecisionProvider(anthropic, groupDecisionModels([{ name: "claude-decider", provider: "anthropic" }]))).toBe(true);
		// Before the listing arrives only the providers serving every model are offered.
		expect(isDecisionProvider(vertex, new Map())).toBe(false);
	});

	test("follows a custom provider's allowed_requests for decisions", () => {
		const withAllowed = (base: string, allowed?: Record<string, boolean>) =>
			provider({
				name: `my-${base}`,
				custom_provider_config: { base_provider_type: base, ...(allowed && { allowed_requests: allowed }) },
			} as Partial<ModelProvider>);
		for (const base of ["typesafe", "openai", "gemini"]) {
			// No block at all allows every request, as the gateway reads it.
			expect(isDecisionProvider(withAllowed(base), listing)).toBe(true);
			expect(isDecisionProvider(withAllowed(base, { decisions: true }), listing)).toBe(true);
			expect(isDecisionProvider(withAllowed(base, { chat_completion: true }), listing)).toBe(false);
		}
	});

	test("offers the providers that serve decisions on every model whatever they list", () => {
		for (const candidate of [typesafe, vllm, sgl, laya, clef]) {
			expect(servesDecisionsOnEveryModel(candidate)).toBe(true);
			expect(isDecisionProvider(candidate, new Map())).toBe(true);
		}
		for (const candidate of [openai, vertex, ollama, customOpenAI("my-openai")]) expect(servesDecisionsOnEveryModel(candidate)).toBe(false);
	});

	test("reads the Clef model from the provider's Cloudflare URL", () => {
		expect(clefModelFromProvider(clef)).toBe("clef");
		expect(clefModelFromProvider(clefFlash)).toBe("clef-flash");
		expect(clefModelFromProvider(laya)).toBeUndefined();
		expect(clefModelFromProvider(undefined)).toBeUndefined();
	});

	test("offers only the checkpoints of the model a provider is named after", () => {
		expect(selfHostedModelGroups("Laya").map((group) => group.label)).toEqual(["Laya"]);
		expect(selfHostedModelGroups("nimble-gpu").map((group) => group.label)).toEqual(["Nimble"]);
		expect(selfHostedModelGroups("ollama-clef").map((group) => group.label)).toEqual(["Clef"]);
		expect(selfHostedModelGroups("decisions-eu").map((group) => group.label)).toEqual(["Laya", "Nimble", "Clef"]);
	});

	test("starts each provider on its known model", () => {
		expect(defaultDecisionModel(typesafe)).toBe("jev-latest");
		expect(defaultDecisionModel(provider({ name: "subq" } as Partial<ModelProvider>))).toBe("subq-snap-1.2");
		expect(defaultDecisionModel(openrouter)).toBe("~typesafe/jev-latest");
		expect(defaultDecisionModel(openai)).toBe("gpt-6-luna");
		expect(defaultDecisionModel(gemini)).toBe("gemini-decision-1");
		expect(defaultDecisionModel(cloudflare)).toBe("@cf/cloudflare/clef-flash");
		expect(defaultDecisionModel(perplexity)).toBe("pplx-decider-latest");
		expect(defaultDecisionModel(fireworks)).toBe("accounts/fireworks/models/rune");
		// Only Ollama's listing says which System One models are pulled locally.
		expect(defaultDecisionModel(ollama)).toBe("");
		expect(defaultDecisionModel(ollama, listing.get("ollama"))).toBe("nimble");
		// Only a vLLM or SGLang server's listing says what it loaded.
		expect(defaultDecisionModel(vllm)).toBe("");
		expect(defaultDecisionModel(sgl, ["qwen3-8b"])).toBe("qwen3-8b");
		// The model name a key alias maps to the user's deployment.
		expect(defaultDecisionModel(azure)).toBe("Microsoft-Decision-1");
		// The ai_decide AI Function; the picker also lists the System One models.
		expect(defaultDecisionModel(databricks)).toBe("ai_decide");
		expect(defaultDecisionModel(clefFlash)).toBe("clef-flash");
		expect(defaultDecisionModel(laya)).toBe("english");
		expect(defaultDecisionModel(custom("nimble-gpu"))).toBe("nimble-latest");
		expect(defaultDecisionModel(custom("ollama-clef"))).toBe("clef-flash");
	});

	test("starts any other provider on the first decision model the gateway lists for it", () => {
		expect(defaultDecisionModel(vertex, listing.get("vertex"))).toBe("gemini-decision-2");
		expect(defaultDecisionModel(customOpenAI("my-openai"), listing.get("my-openai"))).toBe("my-decider");
		expect(defaultDecisionModel(customGemini("my-gemini"), listing.get("my-gemini"))).toBe("gemini-decision-2");
		// A provider's own default stands, listed first or not.
		expect(defaultDecisionModel(gemini, ["gemini-decision-2"])).toBe("gemini-decision-1");
		// Nothing listed, nothing to start on, whatever the provider is named.
		expect(defaultDecisionModel(vertex)).toBe("");
		expect(defaultDecisionModel(customOpenAI("laya-gateway"))).toBe("");
	});

	test("lists the gateway's decision models for every provider outside the Typesafe family", () => {
		for (const candidate of [openai, gemini, vertex, openrouter, cloudflare, perplexity, ollama, fireworks, azure, databricks, vllm, sgl])
			expect(listsDecisionModels(candidate)).toBe(true);
		expect(listsDecisionModels(customOpenAI("my-openai"))).toBe(true);
		expect(listsDecisionModels(customGemini("my-gemini"))).toBe(true);
		for (const candidate of [typesafe, laya, clef, undefined]) expect(listsDecisionModels(candidate)).toBe(false);
	});

	test("starts a self-hosted provider whose name says nothing on none", () => {
		expect(defaultDecisionModel(custom("decisions-eu"))).toBe("");
		expect(defaultDecisionModel(undefined)).toBe("");
	});
});