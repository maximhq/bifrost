import { expect, it } from "vitest";
import i18n from "@/lib/i18n";
import type { ModelProvider } from "@/lib/types/config";
import { openaiConfigFormSchema } from "@/lib/types/schemas";
import { buildOpenAIConfigPayload, buildProviderUpdatePayload, supportsExcludeChatGPTPassthroughFromLimits } from "../views/utils";
import { availableTabs, OPENAI_CONFIG_TAB_LABELS } from "./providerConfigSheet";

it("only offers safeguard settings to provider editors", () => {
	for (const allowed of [false, true]) {
		const tabs = availableTabs(false, false, undefined, false, false, i18n.getFixedT("en", "models"), allowed);
		expect(tabs.some((tab) => tab.id === "safeguards")).toBe(allowed);
	}
});

it("offers the OpenAI Config tab to every provider that honours openai_config.disable_store", () => {
	for (const provider of ["openai", "fireworks", "bedrock", "bedrock_mantle", "vertex"]) {
		const tabs = availableTabs(false, false, OPENAI_CONFIG_TAB_LABELS[provider], false, false, i18n.getFixedT("en", "models"), true);
		expect(tabs.some((tab) => tab.id === "openai-config")).toBe(true);
	}
});

it("exposes exclude_chatgpt_passthrough_from_limits only for openai", () => {
	expect(supportsExcludeChatGPTPassthroughFromLimits("openai")).toBe(true);
	for (const provider of ["fireworks", "bedrock", "bedrock_mantle", "vertex"]) {
		expect(supportsExcludeChatGPTPassthroughFromLimits(provider)).toBe(false);
		expect(
			buildOpenAIConfigPayload(provider, {
				disable_store: true,
				exclude_chatgpt_passthrough_from_limits: true,
			}),
		).toEqual({ disable_store: true });
	}
});

it("round-trips exclude_chatgpt_passthrough_from_limits through schema and update payload", () => {
	const parsed = openaiConfigFormSchema.parse({
		disable_store: false,
		exclude_chatgpt_passthrough_from_limits: true,
	});
	const openaiProvider = { name: "openai", openai_config: {} } as ModelProvider;

	const enabled = buildProviderUpdatePayload(openaiProvider, {
		openai_config: buildOpenAIConfigPayload(openaiProvider.name, parsed),
	});
	expect(enabled.openai_config).toEqual({
		disable_store: false,
		exclude_chatgpt_passthrough_from_limits: true,
	});

	const preserved = buildProviderUpdatePayload({ name: "openai", openai_config: enabled.openai_config } as ModelProvider, {});
	expect(preserved.openai_config).toEqual({
		disable_store: false,
		exclude_chatgpt_passthrough_from_limits: true,
	});

	const disabled = buildProviderUpdatePayload({ name: "openai", openai_config: enabled.openai_config } as ModelProvider, {
		openai_config: buildOpenAIConfigPayload("openai", {
			disable_store: false,
			exclude_chatgpt_passthrough_from_limits: false,
		}),
	});
	expect(disabled.openai_config).toEqual({ disable_store: false });
});