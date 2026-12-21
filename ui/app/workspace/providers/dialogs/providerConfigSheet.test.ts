import { expect, it } from "vitest";
import i18n from "@/lib/i18n";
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