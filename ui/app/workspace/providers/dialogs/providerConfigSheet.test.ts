import { expect, it } from "vitest";
import i18n from "@/lib/i18n";
import { availableTabs } from "./providerConfigSheet";

it("only offers safeguard settings to provider editors", () => {
	for (const allowed of [false, true]) {
		const tabs = availableTabs(false, false, undefined, false, false, i18n.getFixedT("en", "models"), allowed);
		expect(tabs.some((tab) => tab.id === "safeguards")).toBe(allowed);
	}
});