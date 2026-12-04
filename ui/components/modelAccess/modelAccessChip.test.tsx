import { TooltipProvider } from "@/components/ui/tooltip";
import i18n from "@/lib/i18n";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeAll, describe, expect, it } from "vitest";
import { ModelAccessChipLabel } from "./modelAccessChip";

beforeAll(async () => {
	await i18n.changeLanguage("en");
});

const renderChip = (entry: string) =>
	renderToStaticMarkup(
		<TooltipProvider>
			<ModelAccessChipLabel entry={entry} />
		</TooltipProvider>,
	);

describe("ModelAccessChipLabel", () => {
	it("renders the wildcard as All Models", () => {
		expect(renderChip("*")).toContain("All Models");
	});

	it("renders a plain model name inside a truncating label", () => {
		const html = renderChip("accounts/fireworks/models/deepseek-v4-pro-0813");
		expect(html).toContain("accounts/fireworks/models/deepseek-v4-pro-0813");
		expect(html).toContain("truncate");
	});

	it("marks regex entries and strips the prefix", () => {
		const html = renderChip("regex:^accounts/fireworks/models/deepseek-.*$");
		expect(html).toContain('data-model-entry-kind="regex"');
		expect(html).toContain("^accounts/fireworks/models/deepseek-.*$");
		expect(html).not.toContain("regex:^");
	});
});