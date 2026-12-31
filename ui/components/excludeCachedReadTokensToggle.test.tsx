import "@/lib/i18n";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { ExcludeCachedReadTokensToggle } from "./excludeCachedReadTokensToggle";

const render = (checked: boolean) =>
	renderToStaticMarkup(
		<ExcludeCachedReadTokensToggle id="team-exclude" checked={checked} onCheckedChange={() => {}} data-testid="team-exclude-toggle" />,
	);

describe("ExcludeCachedReadTokensToggle", () => {
	it("labels the switch and says what still counts", () => {
		const markup = render(false);
		expect(markup).toContain('for="team-exclude"');
		expect(markup).toContain("Exclude cache read tokens");
		expect(markup).toContain("Cache write and output tokens still count, and cost is unchanged.");
	});

	it("ties the help text to the switch for screen readers", () => {
		const markup = render(false);
		expect(markup).toContain('id="team-exclude-description"');
		expect(markup).toMatch(/<button[^>]*role="switch"[^>]*aria-describedby="team-exclude-description"/);
	});

	it("shows the flag's stored state", () => {
		expect(render(true)).toMatch(/<button[^>]*role="switch"[^>]*aria-checked="true"[^>]*data-testid="team-exclude-toggle"/);
		expect(render(false)).toMatch(/<button[^>]*role="switch"[^>]*aria-checked="false"[^>]*data-testid="team-exclude-toggle"/);
	});
});