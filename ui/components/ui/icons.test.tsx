import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { Icons } from "./icons";

// Builds on top of this app import these logos by name, so nothing in this repository fails when one goes.
describe.each(["slackIcon", "pagerDutyIcon", "microsoftTeamsIcon"] as const)("%s", (name) => {
	it("renders an svg that takes the caller's props", () => {
		const Icon = Icons[name];
		const markup = renderToStaticMarkup(<Icon className="h-5 w-5" />);
		expect(markup).toMatch(/^<svg [^>]*class="h-5 w-5"/);
		expect(markup).toContain("<path");
	});
});
