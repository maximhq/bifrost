import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import "@/lib/i18n";
import { LimitHoldersSummary } from "./limitHoldersSummary";

const text = (markup: string) =>
	markup
		.replace(/<[^>]+>/g, "|")
		.replace(/\|+/g, "|")
		.replace(/^\||\|$/g, "");

describe("LimitHoldersSummary", () => {
	it("counts people apart from teams, units and customers, which it adds up", () => {
		const markup = renderToStaticMarkup(
			<LimitHoldersSummary
				testId="holders"
				holders={{
					partial: false,
					counts: {
						user: { total: 120, near_limit: 8, used_up: 1 },
						team: { total: 2, near_limit: 0, used_up: 1 },
						customer: { total: 1, near_limit: 1, used_up: 0 },
					},
				}}
			/>,
		);
		expect(text(markup)).toBe("120 people|8 near a cap|1 used up|3 teams, units and customers|1 near a cap|1 used up");
	});

	it("shows no people when nobody holds the limit, and no line for groups", () => {
		expect(text(renderToStaticMarkup(<LimitHoldersSummary testId="holders" holders={{ partial: false, counts: {} }} />))).toBe("0 people");
	});
});