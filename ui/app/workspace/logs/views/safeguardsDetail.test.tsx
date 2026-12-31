import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it } from "vitest";
import i18n from "@/lib/i18n";
import type { LogEntry } from "@/lib/types/logs";
import { SafeguardsBadge, SafeguardsDetail, safeguardToolNames } from "./safeguardsDetail";

describe("SafeguardsDetail", () => {
	afterEach(async () => {
		await i18n.changeLanguage("en");
	});
	it("shows the overall verdict and each tool call", () => {
		const html = renderToStaticMarkup(
			<SafeguardsDetail safeguards={{ requested: true, outcome: "flagged", tool_uses: { call1: "flagged", call2: "not_flagged" } }} />,
		);
		expect(html).toContain('data-testid="logdetails-safeguards-outcome"');
		expect(html).toContain("VERDICT");
		expect(html).toContain("TOOL CALLS");
		expect(html).toContain("call1");
		expect(html).toContain("call2");
		expect(html).toContain("Approved");
	});
	it("shows the score each stage gave a tool call", () => {
		const html = renderToStaticMarkup(
			<SafeguardsDetail
				safeguards={{
					outcome: "flagged",
					tool_uses: { call1: "flagged", call2: "not_flagged" },
					scores: { call1: { classifier: 30, reviewer: 72 }, call2: { classifier: 10 } },
				}}
			/>,
		);
		expect(html).toContain("Classifier 30");
		expect(html).toContain("Reviewer 72");
		expect(html).toContain("Classifier 10");
		expect(html).not.toContain('data-testid="logdetails-safeguards-reviewer-score-call2"');
	});
	it("names the stage on a classifier row", () => {
		const html = renderToStaticMarkup(<SafeguardsDetail safeguards={{ stage: 2 }} />);
		expect(html).toContain('data-testid="logdetails-safeguards-stage"');
		expect(html).toContain("Tools Review");
		expect(html).toContain("cursor-help"); // the stage label carries an explanatory tooltip
		expect(html).not.toContain("VERDICT");
	});
	it("translates verdicts", async () => {
		await i18n.changeLanguage("de");
		const html = renderToStaticMarkup(<SafeguardsDetail safeguards={{ outcome: "not_flagged", tool_uses: { call1: "not_flagged" } }} />);
		expect(html.match(/Genehmigt/g)).toHaveLength(2);
	});
	it("renders nothing without a verdict or stage", () => {
		expect(renderToStaticMarkup(<SafeguardsDetail safeguards={{ requested: true }} />)).toBe("");
	});
	it("shows safeguards that reached the provider when no results came back", () => {
		const html = renderToStaticMarkup(<SafeguardsDetail safeguards={{ safeguards_sent: true }} />);
		expect(html).toContain("SENT TO PROVIDER");
		expect(html).toContain('data-testid="logdetails-safeguards-sent">Yes<');
		expect(html).toContain('data-testid="logdetails-safeguards-results-received">No<');
		expect(html).not.toContain("VERDICT");
	});
	it("shows both flags next to the verdict", () => {
		const html = renderToStaticMarkup(
			<SafeguardsDetail
				safeguards={{
					safeguards_sent: true,
					safeguard_results_received: true,
					outcome: "not_flagged",
					tool_uses: { call1: "not_flagged" },
				}}
			/>,
		);
		expect(html).toContain('data-testid="logdetails-safeguards-sent">Yes<');
		expect(html).toContain('data-testid="logdetails-safeguards-results-received">Yes<');
		expect(html).toContain('data-testid="logdetails-safeguards-outcome"');
	});
	it("leaves the flags out of a verdict-only row", () => {
		const html = renderToStaticMarkup(<SafeguardsDetail safeguards={{ outcome: "flagged", tool_uses: { call1: "flagged" } }} />);
		expect(html).not.toContain("logdetails-safeguards-sent");
		expect(html).not.toContain("logdetails-safeguards-results-received");
	});
	it("translates the flags", async () => {
		await i18n.changeLanguage("de");
		const html = renderToStaticMarkup(<SafeguardsDetail safeguards={{ safeguards_sent: true }} />);
		expect(html).toContain("AN ANBIETER GESENDET");
		expect(html).toContain('data-testid="logdetails-safeguards-sent">Ja<');
	});
	it("summarizes the response as flagged when any tool was flagged", () => {
		const log = { safeguards: { outcome: "flagged", tool_uses: { call1: "not_flagged", call2: "flagged" } } } as unknown as LogEntry;
		const html = renderToStaticMarkup(<SafeguardsBadge log={log} />);
		expect(html).toContain('data-testid="logdetails-header-safeguards"');
		expect(html).toContain("Safeguards: Flagged");
	});
	it("summarizes an all-approved response", () => {
		const log = { safeguards: { outcome: "not_flagged", tool_uses: { call1: "not_flagged" } } } as unknown as LogEntry;
		expect(renderToStaticMarkup(<SafeguardsBadge log={log} />)).toContain("Safeguards: Approved");
	});
	it("names tool calls from Responses and Chat output", () => {
		const log = {
			responses_output: [{ type: "function_call", call_id: "call1", name: "Bash" }],
			output_message: { role: "assistant", tool_calls: [{ id: "call2", type: "function", function: { name: "Write", arguments: "{}" } }] },
		} as unknown as LogEntry;
		expect(safeguardToolNames(log)).toEqual({ call1: "Bash", call2: "Write" });
	});
});