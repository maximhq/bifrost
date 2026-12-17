import { renderToStaticMarkup } from "react-dom/server";
import { defaultRehypePlugins, Streamdown } from "streamdown";
import { describe, expect, it } from "vitest";
import { citationPlugin, searchSources, webCitations } from "./webSearch";

const citation = { type: "url_citation", url: "https://example.org/a", title: "Example", end_index: 4 };

describe("web search output", () => {
	it("keeps named APIs and only links to web URLs", () => {
		expect(
			searchSources({
				type: "web_search_call",
				action: {
					sources: [
						{ type: "url", url: citation.url, title: citation.title },
						{ type: "api", name: "Weather" },
						{ type: "url", url: "javascript:alert(1)" },
						{ type: "url", url: "broken" },
					],
				},
			}),
		).toEqual([{ title: "Example", url: citation.url, domain: "example.org" }, { title: "Weather" }]);
		expect(searchSources({ type: "web_search_call" })).toEqual([]);
	});
	it("labels untitled sources with host and path", () => {
		expect(
			searchSources({
				type: "web_search_call",
				action: {
					sources: [
						{ type: "url", url: "https://go.dev/doc/devel/release/?x=1" },
						{ type: "url", url: "https://go.dev/" },
					],
				},
			}).map((s) => s.title),
		).toEqual(["go.dev/doc/devel/release", "go.dev"]);
	});
	it("combines part offsets and reuses numbers for repeated URLs", () => {
		const result = webCitations([
			{ type: "message", content: "intro " },
			{
				type: "message",
				content: [
					{ type: "output_text", text: "fact one", annotations: [citation, { ...citation, type: "file_citation" }] },
					{ type: "refusal", refusal: "..." },
					{
						type: "output_text",
						text: "fact two",
						annotations: [citation, { ...citation, url: "https://example.net", end_index: 99 }, { ...citation, url: "data:text/html,bad" }],
					},
				],
			},
		]);
		expect(result.markers).toEqual([
			{ number: 1, offset: 10 },
			{ number: 1, offset: 21 },
			{ number: 2, offset: 25 },
		]);
		expect(result.sources.map((s) => s.domain)).toEqual(["example.org", "example.net"]);
		expect(webCitations([])).toEqual({ markers: [], sources: [] });
	});
	it("inserts superscripts into prose without splitting links or code", () => {
		const text = "fact and **bold** [link](https://example.org) with `code`.";
		const annotations = [4, text.indexOf("link") + 2, text.indexOf("code") + 2].map((end_index) => ({ ...citation, end_index }));
		const { markers } = webCitations([{ type: "message", content: [{ type: "output_text", text, annotations }] }]);
		const html = renderToStaticMarkup(
			<Streamdown mode="static" rehypePlugins={[...Object.values(defaultRehypePlugins), citationPlugin(markers)]}>
				{text}
			</Streamdown>,
		);
		expect(html).toMatch(/fact<sup[^>]*>\[1\]<\/sup> and/);
		expect(html).toContain('data-streamdown="link"');
		expect(html).toMatch(/link<\/button><sup/);
		expect(html).toMatch(/code<\/code><sup/);
	});
});