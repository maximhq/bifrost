// @vitest-environment jsdom
import { act } from "react";
import { createRoot } from "react-dom/client";
import { describe, expect, it } from "vitest";
import { DiscordIcon, GithubIcon } from "./socialIcons";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function renderSvg(element: React.ReactElement): SVGSVGElement {
	const container = document.createElement("div");
	const root = createRoot(container);
	act(() => root.render(element));
	const svg = container.querySelector("svg");
	act(() => root.unmount());
	if (!svg) throw new Error("no svg rendered");
	return svg;
}

describe.each([
	["DiscordIcon", DiscordIcon],
	["GithubIcon", GithubIcon],
])("%s", (_name, Icon) => {
	it("renders a 16px svg by default, hidden from assistive tech", () => {
		const svg = renderSvg(<Icon />);
		expect(svg.getAttribute("width")).toBe("16");
		expect(svg.getAttribute("height")).toBe("16");
		expect(svg.getAttribute("aria-hidden")).toBe("true");
	});

	it("honours size and forwards extra props", () => {
		const svg = renderSvg(<Icon size={24} className="icon-x" data-testid="social" />);
		expect(svg.getAttribute("width")).toBe("24");
		expect(svg.getAttribute("height")).toBe("24");
		expect(svg.getAttribute("class")).toBe("icon-x");
		expect(svg.getAttribute("data-testid")).toBe("social");
	});

	it("does not leak strokeWidth onto the svg", () => {
		expect(renderSvg(<Icon strokeWidth={3} />).hasAttribute("stroke-width")).toBe(false);
	});
});