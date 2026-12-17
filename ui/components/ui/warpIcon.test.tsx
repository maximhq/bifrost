// @vitest-environment jsdom
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { WarpIcon } from "./warpIcon";

function render(props: React.ComponentProps<typeof WarpIcon> = {}) {
	const host = document.createElement("div");
	host.innerHTML = renderToStaticMarkup(<WarpIcon {...props} />);
	return host.querySelector("svg")!;
}

describe("WarpIcon", () => {
	it("draws three stroked circles in currentColor with no fill and no title", () => {
		const svg = render();
		expect(svg.querySelectorAll("circle")).toHaveLength(3);
		expect(svg.querySelector("path")).toBeNull();
		expect(svg.querySelector("title")).toBeNull();
		expect(svg.getAttribute("fill")).toBe("none");
		expect(svg.getAttribute("stroke")).toBe("currentColor");
		expect(svg.getAttribute("stroke-width")).toBe("1.5");
		expect(svg.getAttribute("aria-hidden")).toBe("true");
	});

	it("passes strokeWidth and other props through", () => {
		const svg = render({ strokeWidth: 2, className: "size-4" });
		expect(svg.getAttribute("stroke-width")).toBe("2");
		expect(svg.getAttribute("class")).toBe("size-4");
	});
});