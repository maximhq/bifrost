import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { Progress } from "./progress";

// The bar's value reaches the progressbar role, so assistive technology reads
// it, within the bar's range however far past it the value shown goes.
describe("Progress", () => {
	it("exposes its value", () => {
		const html = renderToStaticMarkup(<Progress value={40} aria-label="Checking" />);
		expect(html).toContain('role="progressbar"');
		expect(html).toContain('aria-valuenow="40"');
		expect(html).toContain('aria-label="Checking"');
	});

	it("keeps the exposed value within its range", () => {
		expect(renderToStaticMarkup(<Progress value={140} />)).toContain('aria-valuenow="100"');
		expect(renderToStaticMarkup(<Progress value={-5} />)).toContain('aria-valuenow="0"');
		expect(renderToStaticMarkup(<Progress value={30} max={50} />)).toContain('aria-valuenow="30"');
	});

	it("is indeterminate without a value", () => {
		expect(renderToStaticMarkup(<Progress />)).not.toContain("aria-valuenow");
	});
});