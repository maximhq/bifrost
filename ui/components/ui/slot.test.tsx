import { Button } from "@/components/ui/button";
import { Tooltip, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import fs from "fs";
import path from "path";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";

function isAtLeastVersion(version: string, minimum: [number, number, number]): boolean {
	const parts = version
		.split("-")[0]
		.split(".")
		.map((part) => Number.parseInt(part, 10));
	const [major = 0, minor = 0, patch = 0] = parts;
	if (major !== minimum[0]) return major > minimum[0];
	if (minor !== minimum[1]) return minor > minimum[1];
	return patch >= minimum[2];
}

describe("@radix-ui/react-slot", () => {
	it("SSR-renders nested asChild TooltipTrigger -> Button -> anchor", () => {
		const html = renderToStaticMarkup(
			createElement(
				TooltipProvider,
				null,
				createElement(
					Tooltip,
					null,
					createElement(
						TooltipTrigger,
						{ asChild: true },
						createElement(Button, { asChild: true }, createElement("a", { href: "/workspace/dashboard" }, "Dashboard")),
					),
				),
			),
		);

		expect(html).toContain('href="/workspace/dashboard"');
		expect(html).toContain("Dashboard");
	});

	it("resolves installed @radix-ui/react-slot >= 1.2.5", () => {
		const uiDir = path.resolve(__dirname, "../..");
		const slotPkg = JSON.parse(fs.readFileSync(path.join(uiDir, "node_modules/@radix-ui/react-slot/package.json"), "utf8")) as {
			version: string;
		};

		expect(isAtLeastVersion(slotPkg.version, [1, 2, 5])).toBe(true);
	});
});