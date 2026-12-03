import { Button } from "@/components/ui/button";
import { Tooltip, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import fs from "fs";
import path from "path";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";

describe("@radix-ui/react-slot React 19 regression guard", () => {
	it("renders nested asChild TooltipTrigger -> Button -> anchor without error", () => {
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

	it("pins and resolves @radix-ui/react-slot 1.2.5 via overrides", () => {
		const uiDir = path.resolve(__dirname, "../..");
		const uiPkg = JSON.parse(fs.readFileSync(path.join(uiDir, "package.json"), "utf8")) as {
			dependencies: Record<string, string>;
			overrides?: Record<string, string>;
		};
		const slotPkg = JSON.parse(fs.readFileSync(path.join(uiDir, "node_modules/@radix-ui/react-slot/package.json"), "utf8")) as {
			version: string;
		};

		expect(uiPkg.dependencies["@radix-ui/react-slot"]).toBe("1.2.5");
		expect(uiPkg.overrides?.["@radix-ui/react-slot"]).toBe("$@radix-ui/react-slot");
		expect(slotPkg.version).toBe("1.2.5");
	});
});