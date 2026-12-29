// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const supported = vi.hoisted(() => vi.fn(() => ["UTC", "Europe/Paris"]));
vi.mock("@/lib/timezones", async (original) => ({ ...(await original<object>()), getSupportedTimezones: supported }));

import { DateTimePickerWithRange } from "./datePickerWithRange";

let host: HTMLDivElement;
let root: Root;

const render = (open: boolean) =>
	act(async () =>
		root.render(<DateTimePickerWithRange showTimezone timezone="UTC" open={open} dateTime={{ from: new Date(0), to: new Date(1e9) }} />),
	);

beforeEach(() => {
	vi.stubGlobal(
		"ResizeObserver",
		class {
			observe() {}
			unobserve() {}
			disconnect() {}
		},
	);
	vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
	supported.mockClear();
	host = document.body.appendChild(document.createElement("div"));
	root = createRoot(host);
});
afterEach(() => {
	act(() => root.unmount());
	host.remove();
	vi.unstubAllGlobals();
});

it("names the timezones only once the picker opens, and not again when it closes", async () => {
	await render(false);
	expect(supported).not.toHaveBeenCalled();

	await render(true);
	expect(supported).toHaveBeenCalledTimes(1);
	expect(document.body.textContent).toContain("UTC (UTC)");

	await render(false);
	await render(true);
	expect(supported).toHaveBeenCalledTimes(1);
});