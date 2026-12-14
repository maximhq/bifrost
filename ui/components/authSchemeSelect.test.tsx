// @vitest-environment jsdom
import { changeLocale } from "@/lib/i18n";
import deCommon from "@/locales/de/common.json";
import type { ReactNode } from "react";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { AuthSchemeSelect } from "./authSchemeSelect";

const flatten = vi.hoisted(() => ({ on: true }));

// Flattened Radix primitives: the root becomes a native select and each item an option, so the test sees
// the options and labels the component passes without driving Radix's portal and pointer handling.
// With flatten.on false the real primitives render, for checks on the trigger itself.
vi.mock("@/components/ui/select", async (importOriginal) => {
	const real = await importOriginal<typeof import("@/components/ui/select")>();
	return {
		Select: (props: { value: string; onValueChange: (v: string) => void; disabled?: boolean; children: ReactNode }) =>
			flatten.on ? (
				<select data-testid="scheme" value={props.value} disabled={props.disabled} onChange={(e) => props.onValueChange(e.target.value)}>
					{props.children}
				</select>
			) : (
				<real.Select {...props} />
			),
		SelectTrigger: (props: Parameters<typeof real.SelectTrigger>[0]) => (flatten.on ? null : <real.SelectTrigger {...props} />),
		SelectValue: (props: Parameters<typeof real.SelectValue>[0]) => (flatten.on ? null : <real.SelectValue {...props} />),
		SelectContent: (props: Parameters<typeof real.SelectContent>[0]) =>
			flatten.on ? <>{props.children}</> : <real.SelectContent {...props} />,
		SelectItem: (props: Parameters<typeof real.SelectItem>[0]) =>
			flatten.on ? <option value={props.value}>{props.children}</option> : <real.SelectItem {...props} />,
	};
});

let root: Root;
let container: HTMLDivElement;
beforeEach(async () => {
	// A non-English locale, so a hardcoded English label would fail.
	await changeLocale("de");
	vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
	container = document.createElement("div");
	root = createRoot(container);
});
afterEach(async () => {
	act(() => root.unmount());
	flatten.on = true;
	vi.unstubAllGlobals();
	await changeLocale("en");
});

it("offers Raw (translated) plus each scheme, and reports the picked one", () => {
	const onValueChange = vi.fn();
	act(() => root.render(<AuthSchemeSelect value="none" onValueChange={onValueChange} />));
	const select = container.querySelector<HTMLSelectElement>('[data-testid="scheme"]')!;
	expect(Array.from(select.options).map((o) => [o.value, o.textContent])).toEqual([
		["none", deCommon.authScheme.raw],
		["Bearer", "Bearer"],
		["Basic", "Basic"],
	]);
	act(() => {
		Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!.call(select, "Basic");
		select.dispatchEvent(new Event("change", { bubbles: true }));
	});
	expect(onValueChange).toHaveBeenCalledWith("Basic");
});
it("names its trigger, since the selected option is the combobox's value and not its name", () => {
	flatten.on = false;
	act(() => root.render(<AuthSchemeSelect value="Bearer" onValueChange={() => {}} data-testid="trigger" />));
	const trigger = container.querySelector('[data-testid="trigger"]')!;
	expect(trigger.getAttribute("role")).toBe("combobox");
	expect(trigger.getAttribute("aria-label")).toBe(deCommon.authScheme.label);
});