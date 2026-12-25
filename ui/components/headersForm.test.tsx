// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import HeadersForm, { type HeadersFormProps } from "./headersForm";

// A native select stands in for the Radix one, so the tests drive the form's wiring rather than Radix's pointer handling.
vi.mock("@/components/authSchemeSelect", () => ({
	AuthSchemeSelect: (props: { value: string; onValueChange: (v: string) => void; disabled?: boolean; "data-testid"?: string }) => (
		<select
			data-testid={props["data-testid"]}
			value={props.value}
			disabled={props.disabled}
			onChange={(e) => props.onValueChange(e.target.value)}
		>
			<option value="none">Raw</option>
			<option value="Bearer">Bearer</option>
			<option value="Basic">Basic</option>
		</select>
	),
}));

describe("HeadersForm Authorization field", () => {
	let root: Root;
	let container: HTMLDivElement;
	let tested: Record<string, string>[];

	beforeEach(() => {
		vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
		container = document.createElement("div");
		root = createRoot(container);
		tested = [];
	});
	afterEach(() => {
		act(() => root.unmount());
		vi.unstubAllGlobals();
	});

	const render = (props: Partial<HeadersFormProps> = {}) =>
		act(() =>
			root.render(
				<HeadersForm
					requiredKeys={["Authorization"]}
					onSubmit={() => {}}
					onTest={(values) => {
						tested.push(values);
					}}
					{...props}
				/>,
			),
		);
	const scheme = () => container.querySelector<HTMLSelectElement>('[data-testid="headers-form-scheme-Authorization"]')!;
	const input = () => container.querySelector<HTMLInputElement>('[data-testid="headers-form-input-Authorization"]')!;
	const testButton = () => container.querySelector<HTMLButtonElement>('[data-testid="headers-form-test-btn"]')!;

	function pick(choice: string) {
		act(() => {
			Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!.call(scheme(), choice);
			scheme().dispatchEvent(new Event("change", { bubbles: true }));
		});
	}
	function enter(text: string) {
		act(() => {
			Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input(), text);
			input().dispatchEvent(new Event("input", { bubbles: true }));
		});
	}
	// Each keystroke is its own change event, which is what made the selector flip mid-word.
	const typeChars = (text: string) => {
		for (let i = 1; i <= text.length; i++) enter(text.slice(0, i));
	};
	const runTest = async () => {
		await act(async () => testButton().click());
		return tested.at(-1);
	};

	it("only offers the selector on Authorization", () => {
		render({ requiredKeys: ["X-Api-Key"] });
		expect(container.querySelector('[data-testid="headers-form-scheme-X-Api-Key"]')).toBeNull();
	});

	it("shows only the token of a prefilled value", () => {
		render({ initialValues: { Authorization: "Bearer abc" } });
		expect(scheme().value).toBe("Bearer");
		expect(input().value).toBe("abc");
	});

	it("submits the prefixed token", async () => {
		render();
		pick("Bearer");
		typeChars("abc");
		expect(await runTest()).toEqual({ Authorization: "Bearer abc" });
	});

	it("does not count a scheme with no token as filled", () => {
		render();
		pick("Bearer");
		expect(scheme().value).toBe("Bearer");
		expect(testButton().disabled).toBe(true);
	});

	it("does not overwrite a stored credential when only a scheme is picked", async () => {
		render({ previouslySubmittedKeys: ["Authorization"] });
		pick("Bearer");
		expect(await runTest()).toEqual({});
	});

	it("does not flip to a scheme while one is typed out in Raw mode, and treats the bare scheme as blank", () => {
		render();
		typeChars("Bearer ");
		expect(scheme().value).toBe("none");
		expect(input().value).toBe("Bearer ");
		expect(testButton().disabled).toBe(true);
	});

	it("adopts the scheme of a full value pasted while a scheme is selected", async () => {
		render();
		pick("Bearer");
		enter("Basic dXNlcjpwYXNz");
		expect(scheme().value).toBe("Basic");
		expect(input().value).toBe("dXNlcjpwYXNz");
		expect(await runTest()).toEqual({ Authorization: "Basic dXNlcjpwYXNz" });
	});
});