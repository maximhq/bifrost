// @vitest-environment jsdom
import type { SecretVar } from "@/lib/types/mcp";
import { act, useState } from "react";
import { createRoot, type Root } from "react-dom/client";
import enCommon from "@/locales/en/common.json";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
	enterAuthToken,
	renameHeaderKeepingCleared,
	rowOrder,
	showsAddRow,
	switchAuthScheme,
	valueInputInTable,
	HeadersTable,
} from "./headersTable";

// A native select stands in for the Radix one, so the tests drive the table's wiring rather than Radix's pointer handling.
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

describe("renameHeaderKeepingCleared", () => {
	const headers = { "X-Amz-Target": "Textract.Analyze*", "X-Kind": "poll" };

	it("keeps a cleared row in place with its value, so validation sees it instead of the entry vanishing", () => {
		expect(Object.entries(renameHeaderKeepingCleared(headers, 0, "", "Textract.Analyze*")!)).toEqual([
			["", "Textract.Analyze*"],
			["X-Kind", "poll"],
		]);
	});

	it("finishes a rename at the same position", () => {
		const cleared = renameHeaderKeepingCleared(headers, 0, "", "Textract.Analyze*")!;
		expect(Object.entries(renameHeaderKeepingCleared(cleared, 0, "X-Target", "Textract.Analyze*")!)).toEqual([
			["X-Target", "Textract.Analyze*"],
			["X-Kind", "poll"],
		]);
	});

	it("appends a name typed into the trailing empty row, and ignores clearing it", () => {
		expect(Object.entries(renameHeaderKeepingCleared(headers, 2, "X-New", "")!)).toEqual([
			["X-Amz-Target", "Textract.Analyze*"],
			["X-Kind", "poll"],
			["X-New", ""],
		]);
		expect(renameHeaderKeepingCleared(headers, 2, "", "")).toBe(headers);
	});

	it("refuses a second cleared row, which one object cannot hold", () => {
		const cleared = renameHeaderKeepingCleared(headers, 0, "", "Textract.Analyze*")!;
		expect(renameHeaderKeepingCleared(cleared, 1, "", "poll")).toBeUndefined();
	});
});
describe("showsAddRow", () => {
	it("hides the add row while a cleared row holds the empty name, so the two cannot overwrite each other", () => {
		const headers = { "X-Amz-Target": "Textract.Analyze*" };
		expect(showsAddRow(headers, true)).toBe(true);
		const cleared = renameHeaderKeepingCleared(headers, 0, "", "Textract.Analyze*")!;
		expect(showsAddRow(cleared, true)).toBe(false);
		// Callers without keepClearedNames never hold an "" entry for long, and keep their add row.
		expect(showsAddRow(cleared, false)).toBe(true);
	});
});
describe("valueInputInTable", () => {
	it("finds the row's value input in the table that holds the key input", () => {
		const own = { name: "own" } as unknown as HTMLInputElement;
		const selectors: string[] = [];
		const table = {
			querySelector: (selector: string) => {
				selectors.push(selector);
				return own;
			},
		};
		const from = { closest: (selector: string) => (selector === "table" ? table : null) } as unknown as HTMLElement;
		expect(valueInputInTable(from, 2)).toBe(own);
		expect(selectors).toEqual(['input[data-row="2"][data-column="value"]']);
	});

	it("finds nothing outside a table", () => {
		expect(valueInputInTable({ closest: () => null } as unknown as HTMLElement, 0)).toBeNull();
	});
});

describe("rowOrder", () => {
	it("keeps a row typed as an integer-like name in place, though a plain object lists it first", () => {
		const value = { include_usage: "true", "3": "x" };
		expect(Object.keys(value)).toEqual(["3", "include_usage"]);
		expect(rowOrder(value, ["include_usage", "3"])).toEqual(["include_usage", "3"]);
		// Renaming by display position renames the row the user is typing in, not the one the object lists there.
		expect(renameHeaderKeepingCleared(value, 1, "3d", "x", ["include_usage", "3"])).toEqual({ include_usage: "true", "3d": "x" });
	});

	it("drops removed names and appends new ones", () => {
		expect(rowOrder({ b: 1, c: 2 }, ["a", "b"])).toEqual(["b", "c"]);
	});
});
describe("switchAuthScheme", () => {
	it("re-prefixes the token for plain string rows", () => {
		expect(switchAuthScheme("Bearer abc", "Basic")).toBe("Basic abc");
		expect(switchAuthScheme("Bearer abc", "none")).toBe("abc");
		expect(switchAuthScheme("abc", "Bearer")).toBe("Bearer abc");
	});

	it("re-prefixes the token for SecretVar rows", () => {
		expect(switchAuthScheme({ value: "abc", ref: "" }, "Bearer")).toEqual({ value: "Bearer abc", ref: "" });
	});

	it("stores an empty value when no token has been typed, so a bare scheme cannot be saved", () => {
		expect(switchAuthScheme("", "Bearer")).toBe("");
		expect(switchAuthScheme({ value: "", ref: "" }, "Basic")).toEqual({ value: "", ref: "" });
	});
});
describe("enterAuthToken", () => {
	it("prefixes a typed token with the shown scheme", () => {
		expect(enterAuthToken("", "Bearer", "abc")).toEqual({ scheme: "Bearer", value: "Bearer abc" });
		expect(enterAuthToken({ value: "", ref: "" }, "Bearer", { value: "abc", ref: "" })).toEqual({
			scheme: "Bearer",
			value: { value: "Bearer abc", ref: "" },
		});
	});

	it("stores an empty value when the token is erased", () => {
		expect(enterAuthToken("Bearer a", "Bearer", "")).toEqual({ scheme: "Bearer", value: "" });
	});

	it("passes an env reference through unprefixed and resets the row to Raw", () => {
		const ref = { value: "", ref: "env.MY_TOKEN", type: "env" } as const;
		expect(enterAuthToken({ value: "Bearer e", ref: "" }, "Bearer", ref)).toEqual({ scheme: "none", value: ref });
	});
});

type Headers = Record<string, string | SecretVar>;

describe("HeadersTable Authorization row", () => {
	let root: Root;
	let container: HTMLDivElement;
	let latest: Headers;
	let setExternal: (value: Headers) => void;

	function Harness({ initial, secretVars, keepClearedNames }: { initial: Headers; secretVars?: boolean; keepClearedNames?: boolean }) {
		const [value, setValue] = useState(initial);
		setExternal = setValue;
		return (
			<HeadersTable<string | SecretVar>
				value={value}
				useSecretVarInput={secretVars}
				keepClearedNames={keepClearedNames}
				onChange={(next) => {
					latest = next;
					setValue(next);
				}}
			/>
		);
	}

	beforeEach(() => {
		vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
		// jsdom has no ResizeObserver; the table only uses it to show a scroll shadow.
		vi.stubGlobal(
			"ResizeObserver",
			class {
				observe() {}
				disconnect() {}
			},
		);
		container = document.createElement("div");
		root = createRoot(container);
		latest = {};
	});
	afterEach(() => {
		act(() => root.unmount());
		vi.unstubAllGlobals();
	});

	const render = (initial: Headers, secretVars?: boolean, keepClearedNames?: boolean) =>
		act(() => root.render(<Harness initial={initial} secretVars={secretVars} keepClearedNames={keepClearedNames} />));
	const scheme = (row = 0) => container.querySelector<HTMLSelectElement>(`[data-testid="header-auth-scheme-${row}"]`);
	const valueInput = (row = 0) => container.querySelector<HTMLInputElement>(`input[data-row="${row}"][data-column="value"]`)!;
	const refHint = (row = 0) => container.querySelector(`[data-testid="header-auth-scheme-ref-hint-${row}"]`);

	function pick(choice: string, row = 0) {
		const select = scheme(row)!;
		act(() => {
			Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!.call(select, choice);
			select.dispatchEvent(new Event("change", { bubbles: true }));
		});
	}
	function enter(text: string, row = 0) {
		const input = valueInput(row);
		act(() => {
			Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, text);
			input.dispatchEvent(new Event("input", { bubbles: true }));
		});
	}
	function rename(name: string, row = 0) {
		const input = container.querySelector<HTMLInputElement>(`input[data-row="${row}"][data-column="key"]`)!;
		act(() => {
			Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, name);
			input.dispatchEvent(new Event("input", { bubbles: true }));
		});
	}
	const remove = (row = 0) => act(() => container.querySelectorAll("tbody tr")[row].querySelector("button")!.click());
	// Each keystroke is its own change event, which is what made the selector flip mid-word.
	const typeChars = (text: string, row = 0) => {
		for (let i = 1; i <= text.length; i++) enter(text.slice(0, i), row);
	};

	it("only offers the selector on Authorization rows", () => {
		render({ "X-Api-Key": "abc", authorization: "Bearer t" });
		expect(scheme(0)).toBeNull();
		expect(scheme(1)!.value).toBe("Bearer");
	});

	it("leaves a caller-rendered value cell alone", () => {
		act(() =>
			root.render(
				<HeadersTable
					value={{ Authorization: "Bearer t" }}
					onChange={() => {}}
					renderValueInput={(p) => <input value={p.value} readOnly />}
				/>,
			),
		);
		expect(scheme()).toBeNull();
	});

	it("treats Authorization as a plain key when scheme handling is off, so a replaced value is stored as typed", () => {
		act(() =>
			root.render(
				<HeadersTable
					value={{ Authorization: "Basic abc" }}
					authSchemes={false}
					onChange={(next) => {
						latest = next;
					}}
				/>,
			),
		);
		expect(scheme()).toBeNull();
		expect(valueInput().value).toBe("Basic abc");
		enter("Overview");
		expect(latest).toEqual({ Authorization: "Overview" });
	});

	it("shows only the token of an existing value and keeps it across scheme switches", () => {
		render({ Authorization: "Bearer abc" });
		expect(valueInput().value).toBe("abc");
		pick("Basic");
		expect(latest).toEqual({ Authorization: "Basic abc" });
		pick("none");
		expect(latest).toEqual({ Authorization: "abc" });
		expect(scheme()!.value).toBe("none");
	});

	it("stores nothing for a scheme with no token, and prefixes once a token is typed", () => {
		render({ Authorization: "" });
		pick("Bearer");
		expect(latest).toEqual({ Authorization: "" });
		expect(scheme()!.value).toBe("Bearer");
		typeChars("xyz");
		expect(latest).toEqual({ Authorization: "Bearer xyz" });
		enter("");
		expect(latest).toEqual({ Authorization: "" });
		expect(scheme()!.value).toBe("Bearer");
	});

	it("does not flip to a scheme while one is typed out in Raw mode", () => {
		render({ Authorization: "" });
		typeChars("Bearer xyz");
		expect(scheme()!.value).toBe("none");
		expect(valueInput().value).toBe("Bearer xyz");
		expect(latest).toEqual({ Authorization: "Bearer xyz" });
	});

	it("adopts the scheme of a full value pasted while a scheme is selected", () => {
		render({ Authorization: "" });
		pick("Bearer");
		enter("Basic dXNlcjpwYXNz");
		expect(latest).toEqual({ Authorization: "Basic dXNlcjpwYXNz" });
		expect(scheme()!.value).toBe("Basic");
		expect(valueInput().value).toBe("dXNlcjpwYXNz");
	});

	it("follows a value replaced from outside that contradicts the picked scheme", () => {
		render({ Authorization: "" });
		pick("Bearer");
		act(() => setExternal({ Authorization: "Basic q" }));
		expect(scheme()!.value).toBe("Basic");
		expect(valueInput().value).toBe("q");
	});

	it.each([false, true])("keeps the picked scheme across a rename (keepClearedNames=%s)", (keepClearedNames) => {
		render({ Authorization: "" }, false, keepClearedNames);
		pick("Bearer");
		rename("authorization");
		expect(scheme()!.value).toBe("Bearer");
		enter("abc");
		expect(latest).toEqual({ authorization: "Bearer abc" });
	});

	it("keeps the picked scheme when a rename is rejected as a duplicate", () => {
		render({ Authorization: "", authorization: "Basic q" });
		pick("Bearer");
		rename("authorization");
		enter("abc");
		expect(latest).toEqual({ Authorization: "Bearer abc", authorization: "Basic q" });
	});

	it.each([false, true])("forgets the picked scheme when its row is deleted (keepClearedNames=%s)", (keepClearedNames) => {
		render({ Authorization: "", "X-Kind": "poll" }, false, keepClearedNames);
		pick("Bearer");
		remove(0);
		rename("Authorization", 1);
		expect(scheme(1)!.value).toBe("none");
	});

	it("prefixes SecretVar rows the same way", () => {
		render({ Authorization: { value: "", ref: "" } }, true);
		pick("Bearer");
		expect(latest).toEqual({ Authorization: { value: "", ref: "" } });
		typeChars("abc");
		expect(latest).toEqual({ Authorization: { value: "Bearer abc", ref: "" } });
	});

	it("sends an env reference unprefixed and says so, instead of silently dropping the scheme", () => {
		render({ Authorization: { value: "", ref: "" } }, true);
		pick("Bearer");
		expect(refHint()).toBeNull();
		typeChars("env.MY_TOKEN");
		expect(latest).toEqual({ Authorization: { value: "", ref: "env.MY_TOKEN", type: "env" } });
		expect(scheme()!.value).toBe("none");
		expect(scheme()!.disabled).toBe(true);
		expect(refHint()!.textContent).toBe(enCommon.authScheme.refSentAsIs);
	});
});