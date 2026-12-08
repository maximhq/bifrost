// @vitest-environment jsdom
import { act, type ComponentProps } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ReviewForm } from "./runReport";

const mocks = vi.hoisted(() => ({ review: vi.fn(), toast: vi.fn() }));
vi.mock("@/lib/store", () => ({
	getErrorMessage: () => "",
	useReviewEvalRunResultMutation: () => [(args: unknown) => ({ unwrap: () => Promise.resolve(mocks.review(args)) }), { isLoading: false }],
}));
vi.mock("@/hooks/use-toast", () => ({ useToast: () => ({ toast: mocks.toast }) }));
vi.mock("react-i18next", async (importOriginal) => ({
	...(await importOriginal<typeof import("react-i18next")>()),
	useTranslation: () => ({ t: (key: string) => key }),
}));

let root: Root;
let container: HTMLDivElement;
beforeEach(() => {
	vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
	mocks.review.mockReset();
	mocks.toast.mockReset();
	container = document.createElement("div");
	document.body.appendChild(container);
	root = createRoot(container);
});
afterEach(() => {
	act(() => root.unmount());
	container.remove();
	vi.unstubAllGlobals();
});

const numberConfig = { evaluation_type: "number" } as unknown as ComponentProps<typeof ReviewForm>["evaluatorConfig"];

const render = (
	language: string,
	evaluatorConfig: ComponentProps<typeof ReviewForm>["evaluatorConfig"],
	extra: Partial<ComponentProps<typeof ReviewForm>> = {},
) =>
	act(() =>
		root.render(
			<ReviewForm
				runId="r1"
				entryId="e1"
				attempt={1}
				refreshFailed={false}
				onStale={vi.fn()}
				evaluatorId="ev1"
				evaluatorVersion={1}
				evaluatorConfig={evaluatorConfig}
				language={language}
				{...extra}
			/>,
		),
	);

async function typeScoreAndSubmit(text: string) {
	const input = container.querySelector<HTMLInputElement>('[data-testid="run-review-score-input"]')!;
	await act(async () => {
		Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, text);
		input.dispatchEvent(new Event("input", { bubbles: true }));
	});
	const form = container.querySelector<HTMLFormElement>('[data-testid="run-review-form"]')!;
	await act(async () => {
		form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
	});
}

it("reads a typed score with the decimal mark of the language the form was given", async () => {
	render("de", numberConfig);
	await typeScoreAndSubmit("1,5");
	expect(mocks.review).toHaveBeenCalledTimes(1);
	expect(mocks.review.mock.calls[0][0]).toMatchObject({ score: 1.5 });
});

it("checks a typed score against the current language after the language changes", async () => {
	render("de", numberConfig);
	render("en", numberConfig);
	await typeScoreAndSubmit("1,5");
	expect(mocks.review).not.toHaveBeenCalled();
	expect(container.querySelector('[data-testid="run-review-score-error"]')?.textContent).toBeTruthy();
});

it("takes the grading controls from the config the run holds, with no request for the evaluator", () => {
	render("en", { evaluation_type: "yes_no" } as unknown as ComponentProps<typeof ReviewForm>["evaluatorConfig"]);
	const yes = container.querySelector<HTMLButtonElement>('[data-testid="run-review-yes-btn"]')!;
	expect(yes).toBeTruthy();
	expect(yes.disabled).toBe(false);
	expect(container.querySelector('[data-testid="run-review-score-input"]')).toBeNull();
	expect(container.querySelector('[data-testid="run-review-versions-retry-btn"]')).toBeNull();
});

it("keeps every control disabled while the run holds no config for the pinned version", () => {
	render("en", undefined);
	for (const id of ["run-review-yes-btn", "run-review-no-btn", "run-review-score-input"]) {
		const control = container.querySelector<HTMLButtonElement | HTMLInputElement>(`[data-testid="${id}"]`);
		expect(control === null || control.disabled).toBe(true);
	}
	expect(container.querySelector<HTMLButtonElement>('[data-testid="run-review-yes-btn"]')!.disabled).toBe(true);
});
it("starts a blank form when the attempt it scores changes", async () => {
	render("en", numberConfig, { attempt: 1 });
	const input = () => container.querySelector<HTMLInputElement>('[data-testid="run-review-score-input"]')!;
	await act(async () => {
		Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input(), "7");
		input().dispatchEvent(new Event("input", { bubbles: true }));
	});
	expect(input().value).toBe("7");
	render("en", numberConfig, { attempt: 2 });
	expect(input().value).toBe("");
});

it("tells the reviewer the entry was rerun before it reads the entry again", async () => {
	mocks.review.mockImplementation(() => {
		throw { status: 409 };
	});
	const order: string[] = [];
	mocks.toast.mockImplementation(() => order.push("toast"));
	render("en", numberConfig, { onStale: () => order.push("reload") });
	await typeScoreAndSubmit("3");
	expect(order).toEqual(["toast", "reload"]);
});