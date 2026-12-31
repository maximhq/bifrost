// @vitest-environment jsdom
import { act, type ReactNode } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import LivePlayground from "./page";

// Exercise the playground's selection state through the existing selector contracts.
// 测试页面怎样使用原有选择器及其值变化，不重复测试共享组件自身的搜索和分页。
vi.mock("@/components/ui/select", () => ({
	Select: ({ value, onValueChange, children }: { value: string; onValueChange: (value: string) => void; children: ReactNode }) => (
		<select data-testid="delegation-mode" value={value} onChange={(event) => onValueChange(event.target.value)}>
			{children}
		</select>
	),
	SelectTrigger: () => null,
	SelectValue: () => null,
	SelectContent: ({ children }: { children: ReactNode }) => children,
	SelectItem: ({ value }: { value: string }) => <option value={value}>{value}</option>,
}));

interface SelectorProps {
	value: string;
	onChange: (value: string) => void;
	disabled?: boolean;
	"data-testid"?: string;
}

vi.mock("@/components/ui/providerSelector", () => ({
	ProviderSelector: ({ value, onChange, disabled, source, "data-testid": testId }: SelectorProps & { source?: string }) => (
		<select data-testid={testId} data-source={source} value={value} disabled={disabled} onChange={(event) => onChange(event.target.value)}>
			<option value="" />
			<option value="gemini">Gemini</option>
			<option value="anthropic">Anthropic</option>
		</select>
	),
}));

vi.mock("@/components/ui/modelSelector", () => ({
	ModelSelector: ({
		value,
		onChange,
		disabled,
		provider,
		allowCustomModel,
		"data-testid": testId,
	}: SelectorProps & { provider?: string; allowCustomModel?: boolean }) => (
		<select
			data-testid={testId}
			data-provider={provider}
			data-allow-custom={String(Boolean(allowCustomModel))}
			value={value}
			disabled={disabled}
			onChange={(event) => onChange(event.target.value)}
		>
			<option value="" />
			{provider && <option value={`${provider}-model`}>{provider}-model</option>}
			{provider === "openai" && <option value="gpt-live-1.2">gpt-live-1.2</option>}
		</select>
	),
}));

vi.mock("./views/liveMedia", () => ({ default: () => null }));

describe("Live playground client backend selection", () => {
	let container: HTMLDivElement;
	let root: ReturnType<typeof createRoot>;

	beforeEach(() => {
		vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container);
		act(() => root.render(<LivePlayground />));
	});

	afterEach(() => {
		act(() => root.unmount());
		container.remove();
		vi.unstubAllGlobals();
	});

	function select(testId: string) {
		return container.querySelector<HTMLSelectElement>(`[data-testid="${testId}"]`)!;
	}

	function change(testId: string, value: string) {
		act(() => {
			const input = select(testId);
			input.value = value;
			input.dispatchEvent(new Event("change", { bubbles: true }));
		});
	}

	it("requires a configured provider and one of its listed models, resetting the model when switching providers", () => {
		change("delegation-mode", "client");
		expect(select("live-client-provider").dataset.source).toBe("configured");
		expect(select("live-client-model").disabled).toBe(true);
		expect(select("live-client-model").dataset.allowCustom).toBe("false");
		change("live-client-provider", "gemini");
		expect(select("live-client-model").disabled).toBe(false);
		expect(select("live-client-model").dataset.provider).toBe("gemini");
		change("live-client-model", "gemini-model");
		expect(select("live-client-model").value).toBe("gemini-model");
		change("live-client-provider", "anthropic");
		expect(select("live-client-model").dataset.provider).toBe("anthropic");
		expect(select("live-client-model").value).toBe("");
		expect(container.querySelector<HTMLButtonElement>('button[type="submit"]')?.disabled).toBe(true);
		change("live-client-model", "anthropic-model");
		expect(container.querySelector<HTMLButtonElement>('button[type="submit"]')?.disabled).toBe(false);
	});
});
