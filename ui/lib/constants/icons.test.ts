// @vitest-environment jsdom
import { statSync } from "node:fs";
import { join, resolve } from "node:path";
import { act, createElement } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ProviderIcons, type ProviderIconType, providerIconUrl, RenderProviderIcon, resolveProviderIconKey } from "./icons";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const theme = vi.hoisted(() => ({ resolvedTheme: "light" as string | undefined }));
vi.mock("next-themes", () => ({ useTheme: () => ({ resolvedTheme: theme.resolvedTheme }) }));

afterEach(() => {
	vi.unstubAllGlobals();
});

describe("resolveProviderIconKey", () => {
	it("resolves a provider that has a mark of its own", () => {
		expect(resolveProviderIconKey("openai")).toBe("openai");
		expect(resolveProviderIconKey("uncensoredlabs")).toBe("uncensoredlabs");
	});

	it("falls back to the base provider type for a custom provider", () => {
		expect(resolveProviderIconKey("my-gateway", "openai")).toBe("openai");
	});

	it("returns undefined for a provider with no mark and no base type", () => {
		expect(resolveProviderIconKey("my-gateway")).toBeUndefined();
	});

	// `in` walks the prototype chain, so inherited keys look like real icon entries and
	// RenderProviderIcon then calls a non-component as a component.
	it("does not treat inherited object keys as icons", () => {
		for (const inherited of ["__proto__", "constructor", "toString", "hasOwnProperty", "valueOf"]) {
			expect(resolveProviderIconKey(inherited), inherited).toBeUndefined();
		}
	});

	it("does not resolve an inherited key reached through the base provider type", () => {
		expect(resolveProviderIconKey("my-gateway", "constructor")).toBeUndefined();
	});
});

describe("providerIconUrl", () => {
	it("returns root-relative asset URLs at the domain root", () => {
		vi.stubGlobal("window", { __BIFROST_BASE_PATH__: undefined });
		expect(providerIconUrl("bedrock")).toBe("/images/providers/bedrock.svg");
		expect(providerIconUrl("bedrock_mantle")).toBe("/images/providers/bedrock.svg");
		expect(providerIconUrl("soniox")).toBe("/images/soniox.svg");
		expect(providerIconUrl("openai", "light")).toBe("/images/providers/openai.svg");
		expect(providerIconUrl("openai", "dark")).toBe("/images/providers/openai-dark.svg");
		expect(providerIconUrl("uncensoredlabs", "light")).toBe("/images/providers/uncensoredlabs.svg");
		expect(providerIconUrl("uncensoredlabs", "dark")).toBe("/images/providers/uncensoredlabs-dark.svg");
		expect(providerIconUrl("sarvam", "dark")).toBe("/images/providers/sarvam-dark.svg");
	});

	it("prefixes asset URLs with the runtime base path", () => {
		vi.stubGlobal("window", { __BIFROST_BASE_PATH__: "/bifrost" });
		expect(providerIconUrl("bedrock")).toBe("/bifrost/images/providers/bedrock.svg");
		expect(providerIconUrl("anthropic", "dark")).toBe("/bifrost/images/providers/anthropic-dark.svg");
		expect(providerIconUrl("uncensoredlabs", "dark")).toBe("/bifrost/images/providers/uncensoredlabs-dark.svg");
		expect(providerIconUrl("soniox")).toBe("/bifrost/images/soniox.svg");
	});

	it("points every provider icon (light and dark) at a file present under ui/public", () => {
		vi.stubGlobal("window", { __BIFROST_BASE_PATH__: undefined });
		const publicDir = resolve(__dirname, "../../public");
		for (const provider of Object.keys(ProviderIcons) as ProviderIconType[]) {
			for (const theme of ["light", "dark"] as const) {
				const url = providerIconUrl(provider, theme);
				const diskPath = join(publicDir, url);
				expect(statSync(diskPath, { throwIfNoEntry: false })?.isFile(), `${provider} (${theme}) -> ${url}`).toBe(true);
			}
		}
	});
});

describe("RenderProviderIcon", () => {
	afterEach(() => {
		vi.unstubAllGlobals();
		theme.resolvedTheme = "light";
	});

	function renderedSrc(): string | null {
		const container = document.createElement("div");
		const root = createRoot(container);
		act(() => root.render(createElement(RenderProviderIcon, { provider: "openai" })));
		const src = container.querySelector("img")?.getAttribute("src") ?? null;
		act(() => root.unmount());
		return src;
	}

	it("renders the dark asset under the base path in dark mode", () => {
		vi.stubGlobal("__BIFROST_BASE_PATH__", "/bifrost");
		theme.resolvedTheme = "dark";
		expect(renderedSrc()).toBe("/bifrost/images/providers/openai-dark.svg");
	});

	it("renders the light asset under the base path in light mode", () => {
		vi.stubGlobal("__BIFROST_BASE_PATH__", "/bifrost");
		theme.resolvedTheme = "light";
		expect(renderedSrc()).toBe("/bifrost/images/providers/openai.svg");
	});
});
describe("provider icons", () => {
	const providers = Object.keys(ProviderIcons) as ProviderIconType[];

	function render(provider: ProviderIconType) {
		const container = document.createElement("div");
		const root = createRoot(container);
		act(() => root.render(createElement(RenderProviderIcon, { provider })));
		return { container, unmount: () => act(() => root.unmount()) };
	}

	it.each(providers)("keeps the %s logo out of the accessible name of the control it sits in", (provider) => {
		const { container, unmount } = render(provider);
		const img = container.querySelector("img")!;
		expect(img.getAttribute("alt")).toBe("");
		expect(img.getAttribute("aria-hidden")).toBe("true");
		unmount();
	});

	it.each(providers)("shows the %s initial in place of a logo that fails to load", (provider) => {
		const { container, unmount } = render(provider);
		act(() => {
			container.querySelector("img")!.dispatchEvent(new Event("error"));
		});
		expect(container.querySelector("img")).toBeNull();
		const fallback = container.querySelector('[data-testid="provider-icon-fallback"]')!;
		expect(fallback.textContent).toMatch(/^\S$/);
		expect(fallback.getAttribute("aria-hidden")).toBe("true");
		unmount();
	});

	it.each(["h-4 w-4", "size-3.5", "h-5 w-5"])("keeps a failed logo inside the caller's %s slot", (slot) => {
		const container = document.createElement("div");
		const root = createRoot(container);
		act(() => root.render(createElement(RenderProviderIcon, { provider: "openai", className: slot })));
		const img = container.querySelector("img")!;
		const sizeClasses = (el: Element) =>
			el
				.getAttribute("class")!
				.split(" ")
				.filter((c) => /^(w|h|size)-/.test(c))
				.sort();
		const imgSize = sizeClasses(img);
		act(() => {
			img.dispatchEvent(new Event("error"));
		});
		const fallback = container.querySelector<HTMLElement>('[data-testid="provider-icon-fallback"]')!;
		// Inline sizes would override the caller's classes, so the box takes its size from classes only.
		expect(fallback.style.width).toBe("");
		expect(fallback.style.height).toBe("");
		expect(sizeClasses(fallback)).toEqual(imgSize);
		act(() => root.unmount());
	});
});