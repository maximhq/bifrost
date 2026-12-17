import { existsSync } from "node:fs";
import { join, resolve } from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ProviderIcons, type ProviderIconType, providerIconUrl, resolveProviderIconKey } from "./icons";

afterEach(() => {
	vi.unstubAllGlobals();
});

describe("resolveProviderIconKey", () => {
	it("resolves a provider that has a mark of its own", () => {
		expect(resolveProviderIconKey("openai")).toBe("openai");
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
		expect(providerIconUrl("sarvam", "dark")).toBe("/images/providers/sarvam-dark.svg");
	});

	it("prefixes asset URLs with the runtime base path", () => {
		vi.stubGlobal("window", { __BIFROST_BASE_PATH__: "/bifrost" });
		expect(providerIconUrl("bedrock")).toBe("/bifrost/images/providers/bedrock.svg");
		expect(providerIconUrl("anthropic", "dark")).toBe("/bifrost/images/providers/anthropic-dark.svg");
		expect(providerIconUrl("soniox")).toBe("/bifrost/images/soniox.svg");
	});

	it("points every provider icon (light and dark) at a file present under ui/public", () => {
		vi.stubGlobal("window", { __BIFROST_BASE_PATH__: undefined });
		const publicDir = resolve(__dirname, "../../public");
		for (const provider of Object.keys(ProviderIcons) as ProviderIconType[]) {
			for (const theme of ["light", "dark"] as const) {
				const url = providerIconUrl(provider, theme);
				const diskPath = join(publicDir, url);
				expect(existsSync(diskPath), `${provider} (${theme}) -> ${url}`).toBe(true);
			}
		}
	});
});