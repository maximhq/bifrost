import { describe, expect, it } from "vitest";
import type { BrandingState } from "@/lib/store/apis/brandingApi";
import { isBrandingState, toBrandingAssets } from "./useBranding";

const LIGHT = "/api/branding/asset/logo?v=1";
const DARK = "/api/branding/asset/logo_dark?v=2";

function state(overrides: Partial<BrandingState>): BrandingState {
	return { enabled: true, has_logo: false, has_icon: false, ...overrides };
}

describe("toBrandingAssets logo selection", () => {
	const both = state({ has_logo: true, logo_url: LIGHT, has_logo_dark: true, logo_dark_url: DARK });

	it("uses each theme's own logo when both are uploaded", () => {
		expect(toBrandingAssets(both, false).logoSrc).toContain("/branding/asset/logo?v=1");
		expect(toBrandingAssets(both, true).logoSrc).toContain("/branding/asset/logo_dark?v=2");
	});

	it("uses the light logo in dark mode when no dark logo is uploaded", () => {
		const lightOnly = state({ has_logo: true, logo_url: LIGHT });
		expect(toBrandingAssets(lightOnly, true).logoSrc).toContain("/branding/asset/logo?v=1");
	});

	it("uses the dark logo in light mode when only a dark logo is uploaded", () => {
		const darkOnly = state({ has_logo_dark: true, logo_dark_url: DARK });
		expect(toBrandingAssets(darkOnly, false).logoSrc).toContain("/branding/asset/logo_dark?v=2");
	});

	it("falls back to the bundled logo for each theme with no branding", () => {
		expect(toBrandingAssets(undefined, false).logoSrc).toMatch(/\/bifrost-logo\.webp$/);
		expect(toBrandingAssets(undefined, true).logoSrc).toMatch(/\/bifrost-logo-dark\.webp$/);
	});
});

describe("toBrandingAssets icon selection", () => {
	const ICON = "/api/branding/asset/icon?v=3";
	const ICON_DARK = "/api/branding/asset/icon_dark?v=4";

	it("uses each theme's own icon when both are uploaded", () => {
		const both = state({ has_icon: true, icon_url: ICON, has_icon_dark: true, icon_dark_url: ICON_DARK });
		expect(toBrandingAssets(both, false).iconSrc).toContain("/branding/asset/icon?v=3");
		expect(toBrandingAssets(both, true).iconSrc).toContain("/branding/asset/icon_dark?v=4");
	});

	it("falls back to the other theme's icon", () => {
		expect(toBrandingAssets(state({ has_icon: true, icon_url: ICON }), true).iconSrc).toContain("/branding/asset/icon?v=3");
		expect(toBrandingAssets(state({ has_icon_dark: true, icon_dark_url: ICON_DARK }), false).iconSrc).toContain(
			"/branding/asset/icon_dark?v=4",
		);
	});

	it("falls back to the bundled icon for each theme with no branding", () => {
		expect(toBrandingAssets(undefined, false).iconSrc).toMatch(/\/bifrost-icon\.webp$/);
		expect(toBrandingAssets(undefined, true).iconSrc).toMatch(/\/bifrost-icon-dark\.webp$/);
	});
});

describe("isBrandingState", () => {
	it("accepts a cache entry written before the dark logo existed", () => {
		expect(isBrandingState({ enabled: true, has_logo: true, has_icon: false, logo_url: LIGHT })).toBe(true);
	});

	it("rejects a wrong-typed dark logo field", () => {
		expect(isBrandingState({ enabled: true, has_logo: true, has_icon: false, has_logo_dark: "yes" })).toBe(false);
		expect(isBrandingState({ enabled: true, has_logo: true, has_icon: false, logo_dark_url: 3 })).toBe(false);
		expect(isBrandingState({ enabled: true, has_logo: true, has_icon: false, has_icon_dark: 1 })).toBe(false);
		expect(isBrandingState({ enabled: true, has_logo: true, has_icon: false, icon_dark_url: false })).toBe(false);
	});
});