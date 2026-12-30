import { afterEach, describe, expect, it, vi } from "vitest";

const STORAGE_KEY = "bifrost-branding";

function stubBrowser(options: { basePath?: string; storage?: Map<string, string> } = {}) {
	const storage = options.storage ?? new Map<string, string>();
	vi.stubGlobal("window", {
		__BIFROST_BASE_PATH__: options.basePath ?? "",
		location: { hostname: "localhost", protocol: "http:", host: "localhost:8080", origin: "http://localhost:8080" },
	});
	vi.stubGlobal("localStorage", {
		getItem: (key: string) => storage.get(key) ?? null,
		setItem: (key: string, value: string) => storage.set(key, value),
		removeItem: (key: string) => storage.delete(key),
	});
	return storage;
}

async function loadBrandingCache(isEnterprise: boolean) {
	vi.resetModules();
	vi.doMock("@/lib/constants/config", () => ({ IS_ENTERPRISE: isEnterprise }));
	return import("./brandingCache");
}

afterEach(() => {
	vi.doUnmock("@/lib/constants/config");
	vi.unstubAllGlobals();
	vi.resetModules();
});

describe("brandingCache", () => {
	it("returns bundled light and dark defaults with base path when no branding is cached", async () => {
		stubBrowser({ basePath: "/bifrost" });
		const { getCachedBrandingAssets } = await loadBrandingCache(true);

		expect(getCachedBrandingAssets(false)).toEqual({
			logoSrc: "/bifrost/bifrost-logo.webp",
			iconSrc: "/bifrost/bifrost-icon.webp",
			isCustom: false,
			logoAlt: "Bifrost",
		});
		expect(getCachedBrandingAssets(true)).toEqual({
			logoSrc: "/bifrost/bifrost-logo-dark.webp",
			iconSrc: "/bifrost/bifrost-icon-dark.webp",
			isCustom: false,
			logoAlt: "Bifrost",
		});
	});

	it("resolves /api branding URLs against the API base and leaves external URLs intact", async () => {
		stubBrowser({ basePath: "/bifrost" });
		const { resolveBrandingAssetUrl } = await loadBrandingCache(true);

		expect(resolveBrandingAssetUrl("")).toBe("");
		expect(resolveBrandingAssetUrl(undefined)).toBe("");
		expect(resolveBrandingAssetUrl("/api/branding/logo?v=1")).toBe("/bifrost/api/branding/logo?v=1");
		expect(resolveBrandingAssetUrl("https://cdn.example.com/logo.png")).toBe("https://cdn.example.com/logo.png");
	});

	it("uses cached custom assets on enterprise builds and ignores the cache on OSS builds", async () => {
		const cached = JSON.stringify({
			enabled: true,
			has_logo: true,
			has_icon: false,
			logo_url: "/api/branding/logo?v=abc",
			icon_url: null,
			updated_at: "2026-01-01T00:00:00Z",
		});

		stubBrowser({ basePath: "/gw", storage: new Map([[STORAGE_KEY, cached]]) });
		const enterprise = await loadBrandingCache(true);
		expect(enterprise.getCachedBrandingAssets(true)).toEqual({
			logoSrc: "/gw/api/branding/logo?v=abc",
			iconSrc: "/gw/bifrost-icon-dark.webp",
			isCustom: true,
			logoAlt: "",
		});

		stubBrowser({ basePath: "/gw", storage: new Map([[STORAGE_KEY, cached]]) });
		const oss = await loadBrandingCache(false);
		expect(oss.getCachedBrandingAssets(false)).toEqual({
			logoSrc: "/gw/bifrost-logo.webp",
			iconSrc: "/gw/bifrost-icon.webp",
			isCustom: false,
			logoAlt: "Bifrost",
		});
	});

	it("discards malformed or wrong-typed cached entries without throwing", async () => {
		stubBrowser({ storage: new Map([[STORAGE_KEY, "{not-json"]]) });
		const badJson = await loadBrandingCache(true);
		expect(badJson.readCachedBranding()).toBeUndefined();

		stubBrowser({
			storage: new Map([[STORAGE_KEY, JSON.stringify({ enabled: true, has_logo: true, has_icon: false, logo_url: 12345 })]]),
		});
		const badShape = await loadBrandingCache(true);
		expect(badShape.readCachedBranding()).toBeUndefined();
		expect(badShape.getCachedBrandingAssets(false).isCustom).toBe(false);
	});

	it("persists enabled branding and removes the cache entry on reset", async () => {
		const storage = stubBrowser();
		const { readCachedBranding, writeCachedBranding } = await loadBrandingCache(true);

		const state = {
			enabled: true,
			has_logo: true,
			has_icon: true,
			logo_url: "/api/branding/logo?v=1",
			icon_url: "/api/branding/icon?v=1",
		};
		writeCachedBranding(state);
		expect(readCachedBranding()).toEqual(state);
		expect(JSON.parse(storage.get(STORAGE_KEY)!)).toEqual(state);

		writeCachedBranding({ enabled: false, has_logo: false, has_icon: false });
		expect(readCachedBranding()).toBeUndefined();
		expect(storage.has(STORAGE_KEY)).toBe(false);
	});
});