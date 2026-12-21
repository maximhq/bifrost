import { IS_ENTERPRISE } from "@/lib/constants/config";
import { useGetBrandingQuery } from "@/lib/store/apis/brandingApi";
import {
	type BrandingAssets,
	getCachedBrandingAssets,
	isBrandingState,
	readCachedBranding,
	resolveBrandingAssetUrl,
	toBrandingAssets,
	writeCachedBranding,
} from "@/lib/utils/brandingCache";
import { useEffect } from "react";

export { type BrandingAssets, getCachedBrandingAssets, isBrandingState, resolveBrandingAssetUrl, toBrandingAssets };

export function useBranding(isDark: boolean): BrandingAssets {
	// Fires on the login screen too, where no session exists — the endpoint is
	// public precisely so this works pre-auth. Skipped on OSS, where the whole
	// branding surface lives in the enterprise build and the route does not
	// exist: without this every page load would spend a request on a 404 and
	// then fall back to the defaults it already has.
	const { data } = useGetBrandingQuery(undefined, { skip: !IS_ENTERPRISE });

	// The mutations invalidate the Branding tag, so a save or reset refetches and
	// lands here — every cache write funnels through this one effect.
	useEffect(() => {
		if (data) writeCachedBranding(data);
	}, [data]);

	// Safe to read during render: the app is client-rendered (createRoot, not
	// hydrateRoot), so there is no server markup for this to mismatch against.
	const branding = data ?? (IS_ENTERPRISE ? readCachedBranding() : undefined);

	return toBrandingAssets(branding, isDark);
}