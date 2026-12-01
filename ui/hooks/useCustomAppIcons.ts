import { useGetAppIconsQuery } from "@/lib/store";
import { useMemo } from "react";

// Maps each custom app label to its uploaded logo as a data URL.
export function useCustomAppIcons(options?: { skip?: boolean }): Record<string, string> {
	const { data } = useGetAppIconsQuery(undefined, { skip: options?.skip });
	return useMemo(() => {
		const icons: Record<string, string> = Object.create(null);
		for (const icon of data?.icons ?? []) {
			icons[icon.app] = `data:${icon.logo_mime};base64,${icon.logo}`;
		}
		return icons;
	}, [data?.icons]);
}