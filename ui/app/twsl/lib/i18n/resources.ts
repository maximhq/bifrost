// Injected edition i18n seam. OSS imports ENTERPRISE_NAMESPACES and
// enterpriseResources from @enterprise/lib/i18n/resources; the alias resolves
// here when the twsl folder is present, otherwise to the OSS no-op fallback.
import twslEn from "../../locales/en/twsl.json";

export const ENTERPRISE_NAMESPACES = ["twsl"] as const;

export const enterpriseResources = {
	en: {
		twsl: twslEn,
	},
} as const;