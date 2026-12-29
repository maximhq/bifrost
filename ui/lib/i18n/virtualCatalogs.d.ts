declare module "virtual:i18n-catalog-loaders" {
	export const catalogChunkLoaders: Record<string, () => Promise<Record<string, unknown>>>;
}