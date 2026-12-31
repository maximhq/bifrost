import FullPageLoader from "@/components/fullPageLoader";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { ProviderSelector } from "@/components/ui/providerSelector";
import { TagInput } from "@/components/ui/tagInput";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import { useDebouncedValue } from "@/hooks/useDebounce";
import { RenderProviderIcon } from "@/lib/constants/icons";
import { ProviderLabels, ProviderName } from "@/lib/constants/logs";
import { parseAsSafeArrayOf, parseAsSafeString } from "@/lib/queryParamsParser";
import { ModelDetails, useGetModelDetailsQuery, useGetProvidersQuery } from "@/lib/store";
import { KnownProvider } from "@/lib/types/config";
import { tagError } from "@/lib/utils/metadataTags";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { ChevronLeft, ChevronRight, Edit, Search } from "lucide-react";
import { useQueryStates } from "nuqs";
import { useEffect, useMemo, useState } from "react";
import AttributeSheet from "./attributeSheet";
import OverriddenPrice from "./overriddenPrice";
import { useTranslation } from "react-i18next";
import { getLocale } from "@/lib/i18n";

// The filter spells "no provider filter" as a sentinel, since the control needs a value to
// show for it. Module level so its identity is stable across renders.
const ALL_PROVIDERS_VALUE = "__all__";

const PAGE_SIZE = 25;

const toTestIdPart = (value: string) =>
	value
		.toLowerCase()
		.replace(/[^a-z0-9]+/g, "-")
		.replace(/^-|-$/g, "");

function TagsCell({ tags }: { tags?: string[] }) {
	if (!tags || tags.length === 0) return <span className="text-muted-foreground text-sm">—</span>;
	const shown = tags.slice(0, 2);
	const rest = tags.slice(2);
	return (
		<div className="flex flex-wrap gap-1">
			{shown.map((tag) => (
				<Badge key={tag} variant="outline" className="max-w-full truncate font-normal">
					{tag}
				</Badge>
			))}
			{rest.length > 0 && (
				<TooltipProvider>
					<Tooltip>
						{/* A button, not the Badge's span, so keyboard users can focus it to open the tooltip. */}
						<TooltipTrigger asChild>
							<button
								type="button"
								className="focus-visible:ring-ring inline-flex rounded-md outline-none focus-visible:ring-2"
								aria-label={`${rest.length} more tags: ${rest.join(", ")}`}
							>
								<Badge variant="outline" className="font-normal">
									+{rest.length}
								</Badge>
							</button>
						</TooltipTrigger>
						<TooltipContent>{rest.join(", ")}</TooltipContent>
					</Tooltip>
				</TooltipProvider>
			)}
		</div>
	);
}

function DescriptionCell({ description }: { description?: string }) {
	if (!description) return <span className="text-muted-foreground text-sm">—</span>;
	const truncated = description.length > 80;
	const text = truncated ? `${description.slice(0, 80)}…` : description;
	if (!truncated) return <span className="block truncate text-sm">{text}</span>;
	return (
		<TooltipProvider>
			<Tooltip>
				<TooltipTrigger asChild>
					<span className="block truncate text-sm">{text}</span>
				</TooltipTrigger>
				<TooltipContent className="max-w-md">{description}</TooltipContent>
			</Tooltip>
		</TooltipProvider>
	);
}

interface AttributesTabProps {
	hasAccess: boolean;
}

export default function AttributesTab({ hasAccess }: AttributesTabProps) {
	const { t } = useTranslation("models");
	const allProvidersOption = useMemo(() => ({ value: ALL_PROVIDERS_VALUE, label: t("modelCatalog.allProvidersLower") }), [t]);
	const hasUpdateAccess = useRbac(RbacResource.ModelProvider, RbacOperation.Update);

	// Search and provider filter live in the URL so they survive a refresh and
	// can be shared as a link. Replace rather than push so typing doesn't fill
	// browser history with one entry per keystroke.
	const [urlState, setUrlState] = useQueryStates(
		{
			search: parseAsSafeString.withDefault(""),
			provider: parseAsSafeString.withDefault(""),
			tags: parseAsSafeArrayOf.withDefault([]),
		},
		{ history: "replace" },
	);
	const { search, provider: providerFilter, tags: tagFilterInput } = urlState;
	// A tag the server would refuse is left out of the query rather than failing the whole listing.
	const tagFilter = useMemo(() => tagFilterInput.filter((tag) => !tagError(tag)), [tagFilterInput]);
	const tagFilterKey = tagFilter.join(",");
	// Said out loud under the filter, so a chip that is not part of the query never looks like it is.
	const tagFilterError = useMemo(() => tagFilterInput.map((tag) => tagError(tag)).find(Boolean), [tagFilterInput]);

	const [offset, setOffset] = useState(0);
	const [editing, setEditing] = useState<ModelDetails | null>(null);

	// Only the query is debounced — the input itself stays URL-driven so it
	// echoes keystrokes immediately.
	const debouncedSearch = useDebouncedValue(search, 300);

	// Reset to first page when filters change
	useEffect(() => {
		setOffset(0);
	}, [debouncedSearch, providerFilter, tagFilterKey]);

	const { data: providersData } = useGetProvidersQuery(undefined, { skip: !hasAccess });
	const { data, isLoading, error, refetch } = useGetModelDetailsQuery(
		{
			query: debouncedSearch || undefined,
			provider: providerFilter || undefined,
			limit: PAGE_SIZE,
			offset,
			unfiltered: true,
			tags: tagFilter.length > 0 ? tagFilter : undefined,
		},
		{ skip: !hasAccess },
	);

	const models = data?.models ?? [];
	const totalCount = data?.total ?? 0;
	const overridesById = useMemo(() => data?.pricing_overrides ?? {}, [data?.pricing_overrides]);

	// Snap offset back when total shrinks past current page
	useEffect(() => {
		if (offset < totalCount) return;
		setOffset(totalCount === 0 ? 0 : Math.floor((totalCount - 1) / PAGE_SIZE) * PAGE_SIZE);
	}, [totalCount, offset]);

	// Clear the provider filter if the selected provider is no longer in the list
	useEffect(() => {
		if (!providerFilter || !providersData) return;
		if (!providersData.some((p) => p.name === providerFilter)) {
			setUrlState({ provider: null });
		}
	}, [providersData, providerFilter, setUrlState]);

	if (isLoading && !data) return <FullPageLoader />;

	if (error) {
		return (
			<div className="flex h-full flex-col items-center justify-center gap-4 text-center">
				<p className="text-muted-foreground text-sm">{t("modelCatalog.failedLoadModels")}</p>
				<button type="button" onClick={refetch} className="text-sm underline" data-testid="model-catalog-retry-button">
					{t("modelCatalog.retry")}
				</button>
			</div>
		);
	}

	return (
		<>
			{editing && <AttributeSheet model={editing} overrides={overridesById} onClose={() => setEditing(null)} />}

			<div className="flex min-h-0 w-full grow flex-col overflow-hidden">
				<div className="mb-4 flex shrink-0 flex-wrap items-center justify-between gap-2">
					<div>
						<h2 className="text-lg font-semibold">{t("modelCatalog.models")}</h2>
						<p className="text-muted-foreground text-sm">{t("modelCatalog.modelsSubtitle")}</p>
					</div>
				</div>

				<div className="mb-4 flex shrink-0 flex-wrap items-center gap-3">
					<div className="relative w-full max-w-sm flex-1 basis-full sm:basis-auto">
						<Search className="text-muted-foreground absolute top-1/2 left-3 h-4 w-4 -translate-y-1/2" />
						<Input
							aria-label={t("modelCatalog.searchAria")}
							placeholder={t("modelCatalog.searchByModelName")}
							value={search}
							onChange={(e) => setUrlState({ search: e.target.value || null })}
							className="pl-9"
							data-testid="model-catalog-search-input"
						/>
					</div>
					<ProviderSelector
						data-testid="model-catalog-provider-filter"
						className="w-full sm:w-[200px]"
						allOption={allProvidersOption}
						value={providerFilter || ALL_PROVIDERS_VALUE}
						onChange={(v: string) => setUrlState({ provider: v === ALL_PROVIDERS_VALUE ? null : v })}
					/>
					<div className="flex w-full flex-col gap-1 sm:w-[260px]">
						<TagInput
							aria-label="Filter by tags"
							placeholder="Filter by tags..."
							className="w-full"
							value={tagFilterInput}
							onValueChange={(values) => setUrlState({ tags: values.length > 0 ? values : null })}
							data-testid="model-catalog-tags-filter"
							aria-invalid={tagFilterError ? true : undefined}
						/>
						{tagFilterError && (
							<p className="text-destructive text-xs" role="alert" data-testid="model-catalog-tags-filter-error">
								{tagFilterError}. It is left out of the filter.
							</p>
						)}
					</div>
				</div>

				<div className="mb-2 min-h-0 grow overflow-hidden rounded-sm border" data-testid="model-catalog-attributes-table">
					<Table containerClassName="h-full overflow-y-auto overflow-x-auto" className="table-fixed">
						<TableHeader className="bg-muted sticky top-0 z-20">
							<TableRow className="hover:bg-transparent">
								<TableHead className="w-[116px] font-medium">{t("modelCatalog.provider")}</TableHead>
								<TableHead className="font-medium">{t("modelCatalog.model")}</TableHead>
								<TableHead className="w-[150px] font-medium">Tags</TableHead>
								<TableHead className="w-[104px] px-2 text-right font-medium">{t("modelCatalog.colInput")}</TableHead>
								<TableHead className="w-[104px] px-2 text-right font-medium">{t("modelCatalog.colOutput")}</TableHead>
								<TableHead className="w-[112px] px-2 text-right font-medium">{t("modelCatalog.colCacheWrite")}</TableHead>
								<TableHead className="w-[108px] px-2 text-right font-medium">{t("modelCatalog.colCacheRead")}</TableHead>
								<TableHead className="font-medium">{t("modelCatalog.colDescription")}</TableHead>
								<TableHead className="w-[68px] font-medium">{t("modelCatalog.colOther")}</TableHead>
								<TableHead className="w-[80px] px-1"></TableHead>
							</TableRow>
						</TableHeader>
						<TableBody>
							{models.length === 0 ? (
								<TableRow>
									<TableCell colSpan={10} className="h-24 text-center">
										<span className="text-muted-foreground text-sm">
											{!debouncedSearch && !providerFilter && tagFilter.length === 0 ? t("modelCatalog.noModelsLoaded") : t("modelCatalog.noMatchingModels")}
										</span>
									</TableCell>
								</TableRow>
							) : (
								models.map((m) => {
									const attrs = m.additional_attributes ?? {};
									const extraKeys = Object.keys(attrs).filter((k) => k !== "description");
									const testKey = `${toTestIdPart(m.name)}-${toTestIdPart(m.provider)}`;
									const overrideName = m.applied_override_id ? overridesById[m.applied_override_id]?.name : undefined;
									const overrideCount = m.pricing_override_ids?.length ?? 0;
									return (
										<TableRow key={`${m.provider}|${m.name}`} data-testid={`model-catalog-row-${testKey}`}>
											<TableCell className="py-3">
												<div className="flex min-w-0 items-center gap-2">
													<RenderProviderIcon provider={m.provider as KnownProvider} size="sm" className="h-4 w-4" />
													<span className="truncate text-sm">{ProviderLabels[m.provider as ProviderName] || m.provider}</span>
												</div>
											</TableCell>
											<TableCell className="truncate py-3 font-mono text-sm" title={m.name}>
												{m.name}
											</TableCell>
											<TableCell className="py-3" data-testid={`model-catalog-tags-${testKey}`}>
												<TagsCell tags={m.tags} />
											</TableCell>
											<TableCell className="px-2 py-3 text-right font-mono text-sm">
												<OverriddenPrice
													variant="compact"
													base={m.input_cost_per_token}
													override={m.overridden_pricing?.input_cost_per_token}
													overrideName={overrideName}
												/>
											</TableCell>
											<TableCell className="px-2 py-3 text-right font-mono text-sm">
												<OverriddenPrice
													variant="compact"
													base={m.output_cost_per_token}
													override={m.overridden_pricing?.output_cost_per_token}
													overrideName={overrideName}
												/>
											</TableCell>
											<TableCell className="px-2 py-3 text-right font-mono text-sm">
												<OverriddenPrice
													variant="compact"
													base={m.cache_creation_input_token_cost}
													override={m.overridden_pricing?.cache_creation_input_token_cost}
													overrideName={overrideName}
												/>
											</TableCell>
											<TableCell className="px-2 py-3 text-right font-mono text-sm">
												<OverriddenPrice
													variant="compact"
													base={m.cache_read_input_token_cost}
													override={m.overridden_pricing?.cache_read_input_token_cost}
													overrideName={overrideName}
												/>
											</TableCell>
											<TableCell className="py-3">
												<DescriptionCell description={attrs.description} />
											</TableCell>
											<TableCell className="py-3">
												{extraKeys.length === 0 && !overrideCount ? (
													<span className="text-muted-foreground text-sm">—</span>
												) : (
													<div className="flex flex-wrap gap-1 pr-4">
														{extraKeys.length > 0 && (
															<Badge variant="secondary">{t("modelCatalog.attribute", { count: extraKeys.length })}</Badge>
														)}
														{overrideCount > 0 && (
															<Badge variant="outline" data-testid={`model-catalog-override-badge-${testKey}`}>
																{t("modelCatalog.override", { count: overrideCount })}
															</Badge>
														)}
													</div>
												)}
											</TableCell>
											<TableCell className="px-1 py-3">
												<Button
													variant="ghost"
													size="icon"
													className="ml-6 h-7 w-7"
													disabled={!hasUpdateAccess}
													onClick={() => setEditing(m)}
													aria-label={t("modelCatalog.editAttributesFor", { name: m.name })}
													data-testid={`model-catalog-edit-${testKey}`}
												>
													<Edit className="h-4 w-4" />
												</Button>
											</TableCell>
										</TableRow>
									);
								})
							)}
						</TableBody>
					</Table>
				</div>

				{totalCount > 0 && (
					<div className="flex shrink-0 items-center justify-between text-xs" data-testid="model-catalog-pagination">
						<div className="text-muted-foreground">
							{t("modelCatalog.rangeOfEntries", {
								from: (offset + 1).toLocaleString(getLocale()),
								to: Math.min(offset + PAGE_SIZE, totalCount).toLocaleString(getLocale()),
								total: totalCount.toLocaleString(getLocale()),
							})}
						</div>
						<div className="flex items-center gap-2">
							<Button
								variant="ghost"
								size="sm"
								onClick={() => setOffset(Math.max(0, offset - PAGE_SIZE))}
								disabled={offset === 0}
								data-testid="model-catalog-pagination-prev-btn"
								aria-label={t("modelCatalog.previousPage")}
							>
								<ChevronLeft className="size-3" />
							</Button>
							<div className="flex items-center gap-1">
								<span>{t("modelCatalog.page")}</span>
								<span>{Math.floor(offset / PAGE_SIZE) + 1}</span>
								<span>{t("modelCatalog.pageOf", { total: Math.ceil(totalCount / PAGE_SIZE) })}</span>
							</div>
							<Button
								variant="ghost"
								size="sm"
								onClick={() => setOffset(offset + PAGE_SIZE)}
								disabled={offset + PAGE_SIZE >= totalCount}
								data-testid="model-catalog-pagination-next-btn"
								aria-label={t("modelCatalog.nextPage")}
							>
								<ChevronRight className="size-3" />
							</Button>
						</div>
					</div>
				)}
			</div>
		</>
	);
}