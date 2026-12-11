import { useTranslation } from "react-i18next";
import { EntityRecordsFilter } from "@/components/filters/entityRecordsFilter";
import { FilterSidebarTrigger } from "@/components/filters/filterSidebarTrigger";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Input } from "@/components/ui/input";
import { ScrollArea } from "@/components/ui/scrollArea";
import { Skeleton } from "@/components/ui/skeleton";
import { TruncatedLabel } from "@/components/ui/truncatedLabel";
import { useIsMobile } from "@/hooks/use-mobile";
import { getRequestTypeLabel, getRoutingEngineLabel, RequestTypes, Statuses, UNASSIGNED_FILTER_ID } from "@/lib/constants/logs";
import {
	getMetadataFilterGroups,
	listedOptions,
	type LabelledMetadataFilterGroup,
	type RecordedMetadataValues,
} from "@/lib/registries/logs";
import { useGetAgentsQuery, useGetAvailableFilterDataQuery, useGetProvidersQuery } from "@/lib/store";
import {
	COMPLEXITY_MECHANISM_LABELS,
	COMPLEXITY_MECHANISM_VALUES,
	COMPLEXITY_TIER_VALUES,
	LEGACY_COMPLEXITY_TIER_VALUES,
} from "@/lib/types/complexityRouter";
import { useGetModelRoutersQuery } from "@/lib/store/apis/governanceApi";
import type { LogFilters } from "@/lib/types/logs";
import { cn } from "@/lib/utils";
import { metadataFilterValueCount, normalizeMetadataFilters, toggleMetadataFilterValue } from "@/lib/utils/metadataFilters";
import { getRangeForPeriod } from "@/lib/utils/timeRange";
import "@enterprise/lib/registrations/logs";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { ChevronDown, LoaderCircle, PanelLeftClose, Plus, RotateCcw, Search } from "lucide-react";
import { Ref, useCallback, useEffect, useMemo, useRef, useState } from "react";

const COLLAPSE_STORAGE_KEY = "logs-filter-sidebar-collapsed";

// ---------------------------------------------------------------------------
// LogsSidebar – orchestrator
// ---------------------------------------------------------------------------

interface LogsSidebarProps {
	filters: LogFilters;
	onFiltersChange: (filters: LogFilters) => void;
}

export function LogsFilterSidebar({ filters, onFiltersChange }: LogsSidebarProps) {
	const { t } = useTranslation("observability");
	const isMobile = useIsMobile();
	const [collapsed, setCollapsed] = useState(false);

	// Load persisted collapsed state on mount
	useEffect(() => {
		if (typeof window === "undefined") return;
		if (isMobile) {
			setCollapsed(true);
			return;
		}
		const stored = window.localStorage.getItem(COLLAPSE_STORAGE_KEY);
		setCollapsed(stored === "true");
	}, [isMobile]);

	const toggleCollapsed = useCallback(() => {
		setCollapsed((prev) => {
			const next = !prev;
			if (typeof window !== "undefined") {
				window.localStorage.setItem(COLLAPSE_STORAGE_KEY, String(next));
			}
			return next;
		});
	}, []);

	const activeFilterCount = useMemo(() => {
		const excludedKeys = ["start_time", "end_time", "content_search", "request_id", "metadata_filters", "period", "polling"];
		let count = Object.entries(filters).reduce((c, [key, value]) => {
			if (excludedKeys.includes(key)) return c;
			if (Array.isArray(value)) return c + value.length;
			return c + (value ? 1 : 0);
		}, 0);
		return count + metadataFilterValueCount(filters.metadata_filters);
	}, [filters]);

	const handleReset = useCallback(() => {
		onFiltersChange({
			start_time: filters.start_time,
			end_time: filters.end_time,
		});
	}, [filters.start_time, filters.end_time, onFiltersChange]);

	// Collapsed: thin rail with vertical "Filters" label — whole rail is clickable to expand
	if (collapsed) {
		return <FilterSidebarTrigger activeFilterCount={activeFilterCount} onClick={toggleCollapsed} />;
	}

	return (
		<div className="bg-card fixed inset-y-2 left-2 z-40 flex h-auto w-[calc(100vw-1rem)] max-w-72 shrink-0 flex-col rounded-md border shadow-xl md:static md:h-full md:w-64 md:max-w-none md:rounded-md md:shadow-none">
			{/* Header */}
			<div className="flex h-11 items-center justify-between border-b pr-2 pl-5">
				<span className="text-sm font-semibold">{t("filters.filters")}</span>
				<div className="flex items-center gap-1">
					{activeFilterCount > 0 && (
						<Button variant="outline" size="sm" className="text-muted-foreground h-7 px-2 text-xs" onClick={handleReset}>
							<RotateCcw className="size-3" />
							{t("connectors.reset")}
						</Button>
					)}
					<Button
						variant="ghost"
						size="icon"
						className="size-7"
						onClick={toggleCollapsed}
						title={t("filters.hideFilters")}
						aria-label={t("filters.hideFilters")}
					>
						<PanelLeftClose className="size-4" />
					</Button>
				</div>
			</div>

			{/* Scrollable filter sections */}
			<ScrollArea className="flex flex-1 overflow-y-auto p-2 pb-0" viewportClassName="no-table">
				<div className="flex grow flex-col gap-1">
					{/* First 2 open by default */}
					<StatusFilter filters={filters} onFiltersChange={onFiltersChange} defaultOpen />
					<ModelsFilter filters={filters} onFiltersChange={onFiltersChange} />
					{/* Rest closed unless they have active filters */}
					<SelectedKeysFilter filters={filters} onFiltersChange={onFiltersChange} />
					<VirtualKeysFilter filters={filters} onFiltersChange={onFiltersChange} />
					<ProvidersFilter filters={filters} onFiltersChange={onFiltersChange} />
					<AppFilter filters={filters} onFiltersChange={onFiltersChange} />
					<TypeFilter filters={filters} onFiltersChange={onFiltersChange} />
					<AliasesFilter filters={filters} onFiltersChange={onFiltersChange} />
					<RoutingEnginesFilter filters={filters} onFiltersChange={onFiltersChange} />
					<RoutingRulesFilter filters={filters} onFiltersChange={onFiltersChange} />
					<ModelRouterFilter filters={filters} onFiltersChange={onFiltersChange} />
					{getMetadataFilterGroups().map((group) => (
						<LabelledMetadataFilter key={group.title} group={group} filters={filters} onFiltersChange={onFiltersChange} />
					))}
					<ComplexityTierFilter filters={filters} onFiltersChange={onFiltersChange} />
					<ComplexityMechanismFilter filters={filters} onFiltersChange={onFiltersChange} />
					<AgentFilter filters={filters} onFiltersChange={onFiltersChange} />
					<RequestSessionFilter filters={filters} onFiltersChange={onFiltersChange} />
					<AgentCorrelationFilter filters={filters} onFiltersChange={onFiltersChange} />
					<LocalCachingFilter filters={filters} onFiltersChange={onFiltersChange} />
					<UserFilter filters={filters} onFiltersChange={onFiltersChange} />
					<TeamFilter filters={filters} onFiltersChange={onFiltersChange} />
					<CustomerFilter filters={filters} onFiltersChange={onFiltersChange} />
					<BusinessUnitFilter filters={filters} onFiltersChange={onFiltersChange} />
					<EntityRecordsFilter filters={filters} onFiltersChange={onFiltersChange} testIdPrefix="logs-entity-filter" />
					<ProjectFilter filters={filters} onFiltersChange={onFiltersChange} />
					<TopicFilter filters={filters} onFiltersChange={onFiltersChange} />
					<SessionFilter filters={filters} onFiltersChange={onFiltersChange} />
					<CostFilter filters={filters} onFiltersChange={onFiltersChange} />
					<SafetyClassificationFilter filters={filters} onFiltersChange={onFiltersChange} />
					<StopReasonFilter filters={filters} onFiltersChange={onFiltersChange} />
					<ToolCallsFilter filters={filters} onFiltersChange={onFiltersChange} />
					<MetadataFilters filters={filters} onFiltersChange={onFiltersChange} />
				</div>
			</ScrollArea>
		</div>
	);
}

// ---------------------------------------------------------------------------
// Shared helpers & primitives
// ---------------------------------------------------------------------------

function groupByName(items: { name: string; id: string }[]) {
	const map = new Map<string, string[]>();
	for (const item of items) {
		const ids = map.get(item.name) || [];
		ids.push(item.id);
		map.set(item.name, ids);
	}
	return map;
}

/**
 * Adds the Unassigned option to a name-keyed dimension's options. Its key is the filter id
 * itself, which resolves to itself, so it never merges with an entity named "unassigned".
 */
function withUnassigned(nameToIds: Map<string, string[]>, names: string[], label: string) {
	const resolved = new Map(nameToIds);
	resolved.set(UNASSIGNED_FILTER_ID, [UNASSIGNED_FILTER_ID]);
	const items = [
		{ key: UNASSIGNED_FILTER_ID, label },
		...names.filter((name) => name !== UNASSIGNED_FILTER_ID).map((name) => ({ key: name, label: name })),
	];
	return { resolved, items };
}

function dedup(items: { name: string }[]) {
	return [...new Map(items.map((i) => [i.name, i])).values()].map((i) => i.name);
}

/** Shared props every individual filter component receives. */
interface FilterComponentProps {
	filters: LogFilters;
	onFiltersChange: (filters: LogFilters) => void;
	defaultOpen?: boolean;
}

// ---------------------------------------------------------------------------
// FilterSection – collapsible wrapper
// ---------------------------------------------------------------------------

function FilterSectionSkeleton({ rows = 3 }: { rows?: number }) {
	return (
		<>
			{Array.from({ length: rows }).map((_, i) => (
				<div key={i} className="flex items-center gap-2.5 px-3 py-2">
					<Skeleton className="size-4 shrink-0 rounded-[4px]" />
					<Skeleton className="h-3.5 w-full rounded" />
				</div>
			))}
		</>
	);
}

function FilterSection({
	title,
	children,
	defaultOpen = false,
	loading = false,
	onOpenChange,
	testId,
}: {
	title: string;
	children: React.ReactNode;
	defaultOpen?: boolean;
	loading?: boolean;
	onOpenChange?: (open: boolean) => void;
	testId?: string;
}) {
	const [open, setOpen] = useState(defaultOpen);

	useEffect(() => {
		if (defaultOpen) setOpen(true);
	}, [defaultOpen]);

	const handleOpenChange = (next: boolean) => {
		setOpen(next);
		onOpenChange?.(next);
	};

	return (
		<Collapsible open={open} onOpenChange={handleOpenChange} className="last:pb-2">
			<CollapsibleTrigger
				className="flex h-8 w-full cursor-pointer items-center gap-1.5 px-2 py-2 text-sm font-medium hover:opacity-80"
				data-testid={testId}
			>
				<ChevronDown className={cn("size-3.5 transition-transform", open ? "rotate-0" : "-rotate-90")} />
				<span>{title}</span>
			</CollapsibleTrigger>
			<CollapsibleContent className="pt-1">
				<div className="divide-border divide-y overflow-hidden rounded-sm border">{loading ? <FilterSectionSkeleton /> : children}</div>
			</CollapsibleContent>
		</Collapsible>
	);
}

// ---------------------------------------------------------------------------
// CheckboxFilterItem – single checkbox row
// ---------------------------------------------------------------------------

function CheckboxFilterItem({
	label,
	checked,
	onCheckedChange,
	labelClassName,
	testId,
}: {
	label: string;
	checked: boolean;
	onCheckedChange: (checked: boolean) => void;
	labelClassName?: string;
	testId?: string;
}) {
	return (
		<label className="hover:bg-muted/50 flex cursor-pointer items-center gap-2.5 px-3 py-2 text-sm" data-testid={testId}>
			<Checkbox checked={checked} onCheckedChange={onCheckedChange} />
			<TruncatedLabel className={labelClassName}>{label}</TruncatedLabel>
		</label>
	);
}

// ---------------------------------------------------------------------------
// SearchableCheckboxList – list of checkbox rows with a search input.
// Caller passes `inputRef` to control focus (see `useAutoFocusOnOpen`).
// ---------------------------------------------------------------------------

function useAutoFocusOnOpen(isOpen: boolean) {
	const ref = useRef<HTMLInputElement>(null);
	useEffect(() => {
		if (isOpen) ref.current?.focus({ preventScroll: true });
	}, [isOpen]);
	return ref;
}

function SearchableCheckboxList({
	items,
	isSelected,
	onToggle,
	placeholder,
	inputRef,
	testIdPrefix,
	normalizeTestIdKey = false,
	allowCustom = false,
	onSearch,
	fetching,
}: {
	items: { key: string; label: string }[];
	isSelected: (key: string) => boolean;
	onToggle: (key: string) => void;
	placeholder?: string;
	inputRef?: Ref<HTMLInputElement>;
	testIdPrefix?: string;
	// When true, item keys are slugified before composing the per-row data-testid
	// (e.g. "Claude Desktop" -> "claude-desktop"). Use for free-form keys like app
	// names so E2E selectors stay space/case-stable; leave off for already-safe keys.
	normalizeTestIdKey?: boolean;
	allowCustom?: boolean;
	onSearch?: (query: string) => void;
	fetching?: boolean;
}) {
	const { t } = useTranslation("observability");
	const [query, setQuery] = useState("");
	const normalized = query.trim().toLowerCase();
	const filtered = normalized ? items.filter((item) => item.label.toLowerCase().includes(normalized)) : items;
	const trimmed = query.trim();
	const hasExactMatch = trimmed !== "" && items.some((item) => item.label.toLowerCase() === trimmed.toLowerCase());
	const showAddCustom = allowCustom && trimmed !== "" && !hasExactMatch;

	useEffect(() => {
		if (!onSearch) return;
		const timer = setTimeout(() => {
			onSearch(query.trim());
		}, 300);
		return () => clearTimeout(timer);
	}, [query, onSearch]);

	const commitCustom = () => {
		if (!showAddCustom) return;
		onToggle(trimmed);
		setQuery("");
	};

	return (
		<>
			<div className="relative border-b">
				{fetching ? (
					<LoaderCircle className="text-muted-foreground pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 animate-spin" />
				) : (
					<Search className="text-muted-foreground pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2" />
				)}
				<Input
					ref={inputRef}
					value={query}
					onChange={(e) => setQuery(e.target.value)}
					onKeyDown={(e) => {
						if (e.key === "Enter") {
							e.preventDefault();
							commitCustom();
						}
					}}
					placeholder={placeholder ?? t("filters.search")}
					className="h-8 border-0 pl-8 text-xs"
					data-testid={testIdPrefix ? `${testIdPrefix}-search` : undefined}
				/>
			</div>
			{filtered.map((item) => (
				<CheckboxFilterItem
					key={item.key}
					label={item.label}
					checked={isSelected(item.key)}
					onCheckedChange={() => onToggle(item.key)}
					testId={
						testIdPrefix
							? `${testIdPrefix}-checkbox-${
									normalizeTestIdKey
										? item.key
												.toLowerCase()
												.replace(/[^a-z0-9]+/g, "-")
												.replace(/^-+|-+$/g, "")
										: item.key
								}`
							: undefined
					}
				/>
			))}
			{filtered.length === 0 && !showAddCustom && (
				<div className="text-muted-foreground flex h-9 items-center px-3 text-xs">{t("filters.noResults")}</div>
			)}
			{showAddCustom && (
				<button
					type="button"
					onClick={commitCustom}
					className="hover:bg-muted/50 flex w-full cursor-pointer items-center gap-2.5 px-3 py-2 text-left text-sm"
					data-testid={testIdPrefix ? `${testIdPrefix}-add-custom` : undefined}
				>
					<Plus className="text-muted-foreground size-3.5 shrink-0" />
					<span className="truncate">{t("filters.useValue", { value: trimmed })}</span>
				</button>
			)}
		</>
	);
}

// ---------------------------------------------------------------------------
// StatusFilter
// ---------------------------------------------------------------------------

function StatusFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.status || []).length > 0;
	return (
		<FilterSection title={t("filters.status")} defaultOpen={defaultOpen || hasActive} testId="status-filter-toggle">
			{Statuses.map((status) => (
				<CheckboxFilterItem
					key={status}
					labelClassName="capitalize"
					label={t(`logs.statuses.${status}`, { defaultValue: status })}
					checked={(filters.status || []).includes(status)}
					onCheckedChange={() => {
						const current = filters.status || [];
						const next = current.includes(status) ? current.filter((s) => s !== status) : [...current, status];
						onFiltersChange({ ...filters, status: next });
					}}
					testId={`status-filter-checkbox-${status}`}
				/>
			))}
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// StopReasonFilter – fetches available stop reasons internally
// ---------------------------------------------------------------------------

function StopReasonFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.stop_reasons || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["stop_reasons"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableStopReasons = filterData?.stop_reasons || [];
	const items = useMemo(() => {
		const seen = new Set(availableStopReasons);
		const extras = (filters.stop_reasons || []).filter((r) => !seen.has(r));
		return [...availableStopReasons, ...extras].map((r) => ({ key: r, label: r }));
	}, [availableStopReasons, filters.stop_reasons]);

	if (!isUninitialized && !isLoading && availableStopReasons.length === 0 && !hasActive && !opened) return null;

	return (
		<FilterSection
			title={t("logs.detail.stopReason")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="stop-reason-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchOrAddAStopReason")}
				items={items}
				allowCustom
				isSelected={(reason) => (filters.stop_reasons || []).includes(reason)}
				onToggle={(reason) => {
					const current = filters.stop_reasons || [];
					const next = current.includes(reason) ? current.filter((r) => r !== reason) : [...current, reason];
					onFiltersChange({ ...filters, stop_reasons: next });
				}}
				onSearch={setSearchQuery}
				fetching={isFetching}
				testIdPrefix="stop-reason-filter"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// ToolCallsFilter
// ---------------------------------------------------------------------------

function ToolCallsFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.tool_call_names || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["tool_call_names"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableToolCallNames = filterData?.tool_call_names || [];
	const items = useMemo(() => {
		const seen = new Set(availableToolCallNames);
		const extras = (filters.tool_call_names || []).filter((n) => !seen.has(n));
		return [...availableToolCallNames, ...extras].map((n) => ({ key: n, label: n }));
	}, [availableToolCallNames, filters.tool_call_names]);

	if (!isUninitialized && !isLoading && availableToolCallNames.length === 0 && !hasActive && !opened) return null;

	return (
		<FilterSection
			title={t("filters.toolCalls")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="tool-calls-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchOrAddAFunctionName")}
				items={items}
				allowCustom
				isSelected={(name) => (filters.tool_call_names || []).includes(name)}
				onToggle={(name) => {
					const current = filters.tool_call_names || [];
					const next = current.includes(name) ? current.filter((n) => n !== name) : [...current, name];
					onFiltersChange({ ...filters, tool_call_names: next });
				}}
				onSearch={setSearchQuery}
				fetching={isFetching}
				testIdPrefix="tool-calls-filter"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// AppFilter
// ---------------------------------------------------------------------------

function AppFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.apps || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const {
		data: filterData,
		isUninitialized,
		isLoading,
	} = useGetAvailableFilterDataQuery({ dimensions: ["apps"] }, { skip: !opened && !hasActive });
	const availableApps = useMemo(() => (filterData?.apps as string[] | undefined) || [], [filterData]);
	const items = useMemo(
		() => [...new Set([...availableApps, ...(filters.apps || [])])].sort().map((name) => ({ key: name, label: name })),
		[availableApps, filters.apps],
	);
	if (!isUninitialized && !isLoading && availableApps.length === 0 && !hasActive && !opened) return null;

	const selectedSet = new Set(filters.apps || []);

	return (
		<FilterSection
			title={t("labels.app")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="app-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchApps")}
				items={items}
				isSelected={(appName) => selectedSet.has(appName)}
				onToggle={(appName) => {
					const current = filters.apps || [];
					const next = current.includes(appName) ? current.filter((app) => app !== appName) : [...current, appName];
					onFiltersChange({ ...filters, apps: next.length > 0 ? next : undefined });
				}}
				testIdPrefix="app-filter"
				normalizeTestIdKey
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// ProvidersFilter – fetches providers internally
// ---------------------------------------------------------------------------

function ProvidersFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.providers || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const { data: providersData, isUninitialized, isLoading } = useGetProvidersQuery(undefined, { skip: !opened && !hasActive });
	const availableProviders = providersData || [];

	// Hide only if data was fetched (not loading) and came back empty, and the user hasn't opened the section
	if (!isUninitialized && !isLoading && availableProviders.length === 0 && !hasActive && !opened) return null;

	return (
		<FilterSection
			title={t("labels.providers")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="providers-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchProviders")}
				items={availableProviders.map((p) => ({ key: p.name, label: p.name }))}
				isSelected={(name) => (filters.providers || []).includes(name)}
				onToggle={(name) => {
					const current = filters.providers || [];
					const next = current.includes(name) ? current.filter((p) => p !== name) : [...current, name];
					onFiltersChange({ ...filters, providers: next });
				}}
				testIdPrefix="providers-filter"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// TypeFilter
// ---------------------------------------------------------------------------

function TypeFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.objects || []).length > 0;
	return (
		<FilterSection title={t("labels.type")} defaultOpen={defaultOpen || hasActive} testId="type-filter-toggle">
			{RequestTypes.map((type) => {
				const label = getRequestTypeLabel(type, t);
				return (
					<CheckboxFilterItem
						key={type}
						label={label}
						checked={(filters.objects || []).includes(type)}
						onCheckedChange={() => {
							const current = filters.objects || [];
							const next = current.includes(type) ? current.filter((t) => t !== type) : [...current, type];
							onFiltersChange({ ...filters, objects: next });
						}}
						testId={`type-filter-checkbox-${type}`}
					/>
				);
			})}
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// ModelsFilter – fetches available models internally
// ---------------------------------------------------------------------------

function ModelsFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.models || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["models"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableModels = filterData?.models || [];
	const items = useMemo(() => {
		const seen = new Set(availableModels);
		const extras = (filters.models || []).filter((m) => !seen.has(m));
		return [...availableModels, ...extras].map((m) => ({ key: m, label: m }));
	}, [availableModels, filters.models]);

	if (!isUninitialized && !isLoading && availableModels.length === 0 && !hasActive && !opened) return null;

	return (
		<FilterSection
			title={t("filters.models")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="models-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchOrAddAModel")}
				items={items}
				allowCustom
				isSelected={(model) => (filters.models || []).includes(model)}
				onToggle={(model) => {
					const current = filters.models || [];
					const next = current.includes(model) ? current.filter((m) => m !== model) : [...current, model];
					onFiltersChange({ ...filters, models: next });
				}}
				onSearch={setSearchQuery}
				fetching={isFetching}
				testIdPrefix="models-filter"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// AliasesFilter – fetches available aliases internally
// ---------------------------------------------------------------------------

function AliasesFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.aliases || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["aliases"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableAliases = filterData?.aliases || [];
	const items = useMemo(() => {
		const seen = new Set(availableAliases);
		const extras = (filters.aliases || []).filter((a) => !seen.has(a));
		return [...availableAliases, ...extras].map((a) => ({ key: a, label: a }));
	}, [availableAliases, filters.aliases]);

	if (!isUninitialized && !isLoading && availableAliases.length === 0 && !hasActive && !opened) return null;

	return (
		<FilterSection
			title={t("filters.aliases")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="aliases-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchOrAddAnAlias")}
				items={items}
				allowCustom
				isSelected={(alias) => (filters.aliases || []).includes(alias)}
				onToggle={(alias) => {
					const current = filters.aliases || [];
					const next = current.includes(alias) ? current.filter((a) => a !== alias) : [...current, alias];
					onFiltersChange({ ...filters, aliases: next });
				}}
				onSearch={setSearchQuery}
				fetching={isFetching}
				testIdPrefix="aliases-filter"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// SelectedKeysFilter – fetches keys, resolves name→IDs for deduplication
// ---------------------------------------------------------------------------

function SelectedKeysFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.selected_key_ids || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["selected_keys"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableSelectedKeys = filterData?.selected_keys || [];
	const nameToIds = useMemo(() => groupByName(availableSelectedKeys), [availableSelectedKeys]);

	if (!isUninitialized && !isLoading && availableSelectedKeys.length === 0 && !hasActive && !opened) return null;

	const toggle = (name: string) => {
		const resolvedIds = nameToIds.get(name) || [name];
		const current = filters.selected_key_ids || [];
		const allSelected = resolvedIds.every((id) => current.includes(id));
		const next = allSelected
			? current.filter((v) => !resolvedIds.includes(v))
			: [...current, ...resolvedIds.filter((id) => !current.includes(id))];
		onFiltersChange({ ...filters, selected_key_ids: next });
	};

	const isSelected = (name: string) => {
		const resolvedIds = nameToIds.get(name) || [name];
		const current = filters.selected_key_ids || [];
		return resolvedIds.every((id) => current.includes(id));
	};

	return (
		<FilterSection
			title={t("filters.selectedKeys")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="selected-keys-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchKeys")}
				items={dedup(availableSelectedKeys).map((name) => ({ key: name, label: name }))}
				isSelected={isSelected}
				onToggle={toggle}
				onSearch={setSearchQuery}
				fetching={isFetching}
				testIdPrefix="selected-keys-filter"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// VirtualKeysFilter
// ---------------------------------------------------------------------------

function VirtualKeysFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.virtual_key_ids || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["virtual_keys"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableVirtualKeys = filterData?.virtual_keys || [];
	const unassignedLabel = t("filters.unassigned");
	const { resolved: nameToIds, items } = useMemo(
		() => withUnassigned(groupByName(availableVirtualKeys), dedup(availableVirtualKeys), unassignedLabel),
		[availableVirtualKeys, unassignedLabel],
	);

	if (!isUninitialized && !isLoading && availableVirtualKeys.length === 0 && !hasActive && !opened) return null;

	const toggle = (name: string) => {
		const resolvedIds = nameToIds.get(name) || [name];
		const current = filters.virtual_key_ids || [];
		const allSelected = resolvedIds.every((id) => current.includes(id));
		const next = allSelected
			? current.filter((v) => !resolvedIds.includes(v))
			: [...current, ...resolvedIds.filter((id) => !current.includes(id))];
		onFiltersChange({ ...filters, virtual_key_ids: next });
	};

	const isSelected = (name: string) => {
		const resolvedIds = nameToIds.get(name) || [name];
		const current = filters.virtual_key_ids || [];
		return resolvedIds.every((id) => current.includes(id));
	};

	return (
		<FilterSection
			title={t("filters.virtualKeys")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="virtual-keys-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchVirtualKeys")}
				items={items}
				isSelected={isSelected}
				onToggle={toggle}
				onSearch={setSearchQuery}
				fetching={isFetching}
				testIdPrefix="virtual-keys-filter"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// RoutingEnginesFilter
// ---------------------------------------------------------------------------

function RoutingEnginesFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.routing_engine_used || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["routing_engines"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableRoutingEngines = filterData?.routing_engines || [];

	if (!isUninitialized && !isLoading && availableRoutingEngines.length === 0 && !hasActive && !opened) return null;

	return (
		<FilterSection
			title={t("filters.routingEngines")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="routing-engines-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchEngines")}
				items={availableRoutingEngines.map((engine) => ({
					key: engine,
					label: getRoutingEngineLabel(engine, t),
				}))}
				isSelected={(engine) => (filters.routing_engine_used || []).includes(engine)}
				onToggle={(engine) => {
					const current = filters.routing_engine_used || [];
					const next = current.includes(engine) ? current.filter((e) => e !== engine) : [...current, engine];
					onFiltersChange({ ...filters, routing_engine_used: next });
				}}
				testIdPrefix="routing-engines-filter"
				onSearch={setSearchQuery}
				fetching={isFetching}
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// RoutingRulesFilter
// ---------------------------------------------------------------------------

function RoutingRulesFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.routing_rule_ids || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["routing_rules"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableRoutingRules = filterData?.routing_rules || [];
	const nameToIds = useMemo(() => groupByName(availableRoutingRules), [availableRoutingRules]);

	if (!isUninitialized && !isLoading && availableRoutingRules.length === 0 && !hasActive && !opened) return null;

	const toggle = (name: string) => {
		const resolvedIds = nameToIds.get(name) || [name];
		const current = filters.routing_rule_ids || [];
		const allSelected = resolvedIds.every((id) => current.includes(id));
		const next = allSelected
			? current.filter((v) => !resolvedIds.includes(v))
			: [...current, ...resolvedIds.filter((id) => !current.includes(id))];
		onFiltersChange({ ...filters, routing_rule_ids: next });
	};

	const isSelected = (name: string) => {
		const resolvedIds = nameToIds.get(name) || [name];
		const current = filters.routing_rule_ids || [];
		return resolvedIds.every((id) => current.includes(id));
	};

	return (
		<FilterSection
			title={t("filters.routingRules")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="routing-rules-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchRules")}
				items={dedup(availableRoutingRules).map((name) => ({ key: name, label: name }))}
				isSelected={isSelected}
				onToggle={toggle}
				onSearch={setSearchQuery}
				fetching={isFetching}
				testIdPrefix="routing-rules-filter"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// ModelRouterFilter – model routers, listed from the gateway's configuration,
// whose API is gated on Governance, so the list is hidden without it.
// ---------------------------------------------------------------------------

// ModelRouterFilter filters on the model router that took a request, by id,
// listed by name. The list is fetched only once the section is opened.
function ModelRouterFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const { t: tc } = useTranslation("common");
	const canView = useRbac(RbacResource.Routers, RbacOperation.View);
	const selected = filters.model_router_ids || [];
	const [opened, setOpened] = useState(defaultOpen || selected.length > 0);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const query = useGetModelRoutersQuery(undefined, { skip: !canView || (!opened && selected.length === 0) });
	// Without Routers access the list cannot be read, but a filter a log
	// link applied must still be visible and removable.
	if (!canView && selected.length === 0) return null;
	const testIdPrefix = "model-routers-filter";
	const listed = (query.data?.routers ?? []).map((router) => ({ key: router.id, label: router.name }));
	// Logs keep the id of a router that has since been deleted, so a selected
	// id the list no longer has stays offered, by its id.
	const items = [...listed, ...selected.filter((id) => !listed.some((item) => item.key === id)).map((id) => ({ key: id, label: id }))];
	const toggle = (id: string) =>
		onFiltersChange({ ...filters, model_router_ids: selected.includes(id) ? selected.filter((v) => v !== id) : [...selected, id] });
	return (
		<FilterSection
			title={t("filters.modelRouters")}
			defaultOpen={defaultOpen || selected.length > 0}
			loading={query.isLoading}
			onOpenChange={setOpened}
			testId={`${testIdPrefix}-toggle`}
		>
			{query.isError && (
				<div className="text-destructive flex items-center justify-between gap-2 px-1 pb-2 text-xs" data-testid={`${testIdPrefix}-error`}>
					<span>{t("filters.loadFailed")}</span>
					<Button type="button" variant="ghost" size="sm" className="h-6 px-2 text-xs" onClick={() => void query.refetch()}>
						{tc("retry")}
					</Button>
				</div>
			)}
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchModelRouters")}
				items={items}
				isSelected={(id) => selected.includes(id)}
				onToggle={toggle}
				testIdPrefix={testIdPrefix}
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// ComplexityTierFilter – static enum, no fetch (tiers are a closed value set)
// ---------------------------------------------------------------------------

function ComplexityTierFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.complexity_tiers || []).length > 0;
	// Legacy tiers (REASONING, merged into COMPLEX) are offered so historical
	// rows recorded under the old scheme stay reachable through the filter.
	const tiers: { value: string; label: string }[] = [
		...COMPLEXITY_TIER_VALUES.map((tier) => ({ value: tier as string, label: tier.toLowerCase() })),
		...LEGACY_COMPLEXITY_TIER_VALUES.map((tier) => ({ value: tier as string, label: `${tier.toLowerCase()} (legacy)` })),
	];
	return (
		<FilterSection title={t("logs.detail.complexityTier")} defaultOpen={defaultOpen || hasActive} testId="complexity-tier-filter-toggle">
			{tiers.map(({ value, label }) => (
				<CheckboxFilterItem
					key={value}
					labelClassName="capitalize"
					label={label}
					checked={(filters.complexity_tiers || []).includes(value)}
					onCheckedChange={() => {
						const current = filters.complexity_tiers || [];
						const next = current.includes(value) ? current.filter((t) => t !== value) : [...current, value];
						onFiltersChange({ ...filters, complexity_tiers: next });
					}}
					testId={`complexity-tier-filter-checkbox-${value.toLowerCase()}`}
				/>
			))}
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// ComplexityMechanismFilter – static enum, no fetch (mechanisms are a closed value set)
// ---------------------------------------------------------------------------

function ComplexityMechanismFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.complexity_mechanisms || []).length > 0;
	return (
		<FilterSection
			title={t("logs.detail.complexityMechanism")}
			defaultOpen={defaultOpen || hasActive}
			testId="complexity-mechanism-filter-toggle"
		>
			{COMPLEXITY_MECHANISM_VALUES.map((mechanism) => (
				<CheckboxFilterItem
					key={mechanism}
					label={COMPLEXITY_MECHANISM_LABELS[mechanism] ?? mechanism}
					checked={(filters.complexity_mechanisms || []).includes(mechanism)}
					onCheckedChange={() => {
						const current = filters.complexity_mechanisms || [];
						const next = current.includes(mechanism) ? current.filter((m) => m !== mechanism) : [...current, mechanism];
						onFiltersChange({ ...filters, complexity_mechanisms: next });
					}}
					testId={`complexity-mechanism-filter-checkbox-${mechanism}`}
				/>
			))}
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// RequestSessionFilter
// ---------------------------------------------------------------------------

function AgentFilter({ filters, onFiltersChange }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const selected = filters.agent_names ?? [];
	const hasActive = selected.length > 0;
	const [opened, setOpened] = useState(hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const { data, isLoading } = useGetAgentsQuery(undefined, { skip: !opened && !hasActive });
	const items = useMemo(
		() =>
			[...new Set([...(data?.agents.map((agent) => agent.name) ?? []), ...(filters.agent_names ?? [])])]
				.sort()
				.map((name) => ({ key: name, label: name })),
		[data?.agents, filters.agent_names],
	);

	return (
		<FilterSection
			title={t("filters.agent")}
			defaultOpen={hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="agent-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchAgents")}
				items={items}
				isSelected={(name) => selected.includes(name)}
				onToggle={(name) => {
					const next = selected.includes(name) ? selected.filter((agentName) => agentName !== name) : [...selected, name];
					onFiltersChange({ ...filters, agent_names: next.length > 0 ? next : undefined });
				}}
				testIdPrefix="agent-filter"
				normalizeTestIdKey
			/>
		</FilterSection>
	);
}

function RequestSessionFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = !!filters.session_id;
	return (
		<FilterSection title={t("filters.sessionID")} defaultOpen={defaultOpen || hasActive} testId="request-session-filter-toggle">
			<div className="relative">
				<Search className="text-muted-foreground pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2" />
				<Input
					value={filters.session_id || ""}
					onChange={(event) => onFiltersChange({ ...filters, session_id: event.target.value })}
					placeholder={t("filters.exactSessionID")}
					className="h-8 border-0 pl-8 text-sm"
					data-testid="request-session-id-filter-input"
				/>
			</div>
		</FilterSection>
	);
}

function AgentCorrelationFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = !!filters.agent_correlation_id;
	return (
		<FilterSection title={t("filters.agentCorrelationID")} defaultOpen={defaultOpen || hasActive} testId="agent-correlation-filter-toggle">
			<div className="relative">
				<Search className="text-muted-foreground pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2" />
				<Input
					value={filters.agent_correlation_id || ""}
					onChange={(event) => onFiltersChange({ ...filters, agent_correlation_id: event.target.value })}
					placeholder={t("filters.exactAgentCorrelationID")}
					className="h-8 border-0 pl-8 text-sm"
					data-testid="agent-correlation-id-filter-input"
				/>
			</div>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// SessionFilter
// ---------------------------------------------------------------------------

function SessionFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = !!filters.parent_request_id;
	return (
		<FilterSection title={t("logs.detail.parentRequestID")} defaultOpen={defaultOpen || hasActive} testId="session-filter-toggle">
			<div className="relative">
				<Search className="text-muted-foreground pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2" />
				<Input
					value={filters.parent_request_id || ""}
					onChange={(e) => onFiltersChange({ ...filters, parent_request_id: e.target.value })}
					placeholder={t("logs.detail.parentRequestID")}
					className="h-8 border-0 pl-8 text-sm"
					data-testid="session-filter-input"
					autoFocus
				/>
			</div>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// UserFilter
// ---------------------------------------------------------------------------

function UserFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.user_ids || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["users"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableUsers = filterData?.users || [];
	const unassignedLabel = t("filters.unassigned");
	const items = useMemo(() => {
		const seen = new Set([UNASSIGNED_FILTER_ID, ...availableUsers.map((u) => u.id)]);
		const extras = (filters.user_ids || []).filter((id) => !seen.has(id));
		return [
			{ key: UNASSIGNED_FILTER_ID, label: unassignedLabel },
			...availableUsers.map((u) => ({ key: u.id, label: u.name || u.id })),
			...extras.map((id) => ({ key: id, label: id })),
		];
	}, [availableUsers, filters.user_ids, unassignedLabel]);

	if (!isUninitialized && !isLoading && availableUsers.length === 0 && !hasActive && !opened) return null;

	return (
		<FilterSection
			title={t("labels.user")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="user-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchOrAddAUser")}
				items={items}
				allowCustom
				isSelected={(id) => (filters.user_ids || []).includes(id)}
				onToggle={(id) => {
					const current = filters.user_ids || [];
					const next = current.includes(id) ? current.filter((u) => u !== id) : [...current, id];
					onFiltersChange({ ...filters, user_ids: next });
				}}
				onSearch={setSearchQuery}
				fetching={isFetching}
				testIdPrefix="user-filter"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// TeamFilter
// ---------------------------------------------------------------------------

function TeamFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.team_ids || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["teams"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableTeams = filterData?.teams || [];
	const unassignedLabel = t("filters.unassigned");
	const { resolved: nameToIds, items } = useMemo(
		() => withUnassigned(groupByName(availableTeams), dedup(availableTeams), unassignedLabel),
		[availableTeams, unassignedLabel],
	);

	if (!isUninitialized && !isLoading && availableTeams.length === 0 && !hasActive && !opened) return null;

	const toggle = (name: string) => {
		const resolvedIds = nameToIds.get(name) || [name];
		const current = filters.team_ids || [];
		const allSelected = resolvedIds.every((id) => current.includes(id));
		const next = allSelected
			? current.filter((v) => !resolvedIds.includes(v))
			: [...current, ...resolvedIds.filter((id) => !current.includes(id))];
		onFiltersChange({ ...filters, team_ids: next });
	};

	const isSelected = (name: string) => {
		const resolvedIds = nameToIds.get(name) || [name];
		const current = filters.team_ids || [];
		return resolvedIds.every((id) => current.includes(id));
	};

	return (
		<FilterSection
			title={t("mcpLogs.detail.teams")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="teams-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchOrAddATeam")}
				items={items}
				isSelected={isSelected}
				onToggle={toggle}
				onSearch={setSearchQuery}
				fetching={isFetching}
				testIdPrefix="teams-filter"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// CustomerFilter
// ---------------------------------------------------------------------------

function CustomerFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.customer_ids || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["customers"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableCustomers = filterData?.customers || [];
	const unassignedLabel = t("filters.unassigned");
	const { resolved: nameToIds, items } = useMemo(
		() => withUnassigned(groupByName(availableCustomers), dedup(availableCustomers), unassignedLabel),
		[availableCustomers, unassignedLabel],
	);

	if (!isUninitialized && !isLoading && availableCustomers.length === 0 && !hasActive && !opened) return null;

	const toggle = (name: string) => {
		const resolvedIds = nameToIds.get(name) || [name];
		const current = filters.customer_ids || [];
		const allSelected = resolvedIds.every((id) => current.includes(id));
		const next = allSelected
			? current.filter((v) => !resolvedIds.includes(v))
			: [...current, ...resolvedIds.filter((id) => !current.includes(id))];
		onFiltersChange({ ...filters, customer_ids: next });
	};

	const isSelected = (name: string) => {
		const resolvedIds = nameToIds.get(name) || [name];
		const current = filters.customer_ids || [];
		return resolvedIds.every((id) => current.includes(id));
	};

	return (
		<FilterSection
			title={t("mcpLogs.detail.customers")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="customers-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchOrAddACustomer")}
				items={items}
				allowCustom
				isSelected={isSelected}
				onToggle={toggle}
				onSearch={setSearchQuery}
				fetching={isFetching}
				testIdPrefix="customers-filter"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// BusinessUnitFilter
// ---------------------------------------------------------------------------

function BusinessUnitFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.business_unit_ids || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["business_units"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableBusinessUnits = filterData?.business_units || [];
	const unassignedLabel = t("filters.unassigned");
	const { resolved: nameToIds, items } = useMemo(
		() => withUnassigned(groupByName(availableBusinessUnits), dedup(availableBusinessUnits), unassignedLabel),
		[availableBusinessUnits, unassignedLabel],
	);

	if (!isUninitialized && !isLoading && availableBusinessUnits.length === 0 && !hasActive && !opened) return null;

	const toggle = (name: string) => {
		const resolvedIds = nameToIds.get(name) || [name];
		const current = filters.business_unit_ids || [];
		const allSelected = resolvedIds.every((id) => current.includes(id));
		const next = allSelected
			? current.filter((v) => !resolvedIds.includes(v))
			: [...current, ...resolvedIds.filter((id) => !current.includes(id))];
		onFiltersChange({ ...filters, business_unit_ids: next });
	};

	const isSelected = (name: string) => {
		const resolvedIds = nameToIds.get(name) || [name];
		const current = filters.business_unit_ids || [];
		return resolvedIds.every((id) => current.includes(id));
	};

	return (
		<FilterSection
			title={t("mcpLogs.detail.businessUnits")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="business-units-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchOrAddABusinessUnit")}
				items={items}
				allowCustom
				isSelected={isSelected}
				onToggle={toggle}
				onSearch={setSearchQuery}
				fetching={isFetching}
				testIdPrefix="business-units-filter"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// ProjectFilter
// ---------------------------------------------------------------------------

function ProjectFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.project_ids || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["projects"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableProjects = filterData?.projects || [];
	const unassignedLabel = t("filters.unassigned");
	const { resolved: nameToIds, items } = useMemo(
		() => withUnassigned(groupByName(availableProjects), dedup(availableProjects), unassignedLabel),
		[availableProjects, unassignedLabel],
	);

	if (!isUninitialized && !isLoading && availableProjects.length === 0 && !hasActive && !opened) return null;

	const toggle = (name: string) => {
		const resolvedIds = nameToIds.get(name) || [name];
		const current = filters.project_ids || [];
		const allSelected = resolvedIds.every((id) => current.includes(id));
		const next = allSelected
			? current.filter((v) => !resolvedIds.includes(v))
			: [...current, ...resolvedIds.filter((id) => !current.includes(id))];
		onFiltersChange({ ...filters, project_ids: next });
	};

	const isSelected = (name: string) => {
		const resolvedIds = nameToIds.get(name) || [name];
		const current = filters.project_ids || [];
		return resolvedIds.every((id) => current.includes(id));
	};

	return (
		<FilterSection
			title={t("mcpLogs.detail.projects")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="projects-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchOrAddAProject")}
				items={items}
				allowCustom
				isSelected={isSelected}
				onToggle={toggle}
				onSearch={setSearchQuery}
				fetching={isFetching}
				testIdPrefix="projects-filter"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// TopicFilter
// ---------------------------------------------------------------------------

// Warp files every indexed request under a topic; this narrows the logs to
// one or more of them. Unlike the org dimensions a topic's id is opaque and
// its name is the only thing a person recognises, so rows are keyed by id and
// shown by name, and nothing can be typed in that the server did not offer.
function TopicFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.topic_ids || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["topics"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableTopics = filterData?.topics || [];
	const nameById = useMemo(() => new Map(availableTopics.map((topic) => [topic.id, topic.name])), [availableTopics]);

	if (!isUninitialized && !isLoading && availableTopics.length === 0 && !hasActive && !opened) return null;

	const current = filters.topic_ids || [];
	// A selected topic the current search does not list stays visible, so a
	// link into a topic shows which one is applied.
	const items = [
		...current.filter((id) => !nameById.has(id)).map((id) => ({ key: id, label: id })),
		...availableTopics.map((topic) => ({ key: topic.id, label: topic.name })),
	];

	const toggle = (id: string) => {
		const next = current.includes(id) ? current.filter((v) => v !== id) : [...current, id];
		onFiltersChange({ ...filters, topic_ids: next });
	};

	return (
		<FilterSection
			title={t("filters.topics")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="topics-filter-toggle"
		>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchTopics")}
				items={items}
				isSelected={(id) => current.includes(id)}
				onToggle={toggle}
				onSearch={setSearchQuery}
				fetching={isFetching}
				testIdPrefix="topics-filter"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// CostFilter
// ---------------------------------------------------------------------------

function CostFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = !!filters.missing_cost_only;
	return (
		<FilterSection title={t("logs.stats.tooltipCost")} defaultOpen={defaultOpen || hasActive} testId="cost-filter-toggle">
			<CheckboxFilterItem
				label={t("filters.showMissingCostOnly")}
				checked={!!filters.missing_cost_only}
				onCheckedChange={(checked) => onFiltersChange({ ...filters, missing_cost_only: !!checked })}
				testId="cost-filter-missing-only-checkbox"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// SafetyClassificationFilter – only the gateway's safeguard classifier calls
// ---------------------------------------------------------------------------

function SafetyClassificationFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = !!filters.safeguard_classifier_only;
	return (
		<FilterSection
			title={t("filters.safetyClassification")}
			defaultOpen={defaultOpen || hasActive}
			testId="safety-classification-filter-toggle"
		>
			<CheckboxFilterItem
				label={t("filters.showSafetyClassificationOnly")}
				checked={!!filters.safeguard_classifier_only}
				onCheckedChange={(checked) => onFiltersChange({ ...filters, safeguard_classifier_only: !!checked })}
				testId="safety-classification-filter-only-checkbox"
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// LocalCachingFilter – filter by semantic-cache hit type (direct / semantic)
// ---------------------------------------------------------------------------

const LocalCachingOptions: { key: "direct" | "semantic" }[] = [{ key: "direct" }, { key: "semantic" }];

function LocalCachingFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const hasActive = (filters.cache_hit_types || []).length > 0;
	return (
		<FilterSection title={t("filters.localCaching")} defaultOpen={defaultOpen || hasActive} testId="local-caching-filter-toggle">
			{LocalCachingOptions.map((option) => (
				<CheckboxFilterItem
					key={option.key}
					label={t(`logs.detail.${option.key}Cache`)}
					checked={(filters.cache_hit_types || []).includes(option.key)}
					onCheckedChange={() => {
						const current = filters.cache_hit_types || [];
						const next = current.includes(option.key) ? current.filter((t) => t !== option.key) : [...current, option.key];
						onFiltersChange({ ...filters, cache_hit_types: next });
					}}
					testId={`local-caching-filter-checkbox-${option.key}`}
				/>
			))}
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// LabelledMetadataFilter – a registered group of metadata keys under readable names
// ---------------------------------------------------------------------------

// toggleMetadataFilter checks or unchecks one value of a metadata key; a key may hold several.
function toggleMetadataFilter(filters: LogFilters, key: string, value: string): LogFilters {
	return { ...filters, metadata_filters: toggleMetadataFilterValue(filters.metadata_filters, key, value) };
}

// selectedMetadataValues is what a key has checked; a link written before multiple selection may hold a string.
function selectedMetadataValues(filters: LogFilters, key: string): string[] {
	return normalizeMetadataFilters(filters.metadata_filters)?.[key] ?? [];
}

// Keys a registered group offers under readable names; the generic Metadata section leaves them to it.
function labelledMetadataKeys(): Set<string> {
	return new Set(getMetadataFilterGroups().flatMap((group) => group.fields.map((field) => field.key)));
}

// useNoRecordedValues stands in for a group that cannot say which values rows hold: it lists every option.
function useNoRecordedValues(): RecordedMetadataValues {
	return { values: undefined, isLoading: false };
}

// LabelledMetadataFilter draws a registered group: each field's values under its label, any number
// checked per key, as the metadata filter holds them. A group that can read which values rows in the time
// range hold lists only those, and a field with none is left out.
function LabelledMetadataFilter({
	group,
	filters,
	onFiltersChange,
	defaultOpen,
}: FilterComponentProps & { group: LabelledMetadataFilterGroup }) {
	const { t } = useTranslation("observability");
	const hasActive = group.fields.some((field) => selectedMetadataValues(filters, field.key).length > 0);
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	// The page's time range: a custom one as it is, a relative period (which carries no start or end)
	// resolved against now when the period changes or the group opens, so the read's arguments hold
	// still between renders but an open reads the window the page shows, not the one at mount.
	const range = useMemo(() => {
		if (!filters.period) return { startTime: filters.start_time, endTime: filters.end_time };
		const { from, to } = getRangeForPeriod(filters.period);
		return { startTime: from.toISOString(), endTime: to.toISOString() };
		// opened is read only to re-resolve a relative period on each open.
		// eslint-disable-next-line react-hooks/exhaustive-deps
	}, [filters.period, filters.start_time, filters.end_time, opened]);
	// A group's hook is fixed when it is registered, so the same hook runs on every render.
	const useRecordedValues = group.useRecordedValues ?? useNoRecordedValues;
	const recorded = useRecordedValues(range, { skip: !opened && !hasActive });
	const fields = group.fields
		.map((field) => ({ field, options: listedOptions(field, recorded.values, selectedMetadataValues(filters, field.key)) }))
		.filter(({ options }) => options.length > 0);
	return (
		<FilterSection
			title={group.title}
			defaultOpen={defaultOpen || hasActive}
			loading={recorded.isLoading}
			onOpenChange={setOpened}
			testId={`labelled-metadata-${group.title}-filter-toggle`}
		>
			{fields.length === 0 && <div className="text-muted-foreground px-3 py-2 text-xs">{t("filters.nothingRecorded")}</div>}
			{fields.map(({ field, options }) => (
				<div key={field.key} data-testid={`labelled-metadata-${field.key}-filter-group`}>
					<div className="text-muted-foreground px-3 pt-2 pb-1 text-xs font-medium">{field.label}</div>
					{options.map((option) => {
						const checked = selectedMetadataValues(filters, field.key).includes(option.value);
						return (
							<CheckboxFilterItem
								key={option.value}
								label={option.label}
								checked={checked}
								onCheckedChange={() => onFiltersChange(toggleMetadataFilter(filters, field.key, option.value))}
								testId={`labelled-metadata-${field.key}-filter-checkbox-${option.value}`}
							/>
						);
					})}
				</div>
			))}
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// MetadataFilters – fetches metadata keys internally
// ---------------------------------------------------------------------------

function MetadataFilters({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("observability");
	const labelled = labelledMetadataKeys();
	const hasActive = Object.keys(normalizeMetadataFilters(filters.metadata_filters) ?? {}).some((key) => !labelled.has(key));
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const [searchQuery, setSearchQuery] = useState("");
	const [debouncedQuery, setDebouncedQuery] = useState("");

	useEffect(() => {
		const timer = setTimeout(() => setDebouncedQuery(searchQuery.trim()), 300);
		return () => clearTimeout(timer);
	}, [searchQuery]);

	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetAvailableFilterDataQuery({ dimensions: ["metadata_keys"], q: debouncedQuery || undefined }, { skip: !opened && !hasActive });
	const availableMetadataKeys = filterData?.metadata_keys || {};
	const [customInputs, setCustomInputs] = useState<Record<string, string>>({});

	const handleToggle = useCallback(
		(metadataKey: string, value: string) => onFiltersChange(toggleMetadataFilter(filters, metadataKey, value)),
		[filters, onFiltersChange],
	);

	// Adds a typed value to the key's selection; one already checked stays checked.
	const handleAddCustom = useCallback(
		(metadataKey: string) => {
			const value = customInputs[metadataKey]?.trim();
			if (!value) return;
			if (!selectedMetadataValues(filters, metadataKey).includes(value)) handleToggle(metadataKey, value);
			setCustomInputs((prev) => ({ ...prev, [metadataKey]: "" }));
		},
		[customInputs, filters, handleToggle],
	);

	const entries = Object.entries(availableMetadataKeys);
	const isEmpty = !isUninitialized && !isLoading && entries.length === 0 && !hasActive && !searchQuery;

	return (
		<FilterSection
			title={t("mcpLogs.detail.metadata")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="metadata-filter-toggle"
		>
			{isEmpty ? (
				<div className="text-muted-foreground px-3 py-2 text-xs">{t("filters.noMetadataKeys")}</div>
			) : (
				<>
					<div className="relative border-b">
						{isFetching ? (
							<LoaderCircle className="text-muted-foreground pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 animate-spin" />
						) : (
							<Search className="text-muted-foreground pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2" />
						)}
						<Input
							value={searchQuery}
							onChange={(e) => setSearchQuery(e.target.value)}
							placeholder={t("filters.searchMetadata")}
							className="h-8 border-0 pl-8 text-xs"
							data-testid="metadata-search-input"
						/>
					</div>
					{entries.length === 0 && !isFetching && (
						<div className="text-muted-foreground flex h-9 items-center px-3 text-xs">{t("filters.noResults")}</div>
					)}
					{entries.map(([metadataKey, values]) => {
						const selected = selectedMetadataValues(filters, metadataKey);
						// Checked values the key no longer lists (typed, or from a link) stay listed so they can be unchecked.
						const listed = [...values, ...selected.filter((value) => !values.includes(value))];
						return (
							<div key={metadataKey} data-testid={`metadata-${metadataKey}-filter-group`}>
								<div className="text-muted-foreground px-3 pt-2 pb-1 text-xs font-medium">{metadataKey}</div>
								{listed.map((value) => (
									<CheckboxFilterItem
										key={value}
										label={value}
										checked={selected.includes(value)}
										onCheckedChange={() => handleToggle(metadataKey, value)}
										testId={`metadata-${metadataKey}-filter-checkbox-${value}`}
									/>
								))}
								<div className="px-3 py-2.5">
									<Input
										className="placeholder:text-muted-foreground h-7 w-full rounded border bg-transparent px-2 text-sm"
										placeholder={t("filters.customValue")}
										value={customInputs[metadataKey] ?? ""}
										onChange={(e) => {
											const newVal = e.target.value;
											setCustomInputs((prev) => ({ ...prev, [metadataKey]: newVal }));
										}}
										onKeyDown={(e) => {
											if (e.key === "Enter") handleAddCustom(metadataKey);
										}}
										data-testid={`metadata-${metadataKey}-filter-custom-input`}
									/>
								</div>
							</div>
						);
					})}
				</>
			)}
		</FilterSection>
	);
}