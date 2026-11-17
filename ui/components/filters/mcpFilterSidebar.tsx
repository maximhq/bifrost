import { EntityRecordsFilter } from "@/components/filters/entityRecordsFilter";
import { FilterSidebarTrigger } from "@/components/filters/filterSidebarTrigger";
import {
	CheckboxFilterItem,
	EntityFilter,
	FilterSection,
	SearchableCheckboxList,
	useAutoFocusOnOpen,
} from "@/components/filters/primitives";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { ScrollArea } from "@/components/ui/scrollArea";
import { useIsMobile } from "@/hooks/use-mobile";
import { MCPStatuses, UNASSIGNED_FILTER_ID } from "@/lib/constants/logs";
import { useGetAgentsQuery, useGetMCPLogsFilterDataQuery } from "@/lib/store";
import type { MCPToolLogFilters } from "@/lib/types/logs";
import { PanelLeftClose, RotateCcw, Search } from "lucide-react";
import { useCallback, useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";

const COLLAPSE_STORAGE_KEY = "mcp-filter-sidebar-collapsed";

// ---------------------------------------------------------------------------
// MCPFilterSidebar – orchestrator
// ---------------------------------------------------------------------------

interface MCPFilterSidebarProps {
	filters: MCPToolLogFilters;
	onFiltersChange: (filters: MCPToolLogFilters) => void;
}

export function MCPFilterSidebar({ filters, onFiltersChange }: MCPFilterSidebarProps) {
	const { t } = useTranslation("governance");
	const { t: tObs } = useTranslation("observability");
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
		const excludedKeys = ["start_time", "end_time", "content_search", "period", "polling"];
		let count = Object.entries(filters).reduce((c, [key, value]) => {
			if (excludedKeys.includes(key)) return c;
			if (Array.isArray(value)) return c + value.length;
			return c + (value ? 1 : 0);
		}, 0);
		return count;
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
							{t("filters.reset")}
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
					<ToolNamesFilter filters={filters} onFiltersChange={onFiltersChange} />
					{/* Rest closed unless they have active filters */}
					<ServersFilter filters={filters} onFiltersChange={onFiltersChange} />
					<AgentsFilter filters={filters} onFiltersChange={onFiltersChange} />
					<ExactIDFilter
						filters={filters}
						onFiltersChange={onFiltersChange}
						filterKey="session_id"
						title={tObs("filters.sessionID")}
						placeholder={tObs("filters.exactSessionID")}
						testId="mcp-session-id-filter"
					/>
					<ExactIDFilter
						filters={filters}
						onFiltersChange={onFiltersChange}
						filterKey="agent_correlation_id"
						title={tObs("filters.agentCorrelationID")}
						placeholder={tObs("filters.exactAgentCorrelationID")}
						testId="mcp-agent-correlation-id-filter"
					/>
					<ExactIDFilter
						filters={filters}
						onFiltersChange={onFiltersChange}
						filterKey="round_trip_id"
						title={tObs("filters.roundTripID")}
						placeholder={tObs("filters.exactRoundTripID")}
						testId="mcp-round-trip-id-filter"
					/>
					<AppFilter filters={filters} onFiltersChange={onFiltersChange} />
					<VirtualKeysFilter filters={filters} onFiltersChange={onFiltersChange} />
					<EntityFilter
						filters={filters}
						onFiltersChange={onFiltersChange}
						filterKey="user_ids"
						includeUnassigned
						dimension="users"
						useFilterData={useGetMCPLogsFilterDataQuery}
						title={t("filters.users")}
						placeholder={tObs("filters.searchOrAddAUser")}
						testIdPrefix="mcp-user-filter"
						allowCustom
					/>
					<EntityFilter
						filters={filters}
						onFiltersChange={onFiltersChange}
						filterKey="team_ids"
						includeUnassigned
						dimension="teams"
						useFilterData={useGetMCPLogsFilterDataQuery}
						title={t("filters.teams")}
						placeholder={tObs("filters.searchOrAddATeam")}
						testIdPrefix="mcp-teams-filter"
						allowCustom
					/>
					<EntityFilter
						filters={filters}
						onFiltersChange={onFiltersChange}
						filterKey="customer_ids"
						includeUnassigned
						dimension="customers"
						useFilterData={useGetMCPLogsFilterDataQuery}
						title={t("filters.customers")}
						placeholder={tObs("filters.searchOrAddACustomer")}
						testIdPrefix="mcp-customers-filter"
						allowCustom
					/>
					<EntityFilter
						filters={filters}
						onFiltersChange={onFiltersChange}
						filterKey="business_unit_ids"
						includeUnassigned
						dimension="business_units"
						useFilterData={useGetMCPLogsFilterDataQuery}
						title={t("filters.businessUnits")}
						placeholder={tObs("filters.searchOrAddABusinessUnit")}
						testIdPrefix="mcp-business-units-filter"
						allowCustom
					/>
					<EntityRecordsFilter filters={filters} onFiltersChange={onFiltersChange} testIdPrefix="mcp-entity-filter" />
					<EntityFilter
						filters={filters}
						onFiltersChange={onFiltersChange}
						filterKey="project_ids"
						includeUnassigned
						dimension="projects"
						useFilterData={useGetMCPLogsFilterDataQuery}
						title={t("filters.projects")}
						placeholder={tObs("filters.searchOrAddAProject")}
						testIdPrefix="mcp-projects-filter"
						allowCustom
					/>
					{/* Devices have no filter options yet, so a device filter set from a log's link only shows how many are set. */}
					{filters.device_ids?.length ? (
						<FilterSection title={t("filters.devices")} defaultOpen>
							<Button
								variant="ghost"
								size="sm"
								className="w-full justify-between"
								data-testid="mcp-clear-device_ids"
								onClick={() => onFiltersChange({ ...filters, device_ids: [] })}
							>
								<span>{t("filters.selectedCount", { count: filters.device_ids.length })}</span>
								<RotateCcw className="size-3" />
							</Button>
						</FilterSection>
					) : null}
				</div>
			</ScrollArea>
		</div>
	);
}

// ---------------------------------------------------------------------------
// Shared helpers & primitives
// ---------------------------------------------------------------------------

interface FilterComponentProps {
	filters: MCPToolLogFilters;
	onFiltersChange: (filters: MCPToolLogFilters) => void;
	defaultOpen?: boolean;
}

function AgentsFilter({ filters, onFiltersChange }: FilterComponentProps) {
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
		<FilterSection title={t("filters.agent")} defaultOpen={hasActive} loading={isLoading} onOpenChange={setOpened}>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchAgents")}
				items={items}
				isSelected={(name) => selected.includes(name)}
				onToggle={(name) => {
					const next = selected.includes(name) ? selected.filter((agentName) => agentName !== name) : [...selected, name];
					onFiltersChange({ ...filters, agent_names: next.length > 0 ? next : undefined });
				}}
				testIdPrefix="mcp-agent-filter"
				normalizeTestIdKey
			/>
		</FilterSection>
	);
}

interface ExactIDFilterProps extends FilterComponentProps {
	filterKey: "session_id" | "agent_correlation_id" | "round_trip_id";
	title: string;
	placeholder: string;
	testId: string;
}

function ExactIDFilter({ filters, onFiltersChange, filterKey, title, placeholder, testId }: ExactIDFilterProps) {
	const hasActive = !!filters[filterKey];
	return (
		<FilterSection title={title} defaultOpen={hasActive}>
			<div className="relative">
				<Search className="text-muted-foreground pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2" />
				<Input
					value={filters[filterKey] || ""}
					onChange={(event) => onFiltersChange({ ...filters, [filterKey]: event.target.value })}
					placeholder={placeholder}
					className="h-8 border-0 pl-8 text-sm"
					data-testid={testId}
				/>
			</div>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// StatusFilter
// ---------------------------------------------------------------------------

function StatusFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("governance");
	const { t: tObs } = useTranslation("observability");
	const hasActive = (filters.status || []).length > 0;

	return (
		<FilterSection title={t("filters.status")} defaultOpen={defaultOpen || hasActive}>
			{[...MCPStatuses, "unknown"].map((status) => (
				<CheckboxFilterItem
					key={status}
					labelClassName="capitalize"
					label={tObs(`logs.statuses.${status}`, { defaultValue: status })}
					testId={`mcp-status-filter-${status}`}
					checked={(filters.status || []).includes(status)}
					onCheckedChange={() => {
						const current = filters.status || [];
						const next = current.includes(status) ? current.filter((s) => s !== status) : [...current, status];
						onFiltersChange({ ...filters, status: next });
					}}
				/>
			))}
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// ToolNamesFilter – fetches tool names; skips while closed & inactive
// ---------------------------------------------------------------------------

function ToolNamesFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("governance");
	const hasActive = (filters.tool_names || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetMCPLogsFilterDataQuery({ dimensions: ["tool_names"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableToolNames = filterData?.tool_names || [];
	const items = useMemo(() => {
		const seen = new Set(availableToolNames);
		const extras = (filters.tool_names || []).filter((n) => !seen.has(n));
		return [...availableToolNames, ...extras].map((n) => ({ key: n, label: n }));
	}, [availableToolNames, filters.tool_names]);

	if (!isUninitialized && !isLoading && availableToolNames.length === 0 && !hasActive && !opened) return null;

	return (
		<FilterSection title={t("filters.toolNames")} defaultOpen={defaultOpen || hasActive} loading={isLoading} onOpenChange={setOpened}>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchOrAddATool")}
				items={items}
				allowCustom
				isSelected={(name) => (filters.tool_names || []).includes(name)}
				onToggle={(name) => {
					const current = filters.tool_names || [];
					const next = current.includes(name) ? current.filter((n) => n !== name) : [...current, name];
					onFiltersChange({ ...filters, tool_names: next });
				}}
				onSearch={setSearchQuery}
				fetching={isFetching}
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// ServersFilter – fetches server labels; skips while closed & inactive
// ---------------------------------------------------------------------------

function ServersFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("governance");
	const hasActive = (filters.server_labels || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetMCPLogsFilterDataQuery({ dimensions: ["server_labels"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableServerLabels = filterData?.server_labels || [];
	const items = useMemo(() => {
		const seen = new Set(availableServerLabels);
		const extras = (filters.server_labels || []).filter((l) => !seen.has(l));
		return [...availableServerLabels, ...extras].map((l) => ({ key: l, label: l }));
	}, [availableServerLabels, filters.server_labels]);

	if (!isUninitialized && !isLoading && availableServerLabels.length === 0 && !hasActive && !opened) return null;

	return (
		<FilterSection title={t("filters.servers")} defaultOpen={defaultOpen || hasActive} loading={isLoading} onOpenChange={setOpened}>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchOrAddAServer")}
				items={items}
				allowCustom
				isSelected={(label) => (filters.server_labels || []).includes(label)}
				onToggle={(label) => {
					const current = filters.server_labels || [];
					const next = current.includes(label) ? current.filter((l) => l !== label) : [...current, label];
					onFiltersChange({ ...filters, server_labels: next });
				}}
				onSearch={setSearchQuery}
				fetching={isFetching}
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// AppFilter
// ---------------------------------------------------------------------------

function AppFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("governance");
	const hasActive = (filters.apps || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const {
		data: filterData,
		isUninitialized,
		isLoading,
	} = useGetMCPLogsFilterDataQuery({ dimensions: ["apps"] }, { skip: !opened && !hasActive });
	const availableApps = useMemo(() => (filterData?.apps as string[] | undefined) || [], [filterData]);
	const items = useMemo(
		() => [...new Set([...availableApps, ...(filters.apps || [])])].sort().map((name) => ({ key: name, label: name })),
		[availableApps, filters.apps],
	);

	if (!isUninitialized && !isLoading && availableApps.length === 0 && !hasActive && !opened) return null;

	const selectedSet = new Set(filters.apps || []);

	return (
		<FilterSection
			title={t("filters.app")}
			defaultOpen={defaultOpen || hasActive}
			loading={isLoading}
			onOpenChange={setOpened}
			testId="mcp-app-filter-toggle"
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
				testIdPrefix="mcp-app-filter"
				normalizeTestIdKey
			/>
		</FilterSection>
	);
}

// ---------------------------------------------------------------------------
// VirtualKeysFilter – fetches virtual keys; maps name→ID
// ---------------------------------------------------------------------------

function VirtualKeysFilter({ filters, onFiltersChange, defaultOpen }: FilterComponentProps) {
	const { t } = useTranslation("governance");
	const hasActive = (filters.virtual_key_ids || []).length > 0;
	const [opened, setOpened] = useState(defaultOpen || hasActive);
	const searchInputRef = useAutoFocusOnOpen(opened);
	const [searchQuery, setSearchQuery] = useState("");
	const {
		data: filterData,
		isUninitialized,
		isLoading,
		isFetching,
	} = useGetMCPLogsFilterDataQuery({ dimensions: ["virtual_keys"], q: searchQuery || undefined }, { skip: !opened && !hasActive });
	const availableVirtualKeys = filterData?.virtual_keys || [];
	const nameToId = useMemo(() => new Map(availableVirtualKeys.map((key) => [key.name, key.id])), [availableVirtualKeys]);

	if (!isUninitialized && !isLoading && availableVirtualKeys.length === 0 && !hasActive && !opened) return null;

	// Options are keyed by name; the Unassigned option is keyed by its own id.
	const resolveId = (name: string) => (name === UNASSIGNED_FILTER_ID ? name : nameToId.get(name) || name);

	const isSelected = (name: string) => (filters.virtual_key_ids || []).includes(resolveId(name));

	const toggle = (name: string) => {
		const id = resolveId(name);
		const current = filters.virtual_key_ids || [];
		const next = current.includes(id) ? current.filter((v) => v !== id) : [...current, id];
		onFiltersChange({ ...filters, virtual_key_ids: next });
	};

	return (
		<FilterSection title={t("filters.virtualKeys")} defaultOpen={defaultOpen || hasActive} loading={isLoading} onOpenChange={setOpened}>
			<SearchableCheckboxList
				inputRef={searchInputRef}
				placeholder={t("filters.searchVirtualKeys")}
				items={[
					{ key: UNASSIGNED_FILTER_ID, label: t("filters.unassigned") },
					...availableVirtualKeys.map((key) => ({ key: key.name, label: key.name })),
				]}
				isSelected={isSelected}
				onToggle={toggle}
				onSearch={setSearchQuery}
				fetching={isFetching}
			/>
		</FilterSection>
	);
}