import { LoadErrorView } from "@/components/loadErrorView";
import PageTitle, { PageTagBadge } from "@/components/pageTitle";
import { PIN_SHADOW_RIGHT } from "@/components/table/columnPinning";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { getLocale } from "@/lib/i18n";
import { getErrorMessage } from "@/lib/store";
import { useDeleteModelRouterMutation, useGetModelRoutersQuery, useSetModelRouterRoutingMutation } from "@/lib/store/apis/governanceApi";
import { COMPLEXITY_TIER_VALUES, DecisionTier, isConditionalRouter, ModelRouter } from "@/lib/types/modelRouters";
import { useScopeLabel } from "@/lib/hooks/useRoutingScopes";
import { showLoadError } from "@/lib/utils/loadError";
import { truncateCELExpression } from "@/lib/utils/routing";
import { useDebouncedValue } from "@/hooks/useDebounce";
import { useProviderIconKey } from "@/hooks/useProviderIconKey";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { ChevronLeft, ChevronRight, GitBranch, Plus, Search, Sparkles } from "lucide-react";
import { Link } from "@tanstack/react-router";
import { parseAsString, parseAsStringEnum, useQueryState } from "nuqs";
import { useCallback, useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import { DeleteConfirmDialog, RowActionsMenu, TargetGlyph, targetName } from "./formParts";
import { classifierSummary } from "./overviewTab";
import { RouterSheet } from "./routerSheet";
import { heaviestTarget, targetsByTier, targetShare } from "./tierTargets";

// RouterEnabledSwitch turns a router on or off. It sends only `enabled`, so a
// scope, condition or priority changed elsewhere since this view loaded is left
// as it is.
export function RouterEnabledSwitch({ router, disabled }: { router: ModelRouter; disabled?: boolean }) {
	const { t } = useTranslation("models", { keyPrefix: "routing.modelRouters" });
	const [setRouting] = useSetModelRouterRoutingMutation();
	return (
		<Switch
			data-testid={`model-router-enabled-${router.id}-switch`}
			aria-label={t("enabledAria", { name: router.name })}
			checked={router.routing.enabled}
			size="md"
			disabled={disabled}
			onAsyncCheckedChange={async (checked) => {
				await setRouting({ id: router.id, routing: { enabled: checked } })
					.unwrap()
					.then(() => toast.success(checked ? t("turnedOn", { name: router.name }) : t("turnedOff", { name: router.name })))
					.catch((err) => toast.error(t("toggleFailed", { name: router.name, error: getErrorMessage(err) })));
			}}
		/>
	);
}

interface RoutersTableProps {
	// Opens a router's page, on its overview.
	onOpenRouter: (id: string) => void;
	onCreate: () => void;
}

// PAGE_SIZE is how many routers a page of the list shows.
const PAGE_SIZE = 25;

// RoutingRulesMigrationNotice tells an installation whose routing rules became
// routers what they became. It cannot be dismissed. It shows when the first
// page of the unfiltered list holds a router made from routing rules: the list
// is lowest priority first, and those routers keep their rules' priorities
// ahead of the routers already in their scope, so they are there unless more
// than a page of routers sorts before them. The query is the one the table
// makes for that page, so it adds no request there.
function RoutingRulesMigrationNotice() {
	const { t } = useTranslation("models", { keyPrefix: "routing.modelRouters.migrationNotice" });
	const { data } = useGetModelRoutersQuery({ limit: PAGE_SIZE, offset: 0, include_keywords: false });
	if (!data?.routers.some((router) => router.migrated_from_routing_rules)) return null;
	return (
		<Alert variant="info" data-testid="model-routers-migration-notice">
			<Sparkles className="h-4 w-4" />
			<AlertTitle>{t("title")}</AlertTitle>
			<AlertDescription>{t("description")}</AlertDescription>
		</Alert>
	);
}

// The status filter: every router, or only the ones on or off.
const STATUS_FILTERS = ["all", "enabled", "disabled"] as const;
type StatusFilter = (typeof STATUS_FILTERS)[number];

// The tier label keys under routing.complexityUi, in tier order.
const TIER_LABEL_KEYS = { SIMPLE: "tierSimple", MEDIUM: "tierMedium", COMPLEX: "tierComplex" } as const satisfies Record<
	DecisionTier,
	string
>;

// RouterTargets shows where a router sends requests. A conditional router shows
// its heaviest target as routing rules did, provider and model, and how many
// more it has. A classifier router shows one chip per tier with the provider of
// that tier's heaviest target; hovering a chip lists the tier's targets with
// their share, or, for a tier without one, what the router does then. A
// classifier router with no model yet says so instead.
function RouterTargets({ router }: { router: ModelRouter }) {
	const { t } = useTranslation("models", { keyPrefix: "routing.modelRouters" });
	const { t: tcpx } = useTranslation("models", { keyPrefix: "routing.complexityUi" });
	const iconOf = useProviderIconKey();
	const targets = router.targets ?? [];

	if (isConditionalRouter(router)) {
		const heaviest = heaviestTarget(targets);
		if (!heaviest) return <span className="text-muted-foreground">-</span>;
		const name = targetName(heaviest, t);
		return (
			<div className="flex min-w-0 flex-col gap-0.5" data-testid={`model-router-row-${router.id}-targets`}>
				<div className="flex min-w-0 items-center gap-1.5">
					{heaviest.provider && <TargetGlyph iconKey={iconOf(heaviest.provider)} />}
					<span className="truncate text-sm" title={name}>
						{name}
					</span>
				</div>
				{targets.length > 1 && <span className="text-muted-foreground text-xs">{t("moreTargets", { count: targets.length - 1 })}</span>}
			</div>
		);
	}

	if (targets.length === 0) {
		return (
			<span className="text-muted-foreground text-sm" data-testid={`model-router-row-${router.id}-targets`}>
				{t("overview.facts.notConfigured")}
			</span>
		);
	}
	const byTier = targetsByTier(targets);
	const emptyTier = t(`routing.emptyTarget.${router.routing.empty_target ?? "original_model"}`);
	return (
		<div className="flex items-center gap-1" data-testid={`model-router-row-${router.id}-targets`}>
			{COMPLEXITY_TIER_VALUES.map((tier) => {
				const tierTargets = byTier[tier];
				const label = tcpx(TIER_LABEL_KEYS[tier]);
				return (
					<Tooltip key={tier}>
						<TooltipTrigger asChild>
							<span
								tabIndex={0}
								className="bg-muted/40 inline-flex h-6 items-center gap-1 rounded-md border px-1.5 text-xs"
								data-testid={`model-router-row-${router.id}-tier-${tier.toLowerCase()}`}
								aria-label={label}
							>
								<span className="text-muted-foreground font-medium">{label.charAt(0)}</span>
								{tierTargets.length > 0 ? (
									<TargetGlyph iconKey={iconOf(tierTargets[0].provider)} />
								) : (
									<span className="text-muted-foreground">-</span>
								)}
							</span>
						</TooltipTrigger>
						<TooltipContent className="max-w-xs">
							<p className="font-medium">{label}</p>
							{tierTargets.length === 0 ? (
								<p>{emptyTier}</p>
							) : (
								tierTargets.map((target, index) => {
									const share = targetShare(target, tierTargets);
									return (
										<p key={index} className="flex items-center gap-1.5">
											<TargetGlyph iconKey={iconOf(target.provider)} />
											<span className="truncate">{targetName(target, t)}</span>
											{tierTargets.length > 1 && share !== undefined && <span className="tabular-nums">{share}%</span>}
										</p>
									);
								})
							)}
						</TooltipContent>
					</Tooltip>
				);
			})}
		</div>
	);
}

// RouterCondition is the condition a router takes requests on, as the routing
// rules list showed it: the expression cut short, whole on hover, or every
// request in its scope when it has none.
function RouterCondition({ router }: { router: ModelRouter }) {
	const { t } = useTranslation("models", { keyPrefix: "routing.modelRouters" });
	const expression = router.routing.cel_expression?.trim();
	if (!expression) return <span className="text-muted-foreground text-xs">{t("routing.everyRequest")}</span>;
	return (
		<span
			className="text-muted-foreground block truncate font-mono text-xs"
			title={expression}
			data-testid={`model-router-row-${router.id}-condition`}
		>
			{truncateCELExpression(expression)}
		</span>
	);
}

// RoutersTable is the Routers section's list: each router with what it
// classifies with, where it sends requests, where it takes them (scope and
// priority), and whether it is on, with edit and delete row actions. What a
// router took is on its own page. It is paged, searched and filtered by
// status on the server, and leaves out the classifier keywords it does not show.
export function RoutersTable({ onOpenRouter, onCreate }: RoutersTableProps) {
	const { t } = useTranslation("models", { keyPrefix: "routing.modelRouters" });
	const { t: tcpx } = useTranslation("models", { keyPrefix: "routing.complexityUi" });
	const { t: trouting } = useTranslation("models", { keyPrefix: "routing" });
	const { t: tc } = useTranslation("common");
	const { t: tm } = useTranslation("models");
	const getScopeLabel = useScopeLabel();
	const canCreate = useRbac(RbacResource.Routers, RbacOperation.Create);
	const canUpdate = useRbac(RbacResource.Routers, RbacOperation.Update);
	const canDelete = useRbac(RbacResource.Routers, RbacOperation.Delete);
	// Kept in the URL, as the projects list keeps its search.
	const [search, setSearch] = useQueryState("search", parseAsString.withDefault(""));
	const [status, setStatus] = useQueryState("status", parseAsStringEnum<StatusFilter>([...STATUS_FILTERS]).withDefault("all"));
	const debouncedSearch = useDebouncedValue(search.trim(), 300);
	// The page is held with the search and status it belongs to, so a new search or status reads its
	// first page in the same render, before the last-page recovery below could act on the old page.
	// That first page is then held for them, so going back to earlier filters starts on page one too.
	const filterKey = `${debouncedSearch}\n${status}`;
	const [page, setPage] = useState({ filterKey, offset: 0 });
	if (page.filterKey !== filterKey) setPage({ filterKey, offset: 0 });
	const offset = page.filterKey === filterKey ? page.offset : 0;
	const setOffset = useCallback((next: number) => setPage({ filterKey, offset: next }), [filterKey]);
	const { data, currentData, isLoading, error, refetch } = useGetModelRoutersQuery({
		limit: PAGE_SIZE,
		offset,
		search: debouncedSearch || undefined,
		enabled: status === "all" ? undefined : status === "enabled",
		include_keywords: false,
	});
	const filtered = debouncedSearch !== "" || status !== "all";
	const [deleteRouter, { isLoading: isDeleting }] = useDeleteModelRouterMutation();
	const [deleting, setDeleting] = useState<ModelRouter | null>(null);
	// The router the sheet opened on, not looked up in the page: a save refreshes the page, which
	// under a status filter can drop the router while the rest of the save is still running.
	const [editing, setEditing] = useState<ModelRouter | null>(null);
	const routers = data?.routers ?? [];
	const totalCount = data?.total_count ?? 0;
	const entity = tc("entities.modelRouters");

	// Snap back to the last page when the list shrinks past this one (the last router on it deleted).
	useEffect(() => {
		if (!data || offset < totalCount) return;
		setOffset(totalCount === 0 ? 0 : Math.floor((totalCount - 1) / PAGE_SIZE) * PAGE_SIZE);
	}, [data, totalCount, offset, setOffset]);

	const confirmDelete = () => {
		if (!deleting) return;
		deleteRouter(deleting.id)
			.unwrap()
			.then(() => toast.success(t("deleted"), { position: "top-right" }))
			.catch((err) => toast.error(getErrorMessage(err)))
			.finally(() => setDeleting(null));
	};

	// A page or search whose load failed replaces the list, with a way to retry; a failed refresh
	// of the page shown keeps its rows.
	if (showLoadError(error, currentData)) {
		return <LoadErrorView entity="model routers" error={error} onRetry={() => void refetch()} testId="model-routers-load-error" />;
	}

	return (
		<div className="flex min-h-0 flex-col gap-4 overflow-y-auto" data-testid="model-routers-view">
			<PageTitle title={t("title")}>{t("pageDescription")}</PageTitle>

			<RoutingRulesMigrationNotice />

			{/* Toolbar: search on the left, actions on the right, as the projects list lays it out. */}
			<div className="flex flex-wrap items-center gap-3">
				<div className="relative max-w-sm flex-1">
					<Search className="text-muted-foreground absolute top-1/2 left-3 h-4 w-4 -translate-y-1/2" />
					<Input
						aria-label={tc("searchEntities", { entity })}
						placeholder={tc("searchEntities", { entity })}
						value={search}
						onChange={(event) => void setSearch(event.target.value || null)}
						className="pl-9"
						data-testid="model-routers-search-input"
					/>
				</div>
				<Select value={status} onValueChange={(value) => void setStatus(value === "all" ? null : (value as StatusFilter))}>
					<SelectTrigger className="w-[150px]" aria-label={t("statusFilterAria")} data-testid="model-routers-status-filter">
						<SelectValue />
					</SelectTrigger>
					<SelectContent className="shadow-none">
						<SelectItem value="all">{t("statusAll")}</SelectItem>
						<SelectItem value="enabled">{t("statusEnabled")}</SelectItem>
						<SelectItem value="disabled">{t("statusDisabled")}</SelectItem>
					</SelectContent>
				</Select>
				<div className="flex items-center gap-2 sm:ml-auto">
					{/* The label is hidden below sm, so the name is carried on the control itself. */}
					<Button asChild variant="outline" className="h-9 gap-2" data-testid="model-routers-tree-button">
						<Link to="/workspace/model-routers/tree" aria-label={trouting("viewTreeAria")}>
							<GitBranch className="size-4" />
							<span className="hidden sm:inline">{trouting("viewTree")}</span>
						</Link>
					</Button>
					{canCreate && (
						<Button type="button" className="h-9" onClick={onCreate} data-testid="model-router-create-button">
							<Plus className="size-4" />
							{t("newRouter")}
						</Button>
					)}
				</div>
			</div>

			<div className="overflow-hidden rounded-sm border">
				{/* Laid out fixed with a width per column, as the projects table is: the content
				    columns share the width, and the switch sits in a narrow Enabled column beside the actions. */}
				<Table containerClassName="h-full overflow-auto" className="w-full min-w-[1100px] table-fixed">
					<TableHeader className="bg-muted sticky top-0 z-10">
						<TableRow className="bg-muted/50">
							<TableHead className="w-[24%] font-semibold">{t("columnName")}</TableHead>
							<TableHead className="w-[21%] font-semibold">{t("columnType")}</TableHead>
							<TableHead className="w-[22%] font-semibold">{trouting("targets")}</TableHead>
							<TableHead className="w-[11%] font-semibold">{trouting("scope")}</TableHead>
							<TableHead className="w-[8%] text-right font-semibold">{trouting("priority")}</TableHead>
							<TableHead className="w-[80px] font-semibold">{t("columnEnabled")}</TableHead>
							<TableHead className={`bg-muted sticky right-0 z-30 w-[56px] text-right font-semibold ${PIN_SHADOW_RIGHT}`} />
						</TableRow>
					</TableHeader>
					<TableBody>
						{isLoading ? (
							<TableRow>
								<TableCell colSpan={7} className="h-10">
									<div className="bg-muted h-2 w-32 animate-pulse rounded" />
								</TableCell>
							</TableRow>
						) : routers.length === 0 && !filtered ? (
							<TableRow>
								<TableCell colSpan={7} className="h-24 text-center" data-testid="model-routers-empty">
									<p className="text-sm font-medium">{t("emptyTitle")}</p>
									<p className="text-muted-foreground text-sm">{t("emptyDescription")}</p>
								</TableCell>
							</TableRow>
						) : routers.length === 0 ? (
							<TableRow>
								<TableCell colSpan={7} className="text-muted-foreground h-24 text-center text-sm" data-testid="model-routers-no-match">
									{tc("noMatchingEntities", { entity })}
								</TableCell>
							</TableRow>
						) : (
							routers.map((router) => {
								const classifier = classifierSummary(router, tcpx);
								return (
									<TableRow
										key={router.id}
										className="group hover:bg-muted/50 cursor-pointer transition-colors"
										onClick={() => onOpenRouter(router.id)}
										data-testid={`model-router-row-${router.id}`}
									>
										<TableCell className="font-medium">
											<div className="flex flex-col gap-1">
												<div className="flex min-w-0 items-center gap-2">
													<span className="max-w-xs truncate">{router.name}</span>
													{router.migrated_from_routing_rules && (
														<PageTagBadge
															tag={{
																label: t("migrated"),
																title: t("migratedHint"),
																"data-testid": `model-router-row-${router.id}-migrated`,
															}}
														/>
													)}
												</div>
												{router.description && (
													<span className="text-muted-foreground max-w-md truncate text-xs">{router.description}</span>
												)}
											</div>
										</TableCell>
										<TableCell data-testid={`model-router-row-${router.id}-type`}>
											<div className="flex min-w-0 flex-col gap-0.5">
												<span>
													{isConditionalRouter(router) ? t("mode.conditional.title") : t("typeClassifier", { classifier: classifier.name })}
												</span>
												<RouterCondition router={router} />
											</div>
										</TableCell>
										<TableCell>
											<RouterTargets router={router} />
										</TableCell>
										<TableCell>
											<Badge variant="secondary">{getScopeLabel(router.routing.scope)}</Badge>
										</TableCell>
										<TableCell className="text-right">
											<Badge variant="secondary" className="font-mono tabular-nums">
												{router.routing.priority}
											</Badge>
										</TableCell>
										<TableCell onClick={(event) => event.stopPropagation()}>
											<RouterEnabledSwitch router={router} disabled={!canUpdate} />
										</TableCell>
										<TableCell
											className={`group-hover:bg-muted dark:bg-card dark:group-hover:bg-muted sticky right-0 z-20 bg-white text-right ${PIN_SHADOW_RIGHT}`}
											onClick={(event) => event.stopPropagation()}
										>
											<div className="flex items-center justify-center">
												<RowActionsMenu
													id={router.id}
													testIdPrefix="model-router"
													ariaLabel={t("actionsAria", { name: router.name })}
													canUpdate={canUpdate}
													canDelete={canDelete}
													onEdit={() => setEditing(router)}
													onDelete={() => setDeleting(router)}
												/>
											</div>
										</TableCell>
									</TableRow>
								);
							})
						)}
					</TableBody>
				</Table>
			</div>

			{totalCount > 0 && (
				<div className="flex shrink-0 items-center justify-between text-xs" data-testid="model-routers-pagination">
					<div className="text-muted-foreground flex items-center gap-2">
						{tm("virtualKeys.rangeOf", {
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
							data-testid="model-routers-pagination-prev-btn"
							aria-label={tm("virtualKeys.previousPage")}
						>
							<ChevronLeft className="size-3" />
						</Button>
						<div className="flex items-center gap-1">
							<span>{tm("virtualKeys.page")}</span>
							<span>{Math.floor(offset / PAGE_SIZE) + 1}</span>
							<span>{tm("virtualKeys.pageOf", { total: Math.ceil(totalCount / PAGE_SIZE) })}</span>
						</div>
						<Button
							variant="ghost"
							size="sm"
							onClick={() => setOffset(offset + PAGE_SIZE)}
							disabled={offset + PAGE_SIZE >= totalCount}
							data-testid="model-routers-pagination-next-btn"
							aria-label={tm("virtualKeys.nextPage")}
						>
							<ChevronRight className="size-3" />
						</Button>
					</div>
				</div>
			)}

			{editing && <RouterSheet key={editing.id} router={editing} canUpdate={canUpdate} onClose={() => setEditing(null)} />}
			<DeleteConfirmDialog
				open={deleting !== null}
				onOpenChange={(open) => !open && setDeleting(null)}
				title={t("deleteTitle", { name: deleting?.name ?? "" })}
				description={t("deleteDescription")}
				isDeleting={isDeleting}
				onConfirm={confirmDelete}
			/>
		</div>
	);
}