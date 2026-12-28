import PageTitle from "@/components/pageTitle";
import { DisabledReason, DisabledReasonMenuItem } from "@/components/ui/disabledReason";
import { actionDisabledReason } from "@/lib/utils/governance";
import {
	AlertDialog,
	AlertDialogAction,
	AlertDialogCancel,
	AlertDialogContent,
	AlertDialogDescription,
	AlertDialogFooter,
	AlertDialogHeader,
	AlertDialogTitle,
} from "@/components/ui/alertDialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdownMenu";
import { Input } from "@/components/ui/input";
import { Progress } from "@/components/ui/progress";
import { ProviderSelector } from "@/components/ui/providerSelector";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import { NEAR_LIMIT_PERCENT, resetDurationLabels, supportsCalendarAlignment } from "@/lib/constants/governance";
import { ProviderIconType, RenderProviderIcon } from "@/lib/constants/icons";
import { ProviderLabels, ProviderName } from "@/lib/constants/logs";
import { getModelLimitScope, getModelLimitScopes } from "@/lib/registries/modelLimitScopes";
import { getErrorMessage, useDeleteModelConfigMutation, useGetModelConfigQuery } from "@/lib/store";
import { ModelConfig } from "@/lib/types/governance";
import { cn } from "@/lib/utils";
import { formatCurrency } from "@/lib/utils/governance";
import { getScopeLabel } from "@/lib/utils/labels";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { ArrowUpRight, ChevronLeft, ChevronRight, Edit, MoreHorizontal, Plus, Search, Trash2 } from "lucide-react";
import { useQueryState } from "nuqs";
import { useEffect, useMemo, useState } from "react";
import { toast } from "sonner";
import { LimitHoldersSummary } from "./limitHoldersSummary";
import ModelLimitSheet from "./modelLimitSheet";
import { ModelLimitsEmptyState } from "./modelLimitsEmptyState";
// Side-effect import: pull in downstream scope registrations (enterprise
// "user" deep-link, etc.). No-op for OSS builds.
import { PIN_SHADOW_RIGHT } from "@/components/table/columnPinning";
import "@enterprise/lib/registrations/modelLimitScopes";
import { useNavigate } from "@tanstack/react-router";
import { useTranslation } from "react-i18next";
import { useActionParam } from "@/hooks/useActionParam";
import { getLocale } from "@/lib/i18n";

// Helper to format reset duration for display
const formatResetDuration = (duration: string) => {
	return resetDurationLabels[duration] || duration;
};

const toTestIdPart = (value: string) =>
	value
		.toLowerCase()
		.replace(/[^a-z0-9]+/g, "-")
		.replace(/^-|-$/g, "");

function ModelLimitActionsMenu({
	config,
	hasUpdateAccess,
	hasDeleteAccess,
	onEdit,
	onDelete,
	onOpenOwner,
}: {
	config: ModelConfig;
	hasUpdateAccess: boolean;
	hasDeleteAccess: boolean;
	onEdit: (config: ModelConfig) => void;
	onDelete: (configId: string) => void;
	onOpenOwner: (config: ModelConfig) => void;
}) {
	const { t } = useTranslation("models");
	const { t: tc } = useTranslation("common");
	const [isOpen, setIsOpen] = useState(false);
	const scope = getModelLimitScope(config.scope ?? "global");

	return (
		<DropdownMenu open={isOpen} onOpenChange={setIsOpen}>
			<DropdownMenuTrigger asChild onClick={(e) => e.stopPropagation()}>
				<Button
					variant="ghost"
					size="icon"
					className="h-8 w-8"
					aria-label={t("modelLimits.actionsAria", { name: config.model_name })}
					data-testid={`model-limit-button-actions-${toTestIdPart(config.model_name)}-${toTestIdPart(config.provider || "all")}`}
				>
					<MoreHorizontal className="h-4 w-4" />
				</Button>
			</DropdownMenuTrigger>
			<DropdownMenuContent align="end">
				{scope?.readOnly ? (
					<DropdownMenuItem
						className="cursor-pointer"
						data-testid={`model-limit-button-open-owner-${config.id}`}
						onSelect={() => onOpenOwner(config)}
					>
						<ArrowUpRight className="h-4 w-4" />
						{t("modelLimits.openOwner", { scope: scope.label })}
					</DropdownMenuItem>
				) : (
					<>
						<DisabledReasonMenuItem
							reason={actionDisabledReason(hasUpdateAccess, "edit", "model limits")}
							className="cursor-pointer"
							data-testid={`model-limit-button-edit-${toTestIdPart(config.model_name)}-${toTestIdPart(config.provider || "all")}`}
							onSelect={(e) => {
								e.preventDefault();
								onEdit(config);
								setIsOpen(false);
							}}
						>
							<Edit className="h-4 w-4" />
							{tc("edit")}
						</DisabledReasonMenuItem>
						<DisabledReasonMenuItem
							reason={actionDisabledReason(hasDeleteAccess, "delete", "model limits")}
							variant="destructive"
							className="cursor-pointer"
							data-testid={`model-limit-button-delete-${toTestIdPart(config.model_name)}-${toTestIdPart(config.provider || "all")}`}
							onSelect={(e) => {
								e.preventDefault();
								onDelete(config.id);
								setIsOpen(false);
							}}
						>
							<Trash2 className="h-4 w-4" />
							{tc("delete")}
						</DisabledReasonMenuItem>
					</>
				)}
			</DropdownMenuContent>
		</DropdownMenu>
	);
}

// The filter spells "no provider filter" as a sentinel, since the control needs a value to
// show for it. Module level so its identity is stable across renders.
const ALL_PROVIDERS_VALUE = "all";

interface ModelLimitsTableProps {
	modelConfigs: ModelConfig[];
	totalCount: number;
	search: string;
	debouncedSearch: string;
	onSearchChange: (value: string) => void;
	scope: string;
	onScopeChange: (value: string) => void;
	provider: string;
	onProviderChange: (value: string) => void;
	offset: number;
	limit: number;
	onOffsetChange: (offset: number) => void;
	isLoading?: boolean;
}

export default function ModelLimitsTable({
	modelConfigs,
	totalCount,
	search,
	debouncedSearch,
	onSearchChange,
	scope,
	onScopeChange,
	provider,
	onProviderChange,
	offset,
	limit,
	onOffsetChange,
	isLoading = false,
}: ModelLimitsTableProps) {
	const { t } = useTranslation("models");
	const allProvidersOption = useMemo(() => ({ value: ALL_PROVIDERS_VALUE, label: t("modelLimits.allProviders") }), [t]);
	const { t: tc } = useTranslation("common");
	const navigate = useNavigate();
	// The edit sheet is driven entirely by the URL: /workspace/model-limits?edit=<model-config-id>.
	// Clicking Edit writes the param, closing it clears the param — so the open
	// sheet is always shareable/refreshable, and back/forward behave sanely.
	const [editParam, setEditParam] = useQueryState("edit");
	const [isCreatingModelLimit, setIsCreatingModelLimit] = useState(false);
	const [deleteModelConfigId, setDeleteModelConfigId] = useState<string | null>(null);

	const editingModelConfigId = editParam?.trim() || null;

	// Prefer the row from props so it stays in sync with RTK cache updates
	const editingModelConfigInList = useMemo(
		() => (editingModelConfigId ? (modelConfigs.find((mc) => mc.id === editingModelConfigId) ?? null) : null),
		[editingModelConfigId, modelConfigs],
	);

	// The linked config may not be on the current page/filter, so fetch it by id as a fallback.
	const needsEditFetch = !!editingModelConfigId && !editingModelConfigInList;
	const {
		data: fetchedModelConfigData,
		error: fetchedModelConfigError,
		isLoading: isFetchingEditingModelConfig,
	} = useGetModelConfigQuery(editingModelConfigId ?? "", { skip: !needsEditFetch });
	const editingModelConfig = editingModelConfigInList ?? (needsEditFetch ? (fetchedModelConfigData?.model_config ?? null) : null);

	// Param pointed at a model limit that no longer exists (or isn't readable).
	useEffect(() => {
		if (!fetchedModelConfigError) return;
		toast.error(t("modelLimits.failedLoadOne", { message: getErrorMessage(fetchedModelConfigError) }));
		void setEditParam(null);
	}, [fetchedModelConfigError, setEditParam]);

	// Don't flash the sheet in "create" mode while a linked config is loading.
	const isResolvingEditParam = needsEditFetch && (isFetchingEditingModelConfig || (!editingModelConfig && !fetchedModelConfigError));
	// A linked limit that is set with its owner has no form to open.
	const isEditingReadOnly = getModelLimitScope(editingModelConfig?.scope ?? "global")?.readOnly === true;
	const isSheetOpen = (isCreatingModelLimit || (!!editingModelConfigId && !isEditingReadOnly)) && !isResolvingEditParam;

	const deletingModelConfig = useMemo(
		() => (deleteModelConfigId ? (modelConfigs.find((mc) => mc.id === deleteModelConfigId) ?? null) : null),
		[deleteModelConfigId, modelConfigs],
	);

	const hasCreateAccess = useRbac(RbacResource.Governance, RbacOperation.Create);
	const hasUpdateAccess = useRbac(RbacResource.Governance, RbacOperation.Update);
	const hasDeleteAccess = useRbac(RbacResource.Governance, RbacOperation.Delete);

	const [deleteModelConfig, { isLoading: isDeleting }] = useDeleteModelConfigMutation();

	const handleDelete = async (id: string) => {
		try {
			await deleteModelConfig(id).unwrap();
			toast.success(t("modelLimits.deletedSuccess"));
			setDeleteModelConfigId(null);
		} catch (error) {
			toast.error(getErrorMessage(error));
		}
	};

	const handleAddModelLimit = () => {
		void setEditParam(null);
		setIsCreatingModelLimit(true);
	};
	useActionParam("create", handleAddModelLimit, { isOpen: isCreatingModelLimit, enabled: hasCreateAccess });

	const handleEditModelLimit = (config: ModelConfig) => {
		setIsCreatingModelLimit(false);
		void setEditParam(config.id);
	};

	const openScopeTarget = (config: ModelConfig) => {
		if (!config.scope_id) return;
		const target = getModelLimitScope(config.scope ?? "global")?.buildDeepLink?.(config.scope_id, config.scope_name);
		if (target) navigate(target as never);
	};

	const closeModelLimitSheet = () => {
		setIsCreatingModelLimit(false);
		void setEditParam(null);
	};

	const hasActiveFilters = debouncedSearch || scope || provider;

	// Rendered on the empty branch too, not just the populated one: PageTitle
	// draws nothing inline, and leaving it out drops the topbar to the
	// route-derived fallback, which for this route reads "Model Limits".
	const pageTitle = <PageTitle title={t("modelLimits.title")}>{t("modelLimits.titleDescription")}</PageTitle>;

	// True empty state: no model limits at all (not just filtered to zero).
	// Suppress while the initial load is in flight so we don't flash the empty
	// state before the API responds.
	if (totalCount === 0 && !hasActiveFilters && !isLoading) {
		return (
			<>
				{pageTitle}
				{isSheetOpen && <ModelLimitSheet modelConfig={editingModelConfig} onSave={closeModelLimitSheet} onCancel={closeModelLimitSheet} />}
				<ModelLimitsEmptyState onAddClick={handleAddModelLimit} canCreate={hasCreateAccess} />
			</>
		);
	}

	return (
		<>
			{isSheetOpen && <ModelLimitSheet modelConfig={editingModelConfig} onSave={closeModelLimitSheet} onCancel={closeModelLimitSheet} />}
			<AlertDialog open={!!deletingModelConfig} onOpenChange={(open) => !open && setDeleteModelConfigId(null)}>
				<AlertDialogContent>
					<AlertDialogHeader>
						<AlertDialogTitle>{t("modelLimits.deleteTitle")}</AlertDialogTitle>
						<AlertDialogDescription>
							{t("modelLimits.deleteDescription", {
								name:
									deletingModelConfig?.model_name && deletingModelConfig.model_name.length > 30
										? `${deletingModelConfig.model_name.slice(0, 30)}...`
										: deletingModelConfig?.model_name,
							})}
						</AlertDialogDescription>
					</AlertDialogHeader>
					<AlertDialogFooter>
						<AlertDialogCancel>{tc("cancel")}</AlertDialogCancel>
						<AlertDialogAction
							onClick={() => deletingModelConfig && handleDelete(deletingModelConfig.id)}
							disabled={isDeleting}
							className="bg-red-600 hover:bg-red-700"
						>
							{isDeleting ? t("modelLimits.deleting") : tc("delete")}
						</AlertDialogAction>
					</AlertDialogFooter>
				</AlertDialogContent>
			</AlertDialog>

			<div className="flex flex-col overflow-y-auto">
				{/* Toolbar: Search + Filters + Actions */}
				<div className="mb-4 flex flex-wrap items-center gap-3">
					{pageTitle}
					<div className="relative min-w-[220px] flex-1">
						<Search className="text-muted-foreground absolute top-1/2 left-3 h-4 w-4 -translate-y-1/2" />
						<Input
							aria-label={t("modelLimits.searchAria")}
							placeholder={t("modelLimits.searchByModelName")}
							value={search}
							onChange={(e) => onSearchChange(e.target.value)}
							className="pl-9"
							data-testid="model-limits-search-input"
						/>
					</div>

					<Select value={scope || "all"} onValueChange={(v) => onScopeChange(v === "all" ? "" : v)}>
						<SelectTrigger className="w-[160px]" aria-label={t("modelLimits.filterScopeAria")} data-testid="model-limits-filter-scope">
							<SelectValue placeholder={t("modelLimits.allScopes")} />
						</SelectTrigger>
						<SelectContent>
							<SelectItem value="all">{t("modelLimits.allScopes")}</SelectItem>
							{getModelLimitScopes().map((o) => (
								<SelectItem key={o.value} value={o.value}>
									{o.label}
								</SelectItem>
							))}
						</SelectContent>
					</Select>

					<ProviderSelector
						ariaLabel={t("modelLimits.filterProviderAria")}
						data-testid="model-limits-filter-provider"
						className="h-9 w-[160px]"
						size="sm"
						allOption={allProvidersOption}
						value={provider || ALL_PROVIDERS_VALUE}
						onChange={(v: string) => onProviderChange(v === ALL_PROVIDERS_VALUE ? "" : v)}
					/>

					{hasActiveFilters && (
						<Button
							variant="ghost"
							onClick={() => {
								onSearchChange("");
								onScopeChange("");
								onProviderChange("");
							}}
							className="h-9"
							data-testid="model-limits-filter-clear"
						>
							{t("modelLimits.clearFilters")}
						</Button>
					)}

					<DisabledReason reason={actionDisabledReason(hasCreateAccess, "create", "model limits")} className="ml-auto">
						<Button
							className="ml-auto h-9"
							onClick={handleAddModelLimit}
							disabled={!hasCreateAccess}
							data-testid="model-limits-button-create"
						>
							<Plus className="h-4 w-4" />
							{t("modelLimits.addLimit")}
						</Button>
					</DisabledReason>
				</div>

				<div className="mb-2 overflow-hidden rounded-sm border" data-testid="model-limits-table">
					<Table containerClassName="h-full overflow-auto">
						<TableHeader className="bg-muted sticky top-0 z-10">
							<TableRow className="hover:bg-transparent">
								<TableHead className="font-medium">{t("modelLimits.model")}</TableHead>
								<TableHead className="font-medium">{t("modelLimits.provider")}</TableHead>
								<TableHead className="font-medium">{t("modelLimits.scope")}</TableHead>
								<TableHead className="font-medium">{t("modelLimits.scopeTarget")}</TableHead>
								<TableHead className="font-medium">{t("modelLimits.budget")}</TableHead>
								<TableHead className="font-medium">{t("modelLimits.rateLimit")}</TableHead>
								<TableHead className={`bg-muted sticky right-0 z-30 w-[50px] text-right ${PIN_SHADOW_RIGHT}`}></TableHead>
							</TableRow>
						</TableHeader>
						<TableBody>
							{modelConfigs.length === 0 ? (
								<TableRow>
									<TableCell colSpan={7} className="h-24 text-center">
										<span className="text-muted-foreground text-sm">
											{isLoading ? t("modelLimits.loading") : t("modelLimits.noMatching")}
										</span>
									</TableCell>
								</TableRow>
							) : (
								modelConfigs.map((config) => {
									// Model configs can own multiple budgets; show all (like the VK table).
									const budgets = config.budgets ?? (config.budget ? [config.budget] : []);
									const isBudgetExhausted = budgets.some((b) => b.max_limit > 0 && b.current_usage >= b.max_limit);
									const isRateLimitExhausted =
										(config.rate_limit?.token_max_limit &&
											config.rate_limit.token_max_limit > 0 &&
											config.rate_limit.token_current_usage >= config.rate_limit.token_max_limit) ||
										(config.rate_limit?.request_max_limit &&
											config.rate_limit.request_max_limit > 0 &&
											config.rate_limit.request_current_usage >= config.rate_limit.request_max_limit);
									const isPerHolder = getModelLimitScope(config.scope ?? "global")?.readOnly === true;
									const isExhausted = !isPerHolder && (isBudgetExhausted || isRateLimitExhausted);

									// Compute safe percentages to avoid division by zero
									const tokenPercentage =
										config.rate_limit?.token_max_limit && config.rate_limit.token_max_limit > 0
											? Math.min((config.rate_limit.token_current_usage / config.rate_limit.token_max_limit) * 100, 100)
											: 0;
									const requestPercentage =
										config.rate_limit?.request_max_limit && config.rate_limit.request_max_limit > 0
											? Math.min((config.rate_limit.request_current_usage / config.rate_limit.request_max_limit) * 100, 100)
											: 0;

									return (
										<TableRow
											key={config.id}
											data-testid={`model-limit-row-${toTestIdPart(config.model_name)}-${toTestIdPart(config.provider || "all")}`}
											className={cn("group transition-colors", isExhausted && "bg-red-500/5 hover:bg-red-500/10")}
										>
											<TableCell className="max-w-[280px] py-4">
												<div className="flex flex-col gap-2">
													<span className="truncate font-mono text-sm font-medium">
														{config.model_name === "*" ? t("modelLimits.allModels") : config.model_name}
													</span>
													{isExhausted && (
														<Badge variant="destructive" className="w-fit text-xs">
															{t("modelLimits.limitReached")}
														</Badge>
													)}
												</div>
											</TableCell>
											<TableCell>
												{config.provider ? (
													<div className="flex items-center gap-2">
														<RenderProviderIcon provider={config.provider as ProviderIconType} size="sm" className="h-4 w-4" />
														<span className="text-sm">{ProviderLabels[config.provider as ProviderName] || config.provider}</span>
													</div>
												) : (
													<span className="text-muted-foreground text-sm">{t("modelLimits.allProviders")}</span>
												)}
											</TableCell>
											<TableCell>
												<Badge variant="secondary">{getScopeLabel(config.scope ?? "global")}</Badge>
											</TableCell>
											<TableCell>
												<div className="flex flex-col items-start gap-1">
													{config.scope !== "global" && config.scope_id && config.scope_name ? (
														<TooltipProvider>
															<Tooltip>
																<TooltipTrigger asChild>
																	<Badge
																		variant="secondary"
																		className={cn(
																			"flex max-w-[160px] items-center gap-1",
																			getModelLimitScope(config.scope ?? "global")?.buildDeepLink && "cursor-pointer hover:opacity-80",
																		)}
																		data-testid={`model-limit-scope-target-${config.scope_id}`}
																		onClick={() => openScopeTarget(config)}
																	>
																		<span className="truncate">{config.scope_name}</span>
																		{getModelLimitScope(config.scope ?? "global")?.buildDeepLink && (
																			<ArrowUpRight className="h-3 w-3 shrink-0" />
																		)}
																	</Badge>
																</TooltipTrigger>
																<TooltipContent className="max-w-[320px] break-all">{config.scope_name}</TooltipContent>
															</Tooltip>
														</TooltipProvider>
													) : (
														<span className="text-muted-foreground text-sm">-</span>
													)}
													{config.holders && <LimitHoldersSummary holders={config.holders} testId={`model-limit-holders-${config.id}`} />}
												</div>
											</TableCell>
											<TableCell className="min-w-[180px]">
												{budgets.length > 0 ? (
													<div className="flex flex-col gap-1">
														{budgets.map((b, idx) => (
															<div key={b.id ?? idx} className="flex flex-col">
																<span
																	className={cn("font-mono text-sm", b.max_limit > 0 && b.current_usage >= b.max_limit && "text-red-400")}
																>
																	{/* Each holder of a read-only scope's limit has usage of its own, so the row shows the cap. */}
																	{isPerHolder
																		? formatCurrency(b.max_limit)
																		: `${formatCurrency(b.current_usage)} / ${formatCurrency(b.max_limit)}`}
																</span>
																<span className="text-muted-foreground text-xs">
																	{t("modelLimits.resets", { period: formatResetDuration(b.reset_duration) })}
																	{config.calendar_aligned &&
																		supportsCalendarAlignment(b.reset_duration) &&
																		t("virtualKeys.calendarSuffix")}
																</span>
															</div>
														))}
													</div>
												) : (
													<span className="text-muted-foreground text-sm">-</span>
												)}
											</TableCell>
											<TableCell className="min-w-[180px]">
												{config.rate_limit ? (
													<div className="space-y-2.5">
														{config.rate_limit.token_max_limit && (
															<TooltipProvider>
																<Tooltip>
																	<TooltipTrigger asChild>
																		<div className="space-y-1.5">
																			<div className="flex items-center justify-between gap-4 text-xs">
																				<span className="font-medium">
																					{t("modelLimits.tokensCount", {
																						value: config.rate_limit.token_max_limit.toLocaleString(getLocale()),
																					})}
																				</span>
																				<span className="text-muted-foreground">
																					{formatResetDuration(config.rate_limit.token_reset_duration || "1h")}
																					{config.calendar_aligned &&
																						supportsCalendarAlignment(config.rate_limit.token_reset_duration || "1h") &&
																						t("virtualKeys.calendarSuffix")}
																				</span>
																			</div>
																			{!isPerHolder && (
																				<Progress
																					aria-label={t("modelLimits.tokenUsageAria")}
																					value={tokenPercentage}
																					className={cn(
																						"bg-muted/70 dark:bg-muted/30 h-1",
																						config.rate_limit.token_current_usage >= config.rate_limit.token_max_limit
																							? "[&>div]:bg-red-500/70"
																							: tokenPercentage > NEAR_LIMIT_PERCENT
																								? "[&>div]:bg-amber-500/70"
																								: "[&>div]:bg-emerald-500/70",
																					)}
																				/>
																			)}
																		</div>
																	</TooltipTrigger>
																	<TooltipContent>
																		{!isPerHolder && (
																			<p className="font-medium">
																				{t("modelLimits.usageTokens", {
																					used: config.rate_limit.token_current_usage.toLocaleString(getLocale()),
																					max: config.rate_limit.token_max_limit.toLocaleString(getLocale()),
																				})}
																			</p>
																		)}
																		<p className="text-primary-foreground/80 text-xs">
																			{t("modelLimits.resets", {
																				period: formatResetDuration(config.rate_limit.token_reset_duration || "1h"),
																			})}
																			{config.calendar_aligned &&
																				supportsCalendarAlignment(config.rate_limit.token_reset_duration || "1h") &&
																				t("virtualKeys.calendarSuffix")}
																		</p>
																	</TooltipContent>
																</Tooltip>
															</TooltipProvider>
														)}
														{config.rate_limit.request_max_limit && (
															<TooltipProvider>
																<Tooltip>
																	<TooltipTrigger asChild>
																		<div className="space-y-1.5">
																			<div className="flex items-center justify-between gap-4 text-xs">
																				<span className="font-medium">
																					{t("modelLimits.reqCount", {
																						value: config.rate_limit.request_max_limit.toLocaleString(getLocale()),
																					})}
																				</span>
																				<span className="text-muted-foreground">
																					{formatResetDuration(config.rate_limit.request_reset_duration || "1h")}
																					{config.calendar_aligned &&
																						supportsCalendarAlignment(config.rate_limit.request_reset_duration || "1h") &&
																						t("virtualKeys.calendarSuffix")}
																				</span>
																			</div>
																			{!isPerHolder && (
																				<Progress
																					aria-label={t("modelLimits.requestUsageAria")}
																					value={requestPercentage}
																					className={cn(
																						"bg-muted/70 dark:bg-muted/30 h-1",
																						config.rate_limit.request_current_usage >= config.rate_limit.request_max_limit
																							? "[&>div]:bg-red-500/70"
																							: requestPercentage > NEAR_LIMIT_PERCENT
																								? "[&>div]:bg-amber-500/70"
																								: "[&>div]:bg-emerald-500/70",
																					)}
																				/>
																			)}
																		</div>
																	</TooltipTrigger>
																	<TooltipContent>
																		{!isPerHolder && (
																			<p className="font-medium">
																				{t("modelLimits.usageRequests", {
																					used: config.rate_limit.request_current_usage.toLocaleString(getLocale()),
																					max: config.rate_limit.request_max_limit.toLocaleString(getLocale()),
																				})}
																			</p>
																		)}
																		<p className="text-primary-foreground/80 text-xs">
																			{t("modelLimits.resets", {
																				period: formatResetDuration(config.rate_limit.request_reset_duration || "1h"),
																			})}
																			{config.calendar_aligned &&
																				supportsCalendarAlignment(config.rate_limit.request_reset_duration || "1h") &&
																				t("virtualKeys.calendarSuffix")}
																		</p>
																	</TooltipContent>
																</Tooltip>
															</TooltipProvider>
														)}
													</div>
												) : (
													<span className="text-muted-foreground text-sm">-</span>
												)}
											</TableCell>
											<TableCell
												className={cn(
													"group-hover:bg-muted dark:bg-card dark:group-hover:bg-muted sticky right-0 z-20 bg-white text-right",
													PIN_SHADOW_RIGHT,
												)}
												onClick={(e) => e.stopPropagation()}
											>
												<div className="flex items-center justify-center">
													<ModelLimitActionsMenu
														config={config}
														hasUpdateAccess={hasUpdateAccess}
														hasDeleteAccess={hasDeleteAccess}
														onEdit={handleEditModelLimit}
														onDelete={setDeleteModelConfigId}
														onOpenOwner={openScopeTarget}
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

				{/* Pagination */}
				{totalCount > 0 && (
					<div className="flex shrink-0 items-center justify-between text-xs" data-testid="pagination">
						<div className="text-muted-foreground flex items-center gap-2">
							{t("virtualKeys.rangeOf", {
								from: (offset + 1).toLocaleString(getLocale()),
								to: Math.min(offset + limit, totalCount).toLocaleString(getLocale()),
								total: totalCount.toLocaleString(getLocale()),
							})}
						</div>

						<div className="flex items-center gap-2">
							<Button
								variant="ghost"
								size="sm"
								onClick={() => onOffsetChange(Math.max(0, offset - limit))}
								disabled={offset === 0}
								data-testid="model-limits-pagination-prev-btn"
								aria-label={t("virtualKeys.previousPage")}
							>
								<ChevronLeft className="size-3" />
							</Button>

							<div className="flex items-center gap-1">
								<span>{t("virtualKeys.page")}</span>
								<span>{Math.floor(offset / limit) + 1}</span>
								<span>{t("virtualKeys.pageOf", { total: Math.ceil(totalCount / limit) })}</span>
							</div>

							<Button
								variant="ghost"
								size="sm"
								onClick={() => onOffsetChange(offset + limit)}
								disabled={offset + limit >= totalCount}
								data-testid="model-limits-pagination-next-btn"
								aria-label={t("virtualKeys.nextPage")}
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