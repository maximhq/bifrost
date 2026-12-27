import { VirtualKeySelector } from "@/components/entitySelectors/virtualKeySelector";
import FullPageLoader from "@/components/fullPageLoader";
import PageTitle from "@/components/pageTitle";
import { PIN_SHADOW_RIGHT } from "@/components/table/columnPinning";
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
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { useDebouncedValue } from "@/hooks/useDebounce";
import { ProviderIconType, RenderProviderIcon } from "@/lib/constants/icons";
import { getProviderLabel } from "@/lib/constants/logs";
import { getErrorMessage, useDeletePricingOverrideMutation, useGetPricingOverridesQuery, useGetProvidersQuery } from "@/lib/store";
import { useGetAllKeysQuery } from "@/lib/store/apis/providersApi";
import { PricingOverride, PricingOverrideScopeKind } from "@/lib/types/governance";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib/contexts/rbacContext";
import { useLocation } from "@tanstack/react-router";
import { ChevronLeft, ChevronRight, Copy, Edit, MoreHorizontal, Plus, Search, Trash2 } from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";
import PricingOverrideSheet from "./pricingOverrideSheet";
import { PricingOverridesEmptyState } from "./pricingOverridesEmptyState";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";
import { getLocale } from "@/lib/i18n";

function PricingOverrideActionsMenu({
	row,
	onEdit,
	onDuplicate,
	onDelete,
}: {
	row: PricingOverride;
	// Each is left out when the viewer lacks the permission for it; with none of them
	// the menu has nothing to offer and is not rendered at all.
	onEdit?: (row: PricingOverride) => void;
	onDuplicate?: (row: PricingOverride) => void;
	onDelete?: (row: PricingOverride) => void;
}) {
	const { t } = useTranslation("models");
	const { t: tc } = useTranslation("common");
	const [isOpen, setIsOpen] = useState(false);

	if (!onEdit && !onDuplicate && !onDelete) {
		return null;
	}

	return (
		<DropdownMenu open={isOpen} onOpenChange={setIsOpen}>
			<DropdownMenuTrigger asChild onClick={(event) => event.stopPropagation()}>
				<Button
					variant="ghost"
					size="icon"
					className="h-8 w-8"
					aria-label={t("customPricing.actionsAria", { name: row.name || row.id })}
					data-testid={`pricing-override-actions-btn-${row.id}`}
				>
					<MoreHorizontal className="h-4 w-4" />
				</Button>
			</DropdownMenuTrigger>
			<DropdownMenuContent align="end">
				{onEdit && (
					<DropdownMenuItem
						data-testid={`pricing-override-edit-btn-${row.id}`}
						className="cursor-pointer"
						onSelect={(e) => {
							e.preventDefault();
							onEdit(row);
							setIsOpen(false);
						}}
					>
						<Edit className="h-4 w-4" />
						{tc("edit")}
					</DropdownMenuItem>
				)}
				{onDuplicate && (
					<DropdownMenuItem
						data-testid={`pricing-override-duplicate-btn-${row.id}`}
						className="cursor-pointer"
						onSelect={(e) => {
							e.preventDefault();
							onDuplicate(row);
							setIsOpen(false);
						}}
					>
						<Copy className="h-4 w-4" />
						{tc("duplicate")}
					</DropdownMenuItem>
				)}
				{onDelete && (
					<DropdownMenuItem
						data-testid={`pricing-override-delete-btn-${row.id}`}
						variant="destructive"
						className="cursor-pointer"
						onSelect={(e) => {
							e.preventDefault();
							onDelete(row);
							setIsOpen(false);
						}}
					>
						<Trash2 className="h-4 w-4" />
						{tc("delete")}
					</DropdownMenuItem>
				)}
			</DropdownMenuContent>
		</DropdownMenu>
	);
}

type ScopeFilter = "all" | PricingOverrideScopeKind;

function parseScopeKind(value: string | null): ScopeFilter {
	if (
		value === "global" ||
		value === "provider" ||
		value === "provider_key" ||
		value === "virtual_key" ||
		value === "virtual_key_provider" ||
		value === "virtual_key_provider_key" ||
		value === "user" ||
		value === "user_provider" ||
		value === "user_provider_key"
	) {
		return value;
	}
	return "all";
}

// Returns the top-level scope label: "Global", "Virtual Key", or "User".
function scopeLabel(override: PricingOverride, t: TFunction<"models">): string {
	const scopeKind = resolveScopeKind(override);
	if (override.virtual_key_id && scopeKind.startsWith("virtual_key")) {
		return t("customPricing.virtualKey");
	}
	if (override.user_id && scopeKind.startsWith("user")) {
		return t("customPricing.user");
	}
	return t("customPricing.global");
}

// Returns the key label for the override, or "-" when no specific key is scoped.
function keyLabel(override: PricingOverride, keyLabelMap: Map<string, string>, t: TFunction<"models">): string {
	if (!override.provider_key_id) {
		if (!override.provider_id) return "-";
		return t("customPricing.allKeys");
	}
	return keyLabelMap.get(override.provider_key_id) || override.provider_key_id;
}

// Returns the provider label for the override, or "-" if not applicable.
function providerLabel(override: PricingOverride, providerMap: Map<string, string>, keyProviderMap: Map<string, string>): string {
	const scopeKind = resolveScopeKind(override);
	switch (scopeKind) {
		case "provider":
		case "virtual_key_provider":
		case "user_provider":
			return providerMap.get(override.provider_id || "") || override.provider_id || "-";
		case "provider_key":
		case "virtual_key_provider_key":
		case "user_provider_key": {
			const keyID = override.provider_key_id || "";
			return providerMap.get(keyProviderMap.get(keyID) || "") || keyProviderMap.get(keyID) || "-";
		}
		default:
			return "-";
	}
}

function resolveScopeKind(override: PricingOverride): PricingOverrideScopeKind {
	if (
		override.scope_kind === "global" ||
		override.scope_kind === "provider" ||
		override.scope_kind === "provider_key" ||
		override.scope_kind === "virtual_key" ||
		override.scope_kind === "virtual_key_provider" ||
		override.scope_kind === "virtual_key_provider_key" ||
		override.scope_kind === "user" ||
		override.scope_kind === "user_provider" ||
		override.scope_kind === "user_provider_key"
	) {
		return override.scope_kind;
	}
	if (override.virtual_key_id) {
		if (override.provider_key_id) return "virtual_key_provider_key";
		if (override.provider_id) return "virtual_key_provider";
		return "virtual_key";
	}
	if (override.user_id) {
		if (override.provider_key_id) return "user_provider_key";
		if (override.provider_id) return "user_provider";
		return "user";
	}
	if (override.provider_key_id) return "provider_key";
	if (override.provider_id) return "provider";
	return "global";
}

const PAGE_SIZE = 25;

export default function ScopedPricingOverridesView() {
	const { t } = useTranslation("models");
	const { t: tc } = useTranslation("common");
	const location = useLocation();
	const searchParams = useMemo(() => new URLSearchParams(location.searchStr), [location.searchStr]);

	const [scopeKind, setScopeKind] = useState<ScopeFilter>(() => parseScopeKind(searchParams.get("scope_kind")));
	const [userID, setUserID] = useState(() => (searchParams.get("user_id") || "").trim());
	const [virtualKeyID, setVirtualKeyID] = useState(() => (searchParams.get("virtual_key_id") || "").trim());
	const [providerID, setProviderID] = useState(() => (searchParams.get("provider_id") || "").trim());
	const [providerKeyID, setProviderKeyID] = useState(() => (searchParams.get("provider_key_id") || "").trim());

	const [search, setSearch] = useState("");
	const [offset, setOffset] = useState(0);
	const debouncedSearch = useDebouncedValue(search, 300);

	useEffect(() => {
		setScopeKind(parseScopeKind(searchParams.get("scope_kind")));
		setUserID((searchParams.get("user_id") || "").trim());
		setVirtualKeyID((searchParams.get("virtual_key_id") || "").trim());
		setProviderID((searchParams.get("provider_id") || "").trim());
		setProviderKeyID((searchParams.get("provider_key_id") || "").trim());
	}, [searchParams]);

	// Reset to first page when filters or search change
	useEffect(() => {
		setOffset(0);
	}, [scopeKind, userID, virtualKeyID, providerID, providerKeyID, debouncedSearch]);

	const queryArgs = useMemo(
		() => ({
			scopeKind: scopeKind === "all" ? undefined : scopeKind,
			userID: userID || undefined,
			virtualKeyID: virtualKeyID || undefined,
			providerID: providerID || undefined,
			providerKeyID: providerKeyID || undefined,
			limit: PAGE_SIZE,
			offset,
			search: debouncedSearch || undefined,
		}),
		[scopeKind, userID, virtualKeyID, providerID, providerKeyID, offset, debouncedSearch],
	);

	const { data, isLoading, error } = useGetPricingOverridesQuery(queryArgs);
	const hasLoadedOnceRef = useRef(false);
	if (data || error) hasLoadedOnceRef.current = true;

	// Snap offset back when total shrinks past current page
	const totalCount = data?.total_count ?? 0;
	useEffect(() => {
		if (offset < totalCount) return;
		setOffset(totalCount === 0 ? 0 : Math.floor((totalCount - 1) / PAGE_SIZE) * PAGE_SIZE);
	}, [totalCount, offset]);
	const { data: providersData } = useGetProvidersQuery();
	const { data: allKeysData = [] } = useGetAllKeysQuery();
	const [deleteOverride, { isLoading: isDeleting }] = useDeletePricingOverrideMutation();
	// Pricing overrides are part of settings, so a role that may only read settings
	// sees the table and nothing that changes it.
	const hasCreateAccess = useRbac(RbacResource.Settings, RbacOperation.Create);
	const hasUpdateAccess = useRbac(RbacResource.Settings, RbacOperation.Update);
	const hasDeleteAccess = useRbac(RbacResource.Settings, RbacOperation.Delete);

	useEffect(() => {
		if (error) {
			toast.error(t("customPricing.failedLoad"), { description: getErrorMessage(error) });
		}
	}, [error]);

	const [isDrawerOpen, setIsDrawerOpen] = useState(false);
	const [editingOverride, setEditingOverride] = useState<PricingOverride | null>(null);
	const [duplicateSource, setDuplicateSource] = useState<PricingOverride | null>(null);
	const [deleteTarget, setDeleteTarget] = useState<PricingOverride | null>(null);

	const rows = data?.pricing_overrides ?? [];
	const providers = useMemo(() => providersData ?? [], [providersData]);

	const providerMap = useMemo(() => new Map<string, string>(providers.map((provider) => [provider.name, provider.name])), [providers]);
	const providerKeyOptions = useMemo(
		() =>
			allKeysData.map((key) => ({
				id: key.key_id,
				label: key.name || key.key_id,
				providerName: key.provider,
			})),
		[allKeysData],
	);
	const providerKeyProviderMap = useMemo(
		() => new Map<string, string>(providerKeyOptions.map((key) => [key.id, key.providerName])),
		[providerKeyOptions],
	);
	const providerKeyLabelMap = useMemo(
		() => new Map<string, string>(providerKeyOptions.map((key) => [key.id, key.label])),
		[providerKeyOptions],
	);

	const createScopeLock = useMemo(() => {
		if (scopeKind === "all") return undefined;
		return {
			scopeKind,
			userID: userID || undefined,
			virtualKeyID: virtualKeyID || undefined,
			providerID: providerID || undefined,
			providerKeyID: providerKeyID || undefined,
			label: `${scopeKind}${userID || virtualKeyID || providerID || providerKeyID ? " (filtered)" : ""}`,
		};
	}, [scopeKind, userID, virtualKeyID, providerID, providerKeyID]);

	const openCreateDrawer = () => {
		setEditingOverride(null);
		setDuplicateSource(null);
		setIsDrawerOpen(true);
	};

	const openEditDrawer = (override: PricingOverride) => {
		setEditingOverride(override);
		setDuplicateSource(null);
		setIsDrawerOpen(true);
	};

	const openDuplicateDrawer = (override: PricingOverride) => {
		setEditingOverride(null);
		setDuplicateSource(override);
		setIsDrawerOpen(true);
	};

	const handleDeleteConfirm = async () => {
		if (!deleteTarget) return;
		try {
			await deleteOverride(deleteTarget.id).unwrap();
			toast.success(t("customPricing.deletedSuccess"));
			setDeleteTarget(null);
		} catch (deleteError) {
			toast.error(t("customPricing.failedDelete"), { description: getErrorMessage(deleteError) });
		}
	};

	const hasActiveFilters = debouncedSearch || scopeKind !== "all" || userID || virtualKeyID || providerID || providerKeyID;

	// Rendered on every branch below, not just the populated one: PageTitle draws
	// nothing inline, and without it the topbar drops to the route-derived
	// fallback, which for this route reads "Overrides".
	const pageTitle = <PageTitle title={t("customPricing.title")}>{t("customPricing.titleDescription")}</PageTitle>;

	// Without this the table chrome paints first, then swaps to the full-page empty
	// state once the first response resolves to zero rows. Hold a plain loader until
	// then; later filter/page fetches keep the table so the chrome doesn't jump.
	if (isLoading && !hasLoadedOnceRef.current) {
		return (
			<>
				{pageTitle}
				<FullPageLoader />
			</>
		);
	}

	if (!isLoading && !error && totalCount === 0 && !hasActiveFilters) {
		return (
			<>
				{pageTitle}
				<PricingOverridesEmptyState onCreateClick={hasCreateAccess ? openCreateDrawer : undefined} />
				<PricingOverrideSheet
					open={isDrawerOpen}
					onOpenChange={setIsDrawerOpen}
					editingOverride={editingOverride}
					duplicateSource={duplicateSource}
					scopeLock={createScopeLock}
				/>
			</>
		);
	}

	return (
		<div className="flex flex-col overflow-y-auto">
			{/* Search, filters and actions */}
			<div className="mb-4 flex flex-wrap items-center gap-2">
				{pageTitle}
				<div className="relative w-full max-w-sm">
					<Search className="text-muted-foreground absolute top-1/2 left-3 h-4 w-4 -translate-y-1/2" />
					<Input
						aria-label={t("customPricing.searchAria")}
						placeholder={t("customPricing.searchByName")}
						value={search}
						onChange={(e) => setSearch(e.target.value)}
						className="pl-9"
						data-testid="pricing-overrides-search-input"
					/>
				</div>

				<div className="w-56" data-testid="pricing-overrides-virtual-key-filter">
					<VirtualKeySelector
						value={virtualKeyID}
						onChange={setVirtualKeyID}
						placeholder={t("customPricing.allVirtualKeys")}
						triggerClassName="h-9"
						// A page, not a sheet — portalling keeps the popover out of the
						// scrolling table container.
						noPortal={false}
					/>
				</div>

				{virtualKeyID && (
					<Button
						variant="ghost"
						size="sm"
						onClick={() => setVirtualKeyID("")}
						data-testid="pricing-overrides-virtual-key-filter-clear-btn"
					>
						{t("customPricing.clear")}
					</Button>
				)}

				{/* The label is hidden below sm, leaving an icon with no accessible
				    name, so the name is carried on the button itself. */}
				{hasCreateAccess && (
					<Button
						data-testid="pricing-override-create-btn"
						onClick={openCreateDrawer}
						className="gap-2 sm:ml-auto"
						aria-label={t("customPricing.newOverrideAria")}
					>
						<Plus className="h-4 w-4" />
						<span className="hidden sm:inline">{t("customPricing.newOverride")}</span>
					</Button>
				)}
			</div>

			<div className="mb-2 overflow-hidden rounded-sm border">
				{isLoading ? (
					<div className="p-4 text-sm">{t("customPricing.loading")}</div>
				) : error ? (
					<div className="p-4 text-sm text-red-500">{t("customPricing.loadFailed")}</div>
				) : (
					<Table containerClassName="h-full overflow-auto">
						<TableHeader className="bg-muted sticky top-0 z-10">
							<TableRow className="bg-muted/50">
								<TableHead className="font-semibold">{t("customPricing.colName")}</TableHead>
								<TableHead className="font-semibold">{t("customPricing.scope")}</TableHead>
								<TableHead className="font-semibold">{t("customPricing.provider")}</TableHead>
								<TableHead className="font-semibold">{t("virtualKeys.key")}</TableHead>
								<TableHead className="font-semibold">{t("customPricing.modelName")}</TableHead>
								<TableHead className={`bg-muted sticky right-0 z-30 w-[50px] text-right font-semibold ${PIN_SHADOW_RIGHT}`}>
									{t("customPricing.actions")}
								</TableHead>
							</TableRow>
						</TableHeader>
						<TableBody>
							{rows.length === 0 ? (
								<TableRow>
									<TableCell colSpan={6} className="h-24 text-center">
										<span className="text-muted-foreground text-sm">{t("customPricing.noMatching")}</span>
									</TableCell>
								</TableRow>
							) : (
								rows.map((row) => (
									<TableRow key={row.id} className="group hover:bg-muted/50 cursor-pointer transition-colors">
										<TableCell>{row.name || "-"}</TableCell>
										<TableCell>
											<Badge variant="secondary">{scopeLabel(row, t)}</Badge>
										</TableCell>
										<TableCell>
											{(() => {
												const name = providerLabel(row, providerMap, providerKeyProviderMap);
												if (name === "-") return <span className="text-muted-foreground text-sm">-</span>;
												return (
													<div className="flex items-center gap-1.5">
														<RenderProviderIcon provider={name as ProviderIconType} size="sm" className="h-4 w-4 shrink-0" />
														<span className="text-sm">{getProviderLabel(name)}</span>
													</div>
												);
											})()}
										</TableCell>
										<TableCell>{keyLabel(row, providerKeyLabelMap, t)}</TableCell>
										<TableCell>{row.pattern}</TableCell>
										<TableCell
											className={`group-hover:bg-muted dark:bg-card dark:group-hover:bg-muted sticky right-0 z-20 bg-white text-right ${PIN_SHADOW_RIGHT}`}
											onClick={(e) => e.stopPropagation()}
										>
											<div className="flex items-center justify-center">
												<PricingOverrideActionsMenu
													row={row}
													onEdit={hasUpdateAccess ? openEditDrawer : undefined}
													onDuplicate={hasCreateAccess ? openDuplicateDrawer : undefined}
													onDelete={hasDeleteAccess ? setDeleteTarget : undefined}
												/>
											</div>
										</TableCell>
									</TableRow>
								))
							)}
						</TableBody>
					</Table>
				)}
			</div>

			{/* Pagination */}
			{totalCount > 0 && (
				<div className="flex shrink-0 items-center justify-between text-xs" data-testid="pagination">
					<div className="text-muted-foreground flex items-center gap-2">
						{t("virtualKeys.rangeOf", {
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
							data-testid="pricing-overrides-pagination-prev-btn"
							aria-label={t("virtualKeys.previousPage")}
						>
							<ChevronLeft className="size-3" />
						</Button>

						<div className="flex items-center gap-1">
							<span>{t("customPricing.page")}</span>
							<span>{Math.floor(offset / PAGE_SIZE) + 1}</span>
							<span>{t("virtualKeys.pageOf", { total: Math.ceil(totalCount / PAGE_SIZE) })}</span>
						</div>

						<Button
							variant="ghost"
							size="sm"
							onClick={() => setOffset(offset + PAGE_SIZE)}
							disabled={offset + PAGE_SIZE >= totalCount}
							data-testid="pricing-overrides-pagination-next-btn"
							aria-label={t("virtualKeys.nextPage")}
						>
							<ChevronRight className="size-3" />
						</Button>
					</div>
				</div>
			)}

			<PricingOverrideSheet
				open={isDrawerOpen}
				onOpenChange={setIsDrawerOpen}
				editingOverride={editingOverride}
				duplicateSource={duplicateSource}
				scopeLock={createScopeLock}
			/>

			<AlertDialog open={!!deleteTarget} onOpenChange={(open) => (!open ? setDeleteTarget(null) : undefined)}>
				<AlertDialogContent>
					<AlertDialogHeader>
						<AlertDialogTitle>{t("customPricing.deleteTitle")}</AlertDialogTitle>
						<AlertDialogDescription>{t("customPricing.deleteDescriptionNamed", { name: deleteTarget?.name })}</AlertDialogDescription>
					</AlertDialogHeader>
					<AlertDialogFooter>
						<AlertDialogCancel data-testid="pricing-override-delete-cancel-btn" disabled={isDeleting}>
							{tc("cancel")}
						</AlertDialogCancel>
						<AlertDialogAction
							data-testid="pricing-override-delete-confirm-btn"
							onClick={(e) => {
								e.preventDefault();
								void handleDeleteConfirm();
							}}
							disabled={isDeleting}
							className="bg-destructive hover:bg-destructive/90"
						>
							{isDeleting ? t("customPricing.deleting") : tc("delete")}
						</AlertDialogAction>
					</AlertDialogFooter>
				</AlertDialogContent>
			</AlertDialog>
		</div>
	);
}