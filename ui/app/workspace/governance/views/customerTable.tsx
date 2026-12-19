import PageTitle from "@/components/pageTitle";
import { DisabledReason, DisabledReasonMenuItem } from "@/components/ui/disabledReason";
import { actionDisabledReason } from "@/lib/utils/governance";
import { PIN_SHADOW_RIGHT } from "@/components/table/columnPinning";
import { SortableHeader, SortChange, UsageSortHeader, useBudgetSortModes, useRateLimitSortModes } from "@/components/table/sortHeaders";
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
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import { resetDurationLabels, supportsCalendarAlignment } from "@/lib/constants/governance";
import { getErrorMessage, useDeleteCustomerMutation } from "@/lib/store";
import { Customer } from "@/lib/types/governance";
import { cn } from "@/lib/utils";
import { formatCurrency, getEffectiveBudgetLimit } from "@/lib/utils/governance";
import { useEntityProfileLimits } from "@enterprise/components/access-profiles/fragments/entityAccessProfileSection";
import { CustomerDetailSheet } from "@enterprise/components/user-groups/sheets/customerDetailSheet";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { Link } from "@tanstack/react-router";
import { ChevronLeft, ChevronRight, Edit, MoreHorizontal, Plus, ScrollText, Search, Trash2 } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import { CustomersEmptyState } from "./customersEmptyState";
import CustomerSheet from "./customerSheet";
import { useActionParam } from "@/hooks/useActionParam";
import i18n, { getLocale } from "@/lib/i18n";

// Reset label, with the "(calendar)" suffix when the owner of the limits is calendar-aligned.
const formatResetDuration = (duration: string, calendarAligned?: boolean) => {
	const label = resetDurationLabels[duration] || duration;
	return calendarAligned && supportsCalendarAlignment(duration) ? i18n.t("calendarAlignedLabel", { ns: "common", label }) : label;
};

const ACTIONS_COLUMN_CLASS = `sticky right-0 z-10 w-[56px] min-w-[56px] text-right ${PIN_SHADOW_RIGHT}`;

interface CustomerActionsMenuProps {
	customer: Customer;
	canUpdate: boolean;
	canDelete: boolean;
	onEdit: (customer: Customer) => void;
	onDelete: (customer: Customer) => void;
}

function CustomerActionsMenu({ customer, canUpdate, canDelete, onEdit, onDelete }: CustomerActionsMenuProps) {
	const { t } = useTranslation("governance");
	const [isOpen, setIsOpen] = useState(false);

	return (
		<DropdownMenu open={isOpen} onOpenChange={setIsOpen}>
			<DropdownMenuTrigger asChild>
				<Button
					variant="ghost"
					size="icon"
					className="h-8 w-8"
					aria-label={t("customers.actionsAria", { name: customer.name })}
					data-testid={`customer-actions-btn-${customer.id}`}
					onClick={(e) => e.stopPropagation()}
					onPointerDown={(e) => e.stopPropagation()}
				>
					<MoreHorizontal className="h-4 w-4" />
				</Button>
			</DropdownMenuTrigger>
			<DropdownMenuContent align="end">
				<DisabledReasonMenuItem
					reason={actionDisabledReason(canUpdate, "edit", "customers")}
					data-testid={`customer-button-edit-${customer.id}`}
					onSelect={(e) => {
						e.stopPropagation();
						e.preventDefault();
						onEdit(customer);
						setIsOpen(false);
					}}
					onClick={(e) => e.stopPropagation()}
					onPointerDown={(e) => e.stopPropagation()}
				>
					<Edit className="h-4 w-4" />
					{t("customers.actions.edit")}
				</DisabledReasonMenuItem>{" "}
				<DropdownMenuItem asChild className="cursor-pointer" data-testid={`customer-button-view-logs-${customer.id}`}>
					<Link
						to="/workspace/logs"
						search={{ customer_ids: [customer.id] }}
						onClick={(e) => {
							e.stopPropagation();
							setIsOpen(false);
						}}
						onPointerDown={(e) => e.stopPropagation()}
					>
						<ScrollText className="h-4 w-4" />
						{t("customers.actions.viewLogs")}
					</Link>
				</DropdownMenuItem>
				<DisabledReasonMenuItem
					reason={actionDisabledReason(canDelete, "delete", "customers")}
					variant="destructive"
					data-testid={`customer-button-delete-${customer.id}`}
					onSelect={(e) => {
						e.preventDefault();
						onDelete(customer);
						setIsOpen(false);
					}}
					onClick={(e) => e.stopPropagation()}
					onPointerDown={(e) => e.stopPropagation()}
				>
					<Trash2 className="h-4 w-4" />
					{t("customers.actions.delete")}
				</DisabledReasonMenuItem>{" "}
			</DropdownMenuContent>
		</DropdownMenu>
	);
}

interface CustomersTableProps {
	customers: Customer[];
	totalCount: number;
	search: string;
	debouncedSearch: string;
	onSearchChange: (value: string) => void;
	offset: number;
	limit: number;
	onOffsetChange: (offset: number) => void;
	sortBy?: string;
	order?: string;
	onSortChange: SortChange;
	/** Lets the page pause background polling while an edit sheet is open. */
	onSheetOpenChange?: (open: boolean) => void;
}

export default function CustomersTable({
	customers,
	totalCount,
	search,
	debouncedSearch,
	onSearchChange,
	offset,
	limit,
	onOffsetChange,
	sortBy,
	order,
	onSortChange,
	onSheetOpenChange,
}: CustomersTableProps) {
	const { t } = useTranslation("governance");
	const { t: tCommon } = useTranslation("common");
	const [showCustomerSheet, setShowCustomerSheet] = useState(false);
	const [editingCustomer, setEditingCustomer] = useState<Customer | null>(null);
	const [confirmDeleteCustomer, setConfirmDeleteCustomer] = useState<Customer | null>(null);
	const [viewingCustomer, setViewingCustomer] = useState<Customer | null>(null);

	const hasCreateAccess = useRbac(RbacResource.Customers, RbacOperation.Create);
	const hasUpdateAccess = useRbac(RbacResource.Customers, RbacOperation.Update);
	const hasDeleteAccess = useRbac(RbacResource.Customers, RbacOperation.Delete);
	// The profile limits of the customers that hold an access profile (enterprise; empty otherwise).
	const profileLimits = useEntityProfileLimits("customer", true);
	const budgetSortModes = useBudgetSortModes();
	const rateLimitSortModes = useRateLimitSortModes();
	const sort = { sortBy, order, onSortChange };

	const [deleteCustomer, { isLoading: isDeleting }] = useDeleteCustomerMutation();

	// Derived from the single source of truth rather than each open/close call
	// site, so the two can never drift apart.
	useEffect(() => {
		onSheetOpenChange?.(showCustomerSheet);
	}, [showCustomerSheet, onSheetOpenChange]);

	const handleDelete = async (customerId: string) => {
		try {
			await deleteCustomer(customerId).unwrap();
			toast.success(t("customers.deleted"));
		} catch (error) {
			toast.error(getErrorMessage(error));
		} finally {
			setConfirmDeleteCustomer(null);
		}
	};

	const handleAddCustomer = () => {
		setEditingCustomer(null);
		setShowCustomerSheet(true);
	};
	useActionParam("create", handleAddCustomer, { isOpen: showCustomerSheet, enabled: hasCreateAccess });

	const handleEditCustomer = (customer: Customer) => {
		setEditingCustomer(customer);
		setShowCustomerSheet(true);
	};

	const handleCustomerSaved = () => {
		setShowCustomerSheet(false);
		setEditingCustomer(null);
	};

	const hasActiveFilters = debouncedSearch;

	const [hasLoadedRows, setHasLoadedRows] = useState(false);
	useEffect(() => {
		if (totalCount > 0) setHasLoadedRows(true);
	}, [totalCount]);

	// Hoisted above the empty/populated branch: PageTitle draws nothing inline,
	// and leaving it out of either branch drops the topbar to the route-derived
	// fallback.
	const pageTitle = <PageTitle title={t("customers.title")}>{t("customers.description")}</PageTitle>;

	// True empty state: no customers at all (not just filtered to zero). Rendered
	// as a branch *inside* the tree rather than an early return with a different
	// shape, because a shape change here made React remount CustomerSheet and wipe
	// whatever was being typed. Latched on `hasLoadedRows` rather than the query's
	// in-flight flag: that flag flips on every background poll, which would toggle
	// the layout every few seconds on a genuinely empty page, while the latch still
	// suppresses the empty card during the uncached fetch of a later page.
	const isTrulyEmpty = totalCount === 0 && !hasActiveFilters && !hasLoadedRows;

	return (
		<>
			{pageTitle}
			<TooltipProvider>
				<CustomerSheet
					open={showCustomerSheet}
					onOpenChange={(open) => {
						setShowCustomerSheet(open);
						if (!open) setEditingCustomer(null);
					}}
					customer={editingCustomer}
					onSuccess={handleCustomerSaved}
				/>

				<CustomerDetailSheet
					open={!!viewingCustomer}
					onOpenChange={(open) => {
						if (!open) setViewingCustomer(null);
					}}
					customer={viewingCustomer}
				/>

				{isTrulyEmpty && <CustomersEmptyState onAddClick={handleAddCustomer} canCreate={hasCreateAccess} />}

				{!isTrulyEmpty && (
					<div className="flex grow flex-col">
						<div className="mb-4 flex flex-wrap items-center gap-3">
							<div className="relative max-w-sm flex-1">
								<Search className="text-muted-foreground absolute top-1/2 left-3 h-4 w-4 -translate-y-1/2" />
								<Input
									aria-label={t("customers.searchAria")}
									placeholder={t("customers.searchPlaceholder")}
									value={search}
									onChange={(e) => onSearchChange(e.target.value)}
									className="pl-9"
									data-testid="customers-search-input"
								/>
							</div>
							<DisabledReason reason={actionDisabledReason(hasCreateAccess, "create", "customers")} className="ml-auto">
								<Button
									className="ml-auto h-9"
									data-testid="customer-button-create"
									onClick={handleAddCustomer}
									disabled={!hasCreateAccess}
								>
									<Plus className="h-4 w-4" />
									{t("customers.add")}
								</Button>
							</DisabledReason>
						</div>

						<div className="mb-2 grow overflow-auto rounded-sm border" data-testid="customer-table-container">
							<Table className="min-w-[1100px]">
								<TableHeader>
									<TableRow>
										<TableHead>
											<SortableHeader label={t("customers.columns.name")} column="name" testId="customer-sort-name" {...sort} />
										</TableHead>
										<TableHead>
											<SortableHeader label={t("customers.columns.teams")} column="team_count" testId="customer-sort-teams" {...sort} />
										</TableHead>
										<TableHead>
											<UsageSortHeader
												label={t("customers.columns.budget")}
												testId="customer-sort-budget"
												modes={budgetSortModes}
												{...sort}
											/>
										</TableHead>
										<TableHead>
											<UsageSortHeader
												label={t("customers.columns.rateLimit")}
												testId="customer-sort-rate-limit"
												modes={rateLimitSortModes}
												{...sort}
											/>
										</TableHead>
										<TableHead>
											<SortableHeader
												label={t("customers.columns.virtualKeys")}
												column="virtual_key_count"
												testId="customer-sort-virtual-keys"
												{...sort}
											/>
										</TableHead>
										<TableHead className={`bg-muted ${ACTIONS_COLUMN_CLASS}`}></TableHead>
									</TableRow>
								</TableHeader>
								<TableBody>
									{customers.length === 0 ? (
										<TableRow>
											<TableCell colSpan={6} className="h-24 text-center">
												<span className="text-muted-foreground text-sm">{t("customers.noMatch")}</span>
											</TableCell>
										</TableRow>
									) : (
										customers.map((customer) => {
											const teamCount = customer.team_count ?? 0;
											const vkCount = customer.virtual_key_count ?? 0;

											// A customer governed by an access profile has no limits of its own; its
											// row shows the profile's.
											const profile = profileLimits[customer.id];
											const rateLimit = profile ? profile.rateLimit : customer.rate_limit;
											const calendarAligned = profile ? profile.calendarAligned : customer.calendar_aligned;

											// Budget calculations (most-exhausted budget drives the row highlight)
											const budgets = profile ? profile.budgets : (customer.budgets ?? []);
											const isBudgetExhausted = budgets.some(
												(b) => getEffectiveBudgetLimit(b) > 0 && b.current_usage >= getEffectiveBudgetLimit(b),
											);

											// Rate limit calculations
											const isTokenLimitExhausted =
												rateLimit?.token_max_limit &&
												rateLimit.token_max_limit > 0 &&
												rateLimit.token_current_usage >= rateLimit.token_max_limit;
											const isRequestLimitExhausted =
												rateLimit?.request_max_limit &&
												rateLimit.request_max_limit > 0 &&
												rateLimit.request_current_usage >= rateLimit.request_max_limit;
											const isRateLimitExhausted = isTokenLimitExhausted || isRequestLimitExhausted;
											const tokenPercentage =
												rateLimit?.token_max_limit && rateLimit.token_max_limit > 0
													? Math.min((rateLimit.token_current_usage / rateLimit.token_max_limit) * 100, 100)
													: 0;
											const requestPercentage =
												rateLimit?.request_max_limit && rateLimit.request_max_limit > 0
													? Math.min((rateLimit.request_current_usage / rateLimit.request_max_limit) * 100, 100)
													: 0;

											const isExhausted = isBudgetExhausted || isRateLimitExhausted;

											return (
												<TableRow
													key={customer.id}
													data-testid={`customer-row-${customer.name}`}
													className={cn(
														"group cursor-pointer transition-colors",
														isExhausted ? "bg-red-500/5 hover:bg-red-500/10" : "hover:bg-muted/50",
													)}
													role="button"
													tabIndex={0}
													onClick={() => setViewingCustomer(customer)}
													onKeyDown={(e) => {
														if (e.target !== e.currentTarget) return;
														if (e.key === "Enter" || e.key === " ") {
															e.preventDefault();
															setViewingCustomer(customer);
														}
													}}
												>
													<TableCell className="max-w-[200px] py-4">
														<div className="flex flex-col gap-2">
															<span className="truncate font-medium">{customer.name}</span>
															{isExhausted && (
																<Badge variant="destructive" className="w-fit text-xs">
																	{t("customers.limitReached")}
																</Badge>
															)}
														</div>
													</TableCell>
													<TableCell>
														{teamCount > 0 ? (
															<Badge variant="outline" className="text-xs">
																{t("customers.teamCount", { count: teamCount })}
															</Badge>
														) : (
															<span className="text-muted-foreground text-sm">-</span>
														)}
													</TableCell>
													<TableCell className="min-w-[180px]">
														{budgets.length > 0 ? (
															<div className="space-y-2">
																{budgets.map((budget) => {
																	const limit = getEffectiveBudgetLimit(budget);
																	const pct = limit > 0 ? Math.min((budget.current_usage / limit) * 100, 100) : 0;
																	const exhausted = limit > 0 && budget.current_usage >= limit;
																	return (
																		<Tooltip key={budget.id}>
																			<TooltipTrigger asChild>
																				<div className="space-y-1">
																					<div className="flex items-center justify-between gap-4">
																						<span className="text-sm font-medium">{formatCurrency(limit)}</span>
																						<span className="text-muted-foreground text-xs">
																							{formatResetDuration(budget.reset_duration, calendarAligned)}
																						</span>
																					</div>
																					<Progress
																						aria-label={t("usage.budgetAria")}
																						value={pct}
																						className={cn(
																							"bg-muted/70 dark:bg-muted/30 h-1.5",
																							exhausted
																								? "[&>div]:bg-red-500/70"
																								: pct > 80
																									? "[&>div]:bg-amber-500/70"
																									: "[&>div]:bg-emerald-500/70",
																						)}
																					/>
																				</div>
																			</TooltipTrigger>
																			<TooltipContent className="pointer-events-none">
																				<p className="font-medium">
																					{formatCurrency(budget.current_usage)} / {formatCurrency(limit)}
																				</p>
																				<p className="text-primary-foreground/80 text-xs">
																					{t("usage.resets", { period: formatResetDuration(budget.reset_duration, calendarAligned) })}
																				</p>
																			</TooltipContent>
																		</Tooltip>
																	);
																})}
															</div>
														) : (
															<span className="text-muted-foreground text-sm">-</span>
														)}
													</TableCell>
													<TableCell className="min-w-[180px]">
														{rateLimit ? (
															<div className="space-y-2.5">
																{rateLimit.token_max_limit && (
																	<Tooltip>
																		<TooltipTrigger asChild>
																			<div className="space-y-1.5">
																				<div className="flex items-center justify-between gap-4 text-xs">
																					<span className="font-medium">
																						{t("usage.tokens", { value: rateLimit.token_max_limit.toLocaleString(getLocale()) })}
																					</span>
																					<span className="text-muted-foreground">
																						{formatResetDuration(rateLimit.token_reset_duration || "1h", calendarAligned)}
																					</span>
																				</div>
																				<Progress
																					aria-label={t("usage.tokenAria")}
																					value={tokenPercentage}
																					className={cn(
																						"bg-muted/70 dark:bg-muted/30 h-1",
																						isTokenLimitExhausted
																							? "[&>div]:bg-red-500/70"
																							: tokenPercentage > 80
																								? "[&>div]:bg-amber-500/70"
																								: "[&>div]:bg-emerald-500/70",
																					)}
																				/>
																			</div>
																		</TooltipTrigger>
																		<TooltipContent className="pointer-events-none">
																			<p className="font-medium">
																				{t("usage.tokenTooltip", {
																					used: rateLimit.token_current_usage.toLocaleString(getLocale()),
																					max: rateLimit.token_max_limit.toLocaleString(getLocale()),
																				})}
																			</p>
																			<p className="text-primary-foreground/80 text-xs">
																				{t("usage.resets", {
																					period: formatResetDuration(rateLimit.token_reset_duration || "1h", calendarAligned),
																				})}
																			</p>
																		</TooltipContent>
																	</Tooltip>
																)}
																{rateLimit.request_max_limit && (
																	<Tooltip>
																		<TooltipTrigger asChild>
																			<div className="space-y-1.5">
																				<div className="flex items-center justify-between gap-4 text-xs">
																					<span className="font-medium">
																						{t("usage.req", { value: rateLimit.request_max_limit.toLocaleString(getLocale()) })}
																					</span>
																					<span className="text-muted-foreground">
																						{formatResetDuration(rateLimit.request_reset_duration || "1h", calendarAligned)}
																					</span>
																				</div>
																				<Progress
																					aria-label={t("usage.requestAria")}
																					value={requestPercentage}
																					className={cn(
																						"bg-muted/70 dark:bg-muted/30 h-1",
																						isRequestLimitExhausted
																							? "[&>div]:bg-red-500/70"
																							: requestPercentage > 80
																								? "[&>div]:bg-amber-500/70"
																								: "[&>div]:bg-emerald-500/70",
																					)}
																				/>
																			</div>
																		</TooltipTrigger>
																		<TooltipContent className="pointer-events-none">
																			<p className="font-medium">
																				{t("usage.requestTooltip", {
																					used: rateLimit.request_current_usage.toLocaleString(getLocale()),
																					max: rateLimit.request_max_limit.toLocaleString(getLocale()),
																				})}
																			</p>
																			<p className="text-primary-foreground/80 text-xs">
																				{t("usage.resets", {
																					period: formatResetDuration(rateLimit.request_reset_duration || "1h", calendarAligned),
																				})}
																			</p>
																		</TooltipContent>
																	</Tooltip>
																)}
															</div>
														) : (
															<span className="text-muted-foreground text-sm">-</span>
														)}
													</TableCell>
													<TableCell>
														{vkCount > 0 ? (
															<Badge variant="outline" className="text-xs">
																{t("usage.keyCount", { count: vkCount })}
															</Badge>
														) : (
															<span className="text-muted-foreground text-sm">-</span>
														)}
													</TableCell>
													<TableCell
														className={cn(
															"dark:bg-card dark:group-hover:bg-muted",
															isExhausted ? "bg-red-500/5 group-hover:bg-red-500/10" : "bg-white group-hover:bg-muted",
															ACTIONS_COLUMN_CLASS,
														)}
													>
														<CustomerActionsMenu
															customer={customer}
															canUpdate={hasUpdateAccess}
															canDelete={hasDeleteAccess}
															onEdit={handleEditCustomer}
															onDelete={setConfirmDeleteCustomer}
														/>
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
									{t("webhooks.pagination.entries", {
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
										data-testid="customers-pagination-prev-btn"
										aria-label={t("webhooks.pagination.previousPage")}
									>
										<ChevronLeft className="size-3" />
									</Button>

									<div className="flex items-center gap-1">
										<span>{t("webhooks.pagination.page")}</span>
										<span>{Math.floor(offset / limit) + 1}</span>
										<span>{t("webhooks.pagination.ofPages", { total: Math.ceil(totalCount / limit) })}</span>
									</div>

									<Button
										variant="ghost"
										size="sm"
										onClick={() => onOffsetChange(offset + limit)}
										disabled={offset + limit >= totalCount}
										data-testid="customers-pagination-next-btn"
										aria-label={t("webhooks.pagination.nextPage")}
									>
										<ChevronRight className="size-3" />
									</Button>
								</div>
							</div>
						)}
					</div>
				)}

				<AlertDialog open={!!confirmDeleteCustomer} onOpenChange={(open) => !open && setConfirmDeleteCustomer(null)}>
					<AlertDialogContent>
						<AlertDialogHeader>
							<AlertDialogTitle>{t("customers.deleteTitle")}</AlertDialogTitle>
							<AlertDialogDescription>{t("customers.deleteDescription", { name: confirmDeleteCustomer?.name })}</AlertDialogDescription>
						</AlertDialogHeader>
						<AlertDialogFooter>
							<AlertDialogCancel data-testid="customer-button-delete-cancel">{tCommon("cancel")}</AlertDialogCancel>
							<AlertDialogAction
								data-testid="customer-button-delete-confirm"
								onClick={() => confirmDeleteCustomer && handleDelete(confirmDeleteCustomer.id)}
								disabled={isDeleting}
								className="bg-red-600 hover:bg-red-700"
							>
								{isDeleting ? t("customers.deleting") : t("customers.actions.delete")}
							</AlertDialogAction>
						</AlertDialogFooter>
					</AlertDialogContent>
				</AlertDialog>
			</TooltipProvider>
		</>
	);
}