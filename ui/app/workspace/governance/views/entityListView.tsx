import { NoPermissionView } from "@/components/noPermissionView";
import PageTitle from "@/components/pageTitle";
import { RateLimitDisplay } from "@/components/rateLimitDisplay";
import { PIN_SHADOW_RIGHT } from "@/components/table/columnPinning";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdownMenu";
import { Input } from "@/components/ui/input";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { useActionParam } from "@/hooks/useActionParam";
import { useEntityTypes } from "@/hooks/useEntityTypes";
import { IS_ENTERPRISE } from "@/lib/constants/config";
import { getLocale } from "@/lib/i18n";
import { parseAsSafeString } from "@/lib/queryParamsParser";
import { getErrorMessage } from "@/lib/store";
import { useGetEntitiesQuery, useLazyGetEntitiesQuery } from "@/lib/store/apis/entitiesApi";
import { pollWhileVisible } from "@/lib/store/polling";
import type { EntityRecord, EntityType } from "@/lib/types/entities";
import { entityLogSearch, entityRbacResource, entityTestIdPrefix } from "@/lib/utils/entityRbac";
import { useEntityProfileLimits } from "@enterprise/components/access-profiles/fragments/entityAccessProfileSection";
import { EntityDetailSheet } from "@enterprise/components/entities/entityDetailSheet";
import { RbacOperation, useRbac } from "@enterprise/lib";
import { Link } from "@tanstack/react-router";
import { ChevronLeft, ChevronRight, Loader2, MoreHorizontal, Plus, ScrollText, Search, Trash2 } from "lucide-react";
import { parseAsInteger, parseAsString, useQueryStates } from "nuqs";
import { useCallback, useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { CreateEntitySheet } from "./createEntitySheet";
import { DeleteEntityDialog } from "./deleteEntityDialog";
import { EntitiesEmptyState } from "./entitiesEmptyState";
import { EntitySortHeader } from "./entitySortHeader";
import { BudgetSummary, ParentBadges } from "./entityRecordCells";
import { typePlural } from "@/lib/utils/entityTypeName";

const PAGE_SIZE = 20;
const POLLING_INTERVAL = 5000;
const ACTIONS_COLUMN_CLASS = `sticky right-0 z-10 w-[56px] min-w-[56px] text-right ${PIN_SHADOW_RIGHT}`;

/** The list every entity type shares; the type comes from the route. */
export function EntityListView({ entityType }: { entityType: string }) {
	const { t } = useTranslation("governance");
	const { types, typeOf, isLoading: typesLoading } = useEntityTypes();
	const type = typeOf(entityType);
	const resource = entityRbacResource(entityType);
	const canView = useRbac(resource, RbacOperation.View);
	const canCreate = useRbac(resource, RbacOperation.Create);
	const canDelete = useRbac(resource, RbacOperation.Delete);
	const prefix = entityTestIdPrefix(entityType);

	const [urlState, setUrlState] = useQueryStates(
		{
			search: parseAsSafeString.withDefault(""),
			page: parseAsInteger.withDefault(1),
			record: parseAsString.withDefault(""),
			sort_by: parseAsString.withDefault(""),
			order: parseAsString.withDefault(""),
		},
		{ history: "push" },
	);
	const [isCreateOpen, setIsCreateOpen] = useState(false);
	const [confirmDelete, setConfirmDelete] = useState<EntityRecord | null>(null);
	useActionParam("create", () => setIsCreateOpen(true), { isOpen: isCreateOpen, enabled: canCreate });

	const listArgs = {
		entityType,
		limit: PAGE_SIZE,
		offset: (urlState.page - 1) * PAGE_SIZE,
		search: urlState.search || undefined,
		sortBy: urlState.sort_by || undefined,
		order: urlState.order || undefined,
	};
	const sort = {
		prefix,
		sortBy: urlState.sort_by,
		order: urlState.order,
		onSortChange: (sortBy: string, order: string) =>
			void setUrlState({ sort_by: sortBy || null, order: order || null, page: 1 }, { history: "replace" }),
	};
	const { data, isLoading, error } = useGetEntitiesQuery(listArgs, {
		skip: !canView,
		// Hold the poll and the focus refetch while a sheet is open so a refetch cannot reset an edit in progress.
		...pollWhileVisible(urlState.record || isCreateOpen ? 0 : POLLING_INTERVAL),
	});
	const [fetchPage] = useLazyGetEntitiesQuery();
	// A record governed by an access profile has no limits of its own; its row shows the profile's.
	const profileLimits = useEntityProfileLimits(entityType, canView);

	const records = data?.entities ?? [];
	const total = data?.total_count ?? 0;
	const totalPages = Math.ceil(total / PAGE_SIZE);
	const hasMore = urlState.page < totalPages;

	// A delete on the last page can leave the page past the end.
	useEffect(() => {
		if (!data) return;
		const maxPage = Math.max(totalPages, 1);
		if (urlState.page > maxPage) setUrlState({ page: maxPage });
	}, [data, urlState.page, totalPages, setUrlState]);

	const selectedIndex = useMemo(
		() => (urlState.record ? records.findIndex((r) => r.id === urlState.record) : -1),
		[urlState.record, records],
	);

	// Prev/next crosses page boundaries by loading the neighbouring page first.
	const handleNavigate = useCallback(
		(direction: "prev" | "next") => {
			const current = urlState.record;
			const step = (page: number, pick: (rows: EntityRecord[]) => EntityRecord | undefined) => {
				setUrlState({ page, record: "" });
				fetchPage({ ...listArgs, offset: (page - 1) * PAGE_SIZE }).then((result) => {
					const next = result.data ? pick(result.data.entities) : undefined;
					if (next) setUrlState({ record: next.id });
					else if (result.error) setUrlState({ page: urlState.page, record: current });
				});
			};
			if (direction === "prev") {
				if (selectedIndex > 0) setUrlState({ record: records[selectedIndex - 1].id });
				else if (urlState.page > 1) step(urlState.page - 1, (rows) => rows[rows.length - 1]);
			} else if (selectedIndex >= 0 && selectedIndex < records.length - 1) {
				setUrlState({ record: records[selectedIndex + 1].id });
			} else if (hasMore) {
				step(urlState.page + 1, (rows) => rows[0]);
			}
		},
		// eslint-disable-next-line react-hooks/exhaustive-deps
		[selectedIndex, records, urlState, hasMore, setUrlState, fetchPage, entityType],
	);

	const typeName = type?.name ?? entityType;
	// One column per type this one can sit under, named after it.
	const parentTypes = types.filter((tp) => (tp.member_types ?? []).includes(entityType));
	const plural = typePlural(type, typeName);
	const pageTitle = <PageTitle title={plural}>{t("entities.description", { plural: plural.toLowerCase() })}</PageTitle>;

	if (!canView) {
		return (
			<>
				{pageTitle}
				<NoPermissionView entity={plural.toLowerCase()} align="top" />
			</>
		);
	}
	if (!typesLoading && !type) {
		return (
			<p className="text-muted-foreground py-12 text-center text-sm" data-testid="entity-type-not-found">
				{t("entities.typeNotFound", { slug: entityType })}
			</p>
		);
	}

	const showEmpty = !isLoading && !error && records.length === 0 && !urlState.search;

	return (
		<>
			{pageTitle}
			{showEmpty ? (
				<EntitiesEmptyState type={type} entityType={entityType} canCreate={canCreate} onAddClick={() => setIsCreateOpen(true)} />
			) : (
				<>
					<div className="mb-4 flex flex-wrap items-center gap-3">
						<div className="relative w-full max-w-sm flex-1 basis-full sm:basis-auto">
							<Search className="text-muted-foreground pointer-events-none absolute top-1/2 left-2.5 h-4 w-4 -translate-y-1/2" />
							<Input
								placeholder={t("entities.searchPlaceholder", { plural: plural.toLowerCase() })}
								value={urlState.search}
								onChange={(e) => setUrlState({ search: e.target.value || null, page: 1 }, { history: "replace" })}
								className="pl-9"
								data-testid={`${prefix}-search-input`}
							/>
						</div>
						{canCreate && (
							<Button className="h-9 sm:ml-auto" data-testid={`${prefix}-create-btn`} onClick={() => setIsCreateOpen(true)}>
								<Plus className="h-4 w-4" />
								{t("entities.add", { name: typeName })}
							</Button>
						)}
					</div>
					{isLoading ? (
						<div className="flex justify-center py-12">
							<Loader2 className="h-6 w-6 animate-spin" />
						</div>
					) : error ? (
						<p className="text-destructive text-sm">{t("entities.loadFailed", { message: getErrorMessage(error) })}</p>
					) : records.length === 0 ? (
						<div className="text-muted-foreground py-12 text-center text-sm">{t("entities.noMatch", { plural: plural.toLowerCase() })}</div>
					) : (
						<>
							<div className="grow overflow-auto rounded-sm border" data-testid={`${prefix}-table-container`}>
								<Table className="min-w-[1100px]">
									<TableHeader className="bg-muted sticky top-0">
										<TableRow>
											<TableHead>
												<EntitySortHeader column="name" {...sort} />
											</TableHead>
											<TableHead className="w-28 text-center">
												<EntitySortHeader column="members" {...sort} />
											</TableHead>
											{parentTypes.map((parent) => (
												<TableHead key={parent.slug} className="w-44">
													{parent.name}
												</TableHead>
											))}
											<TableHead className="w-28 text-center">
												<EntitySortHeader column="virtualKeys" {...sort} />
											</TableHead>
											<TableHead className="w-48">
												<EntitySortHeader column="budget" {...sort} />
											</TableHead>
											<TableHead className="w-52">
												<EntitySortHeader column="rateLimits" {...sort} />
											</TableHead>
											<TableHead className="w-36">
												<EntitySortHeader column="created" {...sort} />
											</TableHead>
											<TableHead className={`bg-muted ${ACTIONS_COLUMN_CLASS}`} />
										</TableRow>
									</TableHeader>
									<TableBody>
										{records.map((record) => {
											const profile = profileLimits[record.id];
											return (
												<TableRow
													key={record.id}
													data-testid={`${prefix}-row-${record.name}`}
													className="group hover:bg-muted/50 cursor-pointer"
													onClick={() => setUrlState({ record: record.id })}
												>
													<TableCell>
														<span className="font-medium">{record.name}</span>
													</TableCell>
													<TableCell className="text-center">
														<Badge variant={record.member_count > 0 ? "secondary" : "outline"}>{record.member_count ?? 0}</Badge>
													</TableCell>
													{parentTypes.map((parent) => (
														<TableCell key={parent.slug}>
															<ParentBadges record={record} parentType={parent.slug} />
														</TableCell>
													))}
													<TableCell className="text-center">
														<Badge variant={record.virtual_key_count > 0 ? "secondary" : "outline"}>{record.virtual_key_count ?? 0}</Badge>
													</TableCell>
													<TableCell>
														<BudgetSummary
															budgets={profile?.budgets ?? record.budgets ?? []}
															calendarAligned={profile ? profile.calendarAligned : record.calendar_aligned}
														/>
													</TableCell>
													<TableCell>
														<RateLimitDisplay
															rateLimits={profile ? profile.rateLimit : record.rate_limit}
															calendarAligned={profile ? profile.calendarAligned : record.calendar_aligned}
														/>
													</TableCell>
													<TableCell className="text-muted-foreground text-sm">
														{record.created_at ? new Date(record.created_at).toLocaleDateString(getLocale()) : "—"}
													</TableCell>
													<TableCell
														className={`group-hover:bg-muted dark:bg-card dark:group-hover:bg-muted bg-white ${ACTIONS_COLUMN_CLASS}`}
													>
														<DropdownMenu>
															<DropdownMenuTrigger asChild>
																<Button
																	data-testid={`${prefix}-actions-btn-${record.name}`}
																	aria-label={t("entities.actionsAria", { name: record.name })}
																	size="icon"
																	variant="ghost"
																	className="h-7 w-7"
																	onClick={(e) => e.stopPropagation()}
																	onPointerDown={(e) => e.stopPropagation()}
																>
																	<MoreHorizontal className="h-4 w-4" />
																</Button>
															</DropdownMenuTrigger>
															<DropdownMenuContent align="end">
																<DropdownMenuItem asChild className="cursor-pointer" data-testid={`${prefix}-view-logs-btn-${record.name}`}>
																	<Link
																		to="/workspace/logs"
																		search={entityLogSearch(entityType, record.id)}
																		onClick={(e) => e.stopPropagation()}
																		onPointerDown={(e) => e.stopPropagation()}
																	>
																		<ScrollText className="h-4 w-4" />
																		{t("entities.viewLogs")}
																	</Link>
																</DropdownMenuItem>
																{canDelete && (
																	<DropdownMenuItem
																		data-testid={`${prefix}-delete-btn-${record.name}`}
																		variant="destructive"
																		onClick={(e) => {
																			e.stopPropagation();
																			setConfirmDelete(record);
																		}}
																	>
																		<Trash2 className="h-4 w-4" />
																		{t("delete", { ns: "common" })}
																	</DropdownMenuItem>
																)}
															</DropdownMenuContent>
														</DropdownMenu>
													</TableCell>
												</TableRow>
											);
										})}
									</TableBody>
								</Table>
							</div>

							<div className="mt-2 flex shrink-0 items-center justify-between text-xs" data-testid="pagination">
								<div className="text-muted-foreground">
									{t("entities.entries", {
										from: ((urlState.page - 1) * PAGE_SIZE + 1).toLocaleString(getLocale()),
										to: Math.min(urlState.page * PAGE_SIZE, total).toLocaleString(getLocale()),
										total: total.toLocaleString(getLocale()),
									})}
								</div>
								<div className="flex items-center gap-2">
									<Button
										variant="ghost"
										size="sm"
										onClick={() => setUrlState({ page: urlState.page - 1 })}
										disabled={urlState.page <= 1}
										data-testid="prev-page"
										aria-label={t("entities.previousPage")}
									>
										<ChevronLeft className="size-3" />
									</Button>
									<span>{t("entities.pageOf", { page: urlState.page, total: Math.max(totalPages, 1) })}</span>
									<Button
										variant="ghost"
										size="sm"
										onClick={() => setUrlState({ page: urlState.page + 1 })}
										disabled={totalPages === 0 || urlState.page >= totalPages}
										data-testid="next-page"
										aria-label={t("entities.nextPage")}
									>
										<ChevronRight className="size-3" />
									</Button>
								</div>
							</div>
						</>
					)}
				</>
			)}

			<CreateEntitySheet
				entityType={entityType}
				typeName={typeName}
				open={isCreateOpen}
				onOpenChange={setIsCreateOpen}
				onCreated={(record) => setUrlState({ record: record.id })}
			/>

			<EntityDetailSheet
				entityType={entityType}
				entityId={urlState.record || null}
				open={urlState.record !== ""}
				onOpenChange={(open) => {
					if (!open) setUrlState({ record: null });
				}}
				onNavigate={handleNavigate}
				hasPrev={selectedIndex > 0 || (selectedIndex === 0 && urlState.page > 1)}
				hasNext={selectedIndex >= 0 && (selectedIndex < records.length - 1 || hasMore)}
			/>

			<DeleteEntityDialog
				entityType={entityType}
				typeName={typeName}
				record={confirmDelete}
				onOpenChange={(open) => !open && setConfirmDelete(null)}
			/>
		</>
	);
}