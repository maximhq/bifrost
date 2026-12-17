import PageTitle from "@/components/pageTitle";
import FullPageLoader from "@/components/fullPageLoader";
import { LoadErrorView } from "@/components/loadErrorView";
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
import { Switch } from "@/components/ui/switch";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import {
	getErrorMessage,
	useDeleteWebhookEndpointMutation,
	useGetWebhookEndpointsQuery,
	useRotateWebhookEndpointSecretMutation,
	useTestWebhookEndpointMutation,
	useUpdateWebhookEndpointMutation,
} from "@/lib/store";
import { WEBHOOK_EVENTS, WebhookEndpoint, WebhookEndpointRequest, WebhookEvent } from "@/lib/types/webhooks";
import { showLoadError } from "@/lib/utils/loadError";
import { useDebouncedValue } from "@/hooks/useDebounce";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { useNavigate } from "@tanstack/react-router";
import { ChevronLeft, ChevronRight, History, MoreHorizontal, PencilIcon, Plus, RotateCcw, Trash2 } from "lucide-react";
import { parseAsArrayOf, parseAsInteger, parseAsString, useQueryStates } from "nuqs";
import { useCallback, useEffect, useMemo, useState } from "react";
import { Trans, useTranslation } from "react-i18next";
import { toast } from "sonner";
import { WebhookSecretDialog, WebhookSecretReveal } from "../dialogs/webhookSecretDialog";
import { WebhookDetailsSheet } from "./webhookDetailsSheet";
import { WebhookSheet } from "./webhookSheet";
import { WebhooksEmptyState } from "./webhooksEmptyState";
import WebhooksFilterBar from "./webhooksFilterBar";
import { useActionParam } from "@/hooks/useActionParam";
import { getLocale } from "@/lib/i18n";
import { pollWhileVisible } from "@/lib/store/polling";

const POLLING_INTERVAL = 5000;
const PAGE_SIZE = 25;
// Event filter values come from the URL and may be shared or hand-edited; only
// known events are forwarded so a bogus ?event=... is ignored rather than
// producing a 400 that hides the whole list.
const VALID_WEBHOOK_EVENTS = new Set<string>(WEBHOOK_EVENTS.map((e) => e.value));
// Status filter is likewise URL-driven; an unknown value must be ignored rather
// than collapsing to "enabled" and silently hiding disabled endpoints.
const VALID_WEBHOOK_STATUSES = new Set<string>(["enabled", "disabled"]);

// PUT replaces the endpoint's full editable state, so toggles resend the row
// as-is. Redacted header values round-trip untouched and the server keeps the
// stored credentials.
const toRequest = (endpoint: WebhookEndpoint, overrides: Partial<WebhookEndpointRequest>): WebhookEndpointRequest => ({
	name: endpoint.name,
	url: endpoint.url,
	events: endpoint.events,
	headers: endpoint.headers ?? {},
	include_response: endpoint.include_response,
	allow_private_network: endpoint.allow_private_network,
	disabled: endpoint.disabled,
	max_retries: endpoint.max_retries ?? 0,
	retry_backoff_initial_seconds: endpoint.retry_backoff_initial_seconds ?? 0,
	retry_backoff_max_seconds: endpoint.retry_backoff_max_seconds ?? 0,
	attempt_timeout_seconds: endpoint.attempt_timeout_seconds ?? 0,
	max_response_payload_kbs: endpoint.max_response_payload_kbs ?? 0,
	max_concurrent_deliveries: endpoint.max_concurrent_deliveries ?? 0,
	...overrides,
});

function WebhookActionsMenu({
	endpoint,
	hasUpdateAccess,
	hasDeleteAccess,
	onEdit,
	onRotate,
	onDelete,
	onViewDeliveries,
}: {
	endpoint: WebhookEndpoint;
	hasUpdateAccess: boolean;
	hasDeleteAccess: boolean;
	onEdit: (endpoint: WebhookEndpoint) => void;
	onRotate: (endpoint: WebhookEndpoint) => void;
	onDelete: (endpoint: WebhookEndpoint) => void;
	onViewDeliveries: (endpoint: WebhookEndpoint) => void;
}) {
	const { t } = useTranslation("governance");
	const { t: tCommon } = useTranslation("common");
	const [isOpen, setIsOpen] = useState(false);

	return (
		<DropdownMenu open={isOpen} onOpenChange={setIsOpen}>
			<DropdownMenuTrigger asChild>
				<Button
					variant="ghost"
					size="icon"
					className="h-8 w-8"
					aria-label={t("webhooks.actionsAria")}
					data-testid={`webhook-actions-btn-${endpoint.name}`}
				>
					<MoreHorizontal className="h-4 w-4" />
				</Button>
			</DropdownMenuTrigger>
			<DropdownMenuContent
				align="end"
				onCloseAutoFocus={(e) => {
					// Edit opens a Sheet; letting the dropdown restore focus to its
					// trigger fights the Sheet's autofocus, so hand focus off instead.
					e.preventDefault();
				}}
			>
				<DropdownMenuItem
					className="cursor-pointer"
					data-testid={`webhook-deliveries-btn-${endpoint.name}`}
					onSelect={(e) => {
						e.preventDefault();
						setIsOpen(false);
						onViewDeliveries(endpoint);
					}}
				>
					<History className="h-4 w-4" /> {t("webhooks.viewDeliveries")}
				</DropdownMenuItem>
				{hasUpdateAccess && (
					<DropdownMenuItem
						className="cursor-pointer"
						data-testid={`webhook-edit-btn-${endpoint.name}`}
						onSelect={(e) => {
							e.preventDefault();
							setIsOpen(false);
							onEdit(endpoint);
						}}
					>
						<PencilIcon className="h-4 w-4" /> {t("webhooks.actions.edit")}
					</DropdownMenuItem>
				)}
				{hasUpdateAccess && (
					<DropdownMenuItem
						className="cursor-pointer"
						data-testid={`webhook-rotate-btn-${endpoint.name}`}
						onSelect={(e) => {
							e.preventDefault();
							setIsOpen(false);
							onRotate(endpoint);
						}}
					>
						<RotateCcw className="h-4 w-4" /> {t("webhooks.actions.rotateSecret")}
					</DropdownMenuItem>
				)}
				{hasDeleteAccess && (
					<DropdownMenuItem
						variant="destructive"
						className="cursor-pointer"
						data-testid={`webhook-delete-btn-${endpoint.name}`}
						onSelect={(e) => {
							e.preventDefault();
							setIsOpen(false);
							onDelete(endpoint);
						}}
					>
						<Trash2 className="h-4 w-4" /> {t("webhooks.actions.delete")}
					</DropdownMenuItem>
				)}
			</DropdownMenuContent>
		</DropdownMenu>
	);
}

export default function WebhooksView() {
	const { t } = useTranslation("governance");
	const { t: tCommon } = useTranslation("common");
	const hasCreateAccess = useRbac(RbacResource.Governance, RbacOperation.Create);
	const hasUpdateAccess = useRbac(RbacResource.Governance, RbacOperation.Update);
	const hasDeleteAccess = useRbac(RbacResource.Governance, RbacOperation.Delete);
	const navigate = useNavigate();

	const handleViewDeliveries = useCallback(
		(endpoint: WebhookEndpoint) => {
			navigate({ to: "/workspace/webhooks/deliveries", search: { webhook_id: [endpoint.id] } as never });
		},
		[navigate],
	);

	const [urlState, setUrlState] = useQueryStates({
		q: parseAsString.withDefault(""),
		event: parseAsArrayOf(parseAsString).withDefault([]),
		status: parseAsArrayOf(parseAsString).withDefault([]),
		// Only paging pushes a history entry; search/filter edits use the default
		// replace so a back press doesn't walk through every keystroke.
		offset: parseAsInteger.withDefault(0).withOptions({ history: "push" }),
	});
	// The raw q drives the input for responsiveness; the debounced value
	// drives the server query.
	const debouncedSearch = useDebouncedValue(urlState.q, 300);
	// Ignore unrecognized status values, then both-or-neither means no filter.
	const selectedStatuses = urlState.status.filter((s) => VALID_WEBHOOK_STATUSES.has(s));
	const disabledFilter = selectedStatuses.length === 1 ? selectedStatuses[0] === "disabled" : undefined;
	// Drop any unrecognized event value before it reaches the server query.
	const selectedEvents = useMemo(() => urlState.event.filter((e): e is WebhookEvent => VALID_WEBHOOK_EVENTS.has(e)), [urlState.event]);
	// URL offset is user-editable; clamp to a non-negative, page-aligned value so
	// a hand-edited "?offset=-25" never 400s the query and blocks recovery.
	const offset = Math.max(0, Math.floor(urlState.offset / PAGE_SIZE) * PAGE_SIZE);

	const { data, isLoading, isFetching, error, refetch } = useGetWebhookEndpointsQuery(
		{
			search: debouncedSearch.trim() || undefined,
			events: selectedEvents.length ? selectedEvents : undefined,
			disabled: disabledFilter,
			limit: PAGE_SIZE,
			offset,
		},
		pollWhileVisible(POLLING_INTERVAL),
	);
	const [updateWebhookEndpoint] = useUpdateWebhookEndpointMutation();
	const [deleteWebhookEndpoint, { isLoading: isDeleting }] = useDeleteWebhookEndpointMutation();
	const [rotateWebhookEndpointSecret, { isLoading: isRotating }] = useRotateWebhookEndpointSecretMutation();
	const [testWebhookEndpoint] = useTestWebhookEndpointMutation();

	const [sheetOpen, setSheetOpen] = useState(false);
	const [editingEndpoint, setEditingEndpoint] = useState<WebhookEndpoint | null>(null);
	const [detailsEndpoint, setDetailsEndpoint] = useState<WebhookEndpoint | null>(null);
	const [deleteTarget, setDeleteTarget] = useState<WebhookEndpoint | null>(null);
	const [rotateTarget, setRotateTarget] = useState<WebhookEndpoint | null>(null);
	const [secretReveal, setSecretReveal] = useState<WebhookSecretReveal | null>(null);
	const [togglingIds, setTogglingIds] = useState<Set<string>>(new Set());
	const [testingIds, setTestingIds] = useState<Set<string>>(new Set());

	const endpoints = useMemo(() => data?.endpoints ?? [], [data]);
	const totalCount = data?.total_count ?? 0;
	const hasActiveFilters = urlState.q !== "" || urlState.event.length > 0 || urlState.status.length > 0;

	// Keep the URL offset valid: non-negative, page-aligned, and within the
	// current match set. Covers a hand-edited offset and a match set that
	// shrank below the current page (delete, narrowed filter).
	useEffect(() => {
		if (isLoading) return;
		const maxOffset = totalCount === 0 ? 0 : Math.floor((totalCount - 1) / PAGE_SIZE) * PAGE_SIZE;
		const normalized = Math.min(maxOffset, offset);
		if (normalized !== urlState.offset) {
			setUrlState({ offset: normalized || null });
		}
	}, [isLoading, totalCount, offset, urlState.offset, setUrlState]);

	const handleClearFilters = () => {
		setUrlState({ q: null, event: null, status: null, offset: null });
	};

	// Row data refreshes every poll; keep the open details sheet in sync.
	const liveDetailsEndpoint = useMemo(
		() => (detailsEndpoint ? (endpoints.find((e) => e.id === detailsEndpoint.id) ?? detailsEndpoint) : null),
		[detailsEndpoint, endpoints],
	);

	const handleAdd = () => {
		setEditingEndpoint(null);
		setSheetOpen(true);
	};
	useActionParam("create", handleAdd, { isOpen: sheetOpen, enabled: hasCreateAccess });

	const handleEdit = (endpoint: WebhookEndpoint) => {
		setEditingEndpoint(endpoint);
		setSheetOpen(true);
	};

	const handleToggle = async (endpoint: WebhookEndpoint, enabled: boolean) => {
		setTogglingIds((prev) => new Set(prev).add(endpoint.id));
		try {
			await updateWebhookEndpoint({ id: endpoint.id, data: toRequest(endpoint, { disabled: !enabled }) }).unwrap();
			toast.success(enabled ? t("webhooks.enabledSuccess") : t("webhooks.disabledSuccess"));
		} catch (err) {
			toast.error(getErrorMessage(err));
		} finally {
			setTogglingIds((prev) => {
				const next = new Set(prev);
				next.delete(endpoint.id);
				return next;
			});
		}
	};

	const handleTest = async (endpoint: WebhookEndpoint, event: WebhookEvent) => {
		setTestingIds((prev) => new Set(prev).add(endpoint.id));
		try {
			const result = await testWebhookEndpoint({ id: endpoint.id, event }).unwrap();
			if (result.delivered) {
				toast.success(t("webhooks.testDelivered", { code: result.receiver_status_code }));
			} else if (result.error) {
				toast.error(t("webhooks.testFailed", { error: result.error }));
			} else {
				toast.error(t("webhooks.testRejected", { code: result.receiver_status_code }));
			}
		} catch (err) {
			toast.error(getErrorMessage(err));
		} finally {
			setTestingIds((prev) => {
				const next = new Set(prev);
				next.delete(endpoint.id);
				return next;
			});
		}
	};

	const handleDelete = async () => {
		if (!deleteTarget) return;
		try {
			await deleteWebhookEndpoint(deleteTarget.id).unwrap();
			toast.success(t("webhooks.deleted"));
			if (detailsEndpoint?.id === deleteTarget.id) setDetailsEndpoint(null);
		} catch (err) {
			toast.error(getErrorMessage(err));
		} finally {
			setDeleteTarget(null);
		}
	};

	const handleRotate = async () => {
		if (!rotateTarget) return;
		try {
			const response = await rotateWebhookEndpointSecret(rotateTarget.id).unwrap();
			if (response.loaded === false) {
				toast.warning(t("webhooks.rotatedNotLoaded"));
			} else {
				toast.success(t("webhooks.rotated"));
			}
			setSecretReveal({ endpointName: response.endpoint.name, secret: response.secret });
		} catch (err) {
			toast.error(getErrorMessage(err));
		} finally {
			setRotateTarget(null);
		}
	};

	if (isLoading) {
		return <FullPageLoader />;
	}

	// A failed load must not masquerade as an empty workspace; the empty state
	// invites creating an endpoint, so a hidden fetch error could prompt a
	// duplicate. Only fatal when there is no data to fall back on; a transient
	// poll failure over cached rows keeps rendering the list.
	if (showLoadError(error, data)) {
		return (
			<LoadErrorView
				entity={tCommon("entities.webhookEndpoints")}
				error={error}
				onRetry={() => void refetch()}
				testId="webhooks-load-error"
			/>
		);
	}

	return (
		<div className="w-full space-y-4">
			{totalCount === 0 && !hasActiveFilters ? (
				<WebhooksEmptyState onAddClick={handleAdd} canCreate={hasCreateAccess} />
			) : (
				<>
					<PageTitle title={t("webhooks.title")}>{t("webhooks.description")}</PageTitle>

					<WebhooksFilterBar
						search={urlState.q}
						onSearchChange={(value) => setUrlState({ q: value || null, offset: 0 })}
						eventFilter={urlState.event}
						onEventFilterChange={(value) => setUrlState({ event: value.length ? value : null, offset: 0 })}
						statusFilter={urlState.status}
						onStatusFilterChange={(value) => setUrlState({ status: value.length ? value : null, offset: 0 })}
						hasActiveFilters={hasActiveFilters}
						onClearFilters={handleClearFilters}
						actions={
							<Tooltip>
								<TooltipTrigger asChild>
									<Button
										onClick={handleAdd}
										disabled={!hasCreateAccess}
										aria-label={t("webhooks.addEndpoint")}
										data-testid="create-webhook-btn"
										className="size-9 px-0 @5xl/webhooks-toolbar:w-auto @5xl/webhooks-toolbar:px-4"
									>
										<Plus className="h-4 w-4" />
										<span className="hidden @5xl/webhooks-toolbar:inline">{t("webhooks.addEndpoint")}</span>
									</Button>
								</TooltipTrigger>
								<TooltipContent>{t("webhooks.addEndpoint")}</TooltipContent>
							</Tooltip>
						}
					/>

					<div className={`overflow-auto rounded-sm border ${isFetching ? "opacity-70" : ""}`}>
						<Table data-testid="webhooks-table">
							<TableHeader className="bg-muted sticky top-0 z-10">
								<TableRow>
									<TableHead>{t("webhooks.columns.name")}</TableHead>
									<TableHead>{t("webhooks.columns.url")}</TableHead>
									<TableHead>{t("webhooks.columns.events")}</TableHead>
									<TableHead>{t("webhooks.columns.enabled")}</TableHead>
									<TableHead className={`bg-muted/50 sticky right-0 z-10 w-14 text-right ${PIN_SHADOW_RIGHT}`}></TableHead>
								</TableRow>
							</TableHeader>
							<TableBody>
								{endpoints.length === 0 ? (
									<TableRow>
										<TableCell colSpan={5} className="text-muted-foreground h-24 text-center">
											{t("webhooks.noMatch")}
										</TableCell>
									</TableRow>
								) : (
									endpoints.map((endpoint) => (
										<TableRow
											key={endpoint.id}
											className="group cursor-pointer"
											onClick={() => setDetailsEndpoint(endpoint)}
											data-testid={`webhook-row-${endpoint.name}`}
										>
											<TableCell className="font-medium">{endpoint.name}</TableCell>
											<TableCell>
												<code className="block max-w-[320px] truncate font-mono text-xs">{endpoint.url}</code>
											</TableCell>
											<TableCell>
												<div className="flex flex-wrap gap-1">
													{[...endpoint.events].sort().map((event) => (
														<Badge key={event} variant="outline" className="font-mono text-xs">
															{event}
														</Badge>
													))}
												</div>
											</TableCell>
											<TableCell onClick={(e) => e.stopPropagation()}>
												<Switch
													checked={!endpoint.disabled}
													disabled={!hasUpdateAccess || togglingIds.has(endpoint.id)}
													onCheckedChange={(checked) => void handleToggle(endpoint, checked)}
													data-testid={`webhook-enabled-switch-${endpoint.name}`}
												/>
											</TableCell>
											<TableCell
												className={`bg-card group-hover:bg-muted/50 sticky right-0 z-10 text-right ${PIN_SHADOW_RIGHT}`}
												onClick={(e) => e.stopPropagation()}
											>
												<WebhookActionsMenu
													endpoint={endpoint}
													hasUpdateAccess={hasUpdateAccess}
													hasDeleteAccess={hasDeleteAccess}
													onEdit={handleEdit}
													onRotate={setRotateTarget}
													onDelete={setDeleteTarget}
													onViewDeliveries={handleViewDeliveries}
												/>
											</TableCell>
										</TableRow>
									))
								)}
							</TableBody>
						</Table>
					</div>

					{totalCount > 0 && (
						<div className="flex shrink-0 items-center justify-between text-xs" data-testid="pagination">
							<div className="text-muted-foreground flex items-center gap-2">
								{t("webhooks.pagination.entries", {
									from: (offset + 1).toLocaleString(getLocale()),
									to: Math.min(offset + PAGE_SIZE, totalCount).toLocaleString(getLocale()),
									total: totalCount.toLocaleString(getLocale()),
								})}
							</div>
							<div className="flex items-center gap-2">
								<Button
									variant="ghost"
									size="sm"
									onClick={() => setUrlState({ offset: Math.max(0, offset - PAGE_SIZE) || null })}
									disabled={offset === 0}
									data-testid="webhooks-pagination-prev-btn"
									aria-label={t("webhooks.pagination.previousPage")}
								>
									<ChevronLeft className="size-3" />
								</Button>
								<div className="flex items-center gap-1">
									<span>{t("webhooks.pagination.page")}</span>
									<span>{Math.floor(offset / PAGE_SIZE) + 1}</span>
									<span>{t("webhooks.pagination.ofPages", { total: Math.ceil(totalCount / PAGE_SIZE) })}</span>
								</div>
								<Button
									variant="ghost"
									size="sm"
									onClick={() => setUrlState({ offset: offset + PAGE_SIZE })}
									disabled={offset + PAGE_SIZE >= totalCount}
									data-testid="webhooks-pagination-next-btn"
									aria-label={t("webhooks.pagination.nextPage")}
								>
									<ChevronRight className="size-3" />
								</Button>
							</div>
						</div>
					)}
				</>
			)}

			<WebhookSheet
				open={sheetOpen}
				endpoint={editingEndpoint}
				onClose={() => {
					setSheetOpen(false);
					setEditingEndpoint(null);
				}}
				onSecret={setSecretReveal}
			/>

			<WebhookDetailsSheet
				endpoint={liveDetailsEndpoint}
				isTesting={liveDetailsEndpoint ? testingIds.has(liveDetailsEndpoint.id) : false}
				canManage={hasUpdateAccess}
				onTest={(e, event) => void handleTest(e, event)}
				onClose={() => setDetailsEndpoint(null)}
			/>

			<WebhookSecretDialog reveal={secretReveal} onClose={() => setSecretReveal(null)} />

			<AlertDialog open={!!deleteTarget} onOpenChange={(open) => !open && setDeleteTarget(null)}>
				<AlertDialogContent>
					<AlertDialogHeader>
						<AlertDialogTitle>{t("webhooks.deleteTitle")}</AlertDialogTitle>
						<AlertDialogDescription>
							<Trans t={t} i18nKey="webhooks.deleteDescription" values={{ name: deleteTarget?.name }} components={{ b0: <b /> }} />
						</AlertDialogDescription>
					</AlertDialogHeader>
					<AlertDialogFooter>
						<AlertDialogCancel data-testid="webhook-delete-cancel-btn">{tCommon("cancel")}</AlertDialogCancel>
						<AlertDialogAction
							className="bg-destructive hover:bg-destructive/90"
							onClick={() => void handleDelete()}
							disabled={isDeleting}
							data-testid="webhook-delete-confirm-btn"
						>
							{tCommon("delete")}
						</AlertDialogAction>
					</AlertDialogFooter>
				</AlertDialogContent>
			</AlertDialog>

			<AlertDialog open={!!rotateTarget} onOpenChange={(open) => !open && setRotateTarget(null)}>
				<AlertDialogContent>
					<AlertDialogHeader>
						<AlertDialogTitle>{t("webhooks.rotateTitle")}</AlertDialogTitle>
						<AlertDialogDescription>
							<Trans t={t} i18nKey="webhooks.rotateDescription" values={{ name: rotateTarget?.name }} components={{ b0: <b /> }} />
						</AlertDialogDescription>
					</AlertDialogHeader>
					<AlertDialogFooter>
						<AlertDialogCancel data-testid="webhook-rotate-cancel-btn">{tCommon("cancel")}</AlertDialogCancel>
						<AlertDialogAction onClick={() => void handleRotate()} disabled={isRotating} data-testid="webhook-rotate-confirm-btn">
							{t("webhooks.actions.rotate")}
						</AlertDialogAction>
					</AlertDialogFooter>
				</AlertDialogContent>
			</AlertDialog>
		</div>
	);
}