import PageTitle from "@/components/pageTitle";
import FullPageLoader from "@/components/fullPageLoader";
import { LoadErrorView } from "@/components/loadErrorView";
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
import { getLocale } from "@/lib/i18n";
import { getCircuitBreakerStore, type CircuitBreakerStore } from "@/lib/registries/circuitBreaker";
import { getErrorMessage } from "@/lib/store";
import { CircuitBreakerCircuitState, CircuitBreakerPolicy, cooldownToDurationString } from "@/lib/types/circuitBreaker";
import { showLoadError } from "@/lib/utils/loadError";
import { useActionParam } from "@/hooks/useActionParam";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { MoreHorizontal, Pencil, Trash2 } from "lucide-react";
import { useMemo, useState } from "react";
import { Trans, useTranslation } from "react-i18next";
import { toast } from "sonner";
import { CircuitBreakerEmptyState } from "./circuitBreakerEmptyState";
import { CircuitBreakerSheet } from "./circuitBreakerSheet";

const STATE_POLLING_INTERVAL = 5_000;
const POLICIES_POLLING_INTERVAL = 10_000;

// PUT replaces the whole policy, so a toggle resends the current row as-is.
const toRequest = (policy: CircuitBreakerPolicy) => ({
	name: policy.name,
	enabled: policy.enabled,
	primary_provider: policy.primary_provider,
	primary_model: policy.primary_model,
	fallback_provider: policy.fallback_provider,
	fallback_model: policy.fallback_model,
	primary_key_ids: policy.primary_key_ids ?? [],
	condition: policy.condition,
	default_cooldown: cooldownToDurationString(policy.default_cooldown),
	cooldown_header: policy.cooldown_header,
});

function OpenCircuits({ circuits }: { circuits: Record<string, CircuitBreakerCircuitState> }) {
	const { t } = useTranslation("twsl");
	const entries = useMemo(() => Object.entries(circuits).sort(([a], [b]) => a.localeCompare(b)), [circuits]);

	return (
		<div className="rounded-sm border" data-testid="circuit-breaker-state">
			<div className="border-b px-4 py-3">
				<h2 className="text-sm font-medium">
					{t("circuitBreaker.openCircuits")} <Badge variant="secondary">{entries.length}</Badge>
				</h2>
			</div>
			{entries.length === 0 ? (
				<p className="text-muted-foreground px-4 py-3 text-sm">{t("circuitBreaker.noOpenCircuits")}</p>
			) : (
				<div className="divide-y">
					{entries.map(([key, state]) => {
						const separator = key.indexOf("\0");
						const policyName = separator >= 0 ? key.slice(0, separator) : key;
						const keyId = separator >= 0 ? key.slice(separator + 1) : undefined;
						return (
							<div key={key} className="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2 text-sm" data-testid={`open-circuit-${key}`}>
								<Badge variant="destructive">{t("circuitBreaker.open")}</Badge>
								<span className="font-medium">{policyName}</span>
								{keyId && <span className="text-muted-foreground">{t("circuitBreaker.subCircuit", { id: keyId })}</span>}
								{state.expires_at && (
									<span className="text-muted-foreground">
										{t("circuitBreaker.expiresAt", {
											at: new Date(state.expires_at).toLocaleString(getLocale()),
										})}
									</span>
								)}
								{state.cooldown !== undefined && <span className="text-muted-foreground">{cooldownToDurationString(state.cooldown)}</span>}
							</div>
						);
					})}
				</div>
			)}
		</div>
	);
}

export default function CircuitBreakerView() {
	const store = getCircuitBreakerStore();
	// OSS renders the fallback page; the injected twsl build registers the store.
	return store ? <CircuitBreakerViewWithStore store={store} /> : null;
}

function CircuitBreakerViewWithStore({ store }: { store: CircuitBreakerStore }) {
	const { t } = useTranslation("twsl");
	const { t: tCommon } = useTranslation("common");

	const useListPoliciesQuery = store.useListCircuitBreakerPoliciesQuery;
	const useStateQuery = store.useGetCircuitBreakerStateQuery;
	const useUpdatePolicyMutation = store.useUpdateCircuitBreakerPolicyMutation;
	const useDeletePolicyMutation = store.useDeleteCircuitBreakerPolicyMutation;
	const { data, isLoading, error, refetch } = useListPoliciesQuery(undefined, {
		pollingInterval: POLICIES_POLLING_INTERVAL,
	});
	const { data: stateData } = useStateQuery(undefined, {
		pollingInterval: STATE_POLLING_INTERVAL,
	});
	const [updatePolicy] = useUpdatePolicyMutation();
	const [deletePolicy, { isLoading: isDeleting }] = useDeletePolicyMutation();

	const canCreate = useRbac(RbacResource.CircuitBreaker, RbacOperation.Create);
	const canUpdate = useRbac(RbacResource.CircuitBreaker, RbacOperation.Update);
	const canDelete = useRbac(RbacResource.CircuitBreaker, RbacOperation.Delete);

	const [sheetOpen, setSheetOpen] = useState(false);
	const [editingPolicy, setEditingPolicy] = useState<CircuitBreakerPolicy | null>(null);
	const [deleteTarget, setDeleteTarget] = useState<CircuitBreakerPolicy | null>(null);
	const [togglingNames, setTogglingNames] = useState<Set<string>>(new Set());

	const policies = useMemo(() => data?.policies ?? [], [data]);
	const circuits = useMemo(() => stateData?.circuits ?? {}, [stateData]);

	const handleAdd = () => {
		setEditingPolicy(null);
		setSheetOpen(true);
	};
	useActionParam("create", handleAdd, { isOpen: sheetOpen, enabled: canCreate });

	const handleEdit = (policy: CircuitBreakerPolicy) => {
		setEditingPolicy(policy);
		setSheetOpen(true);
	};

	const handleToggle = async (policy: CircuitBreakerPolicy, enabled: boolean) => {
		setTogglingNames((prev) => new Set(prev).add(policy.name));
		try {
			await updatePolicy({ name: policy.name, data: { ...toRequest(policy), enabled } }).unwrap();
			toast.success(enabled ? t("circuitBreaker.enabledSuccess") : t("circuitBreaker.disabledSuccess"));
		} catch (err) {
			toast.error(getErrorMessage(err));
		} finally {
			setTogglingNames((prev) => {
				const next = new Set(prev);
				next.delete(policy.name);
				return next;
			});
		}
	};

	const handleDelete = async () => {
		if (!deleteTarget) return;
		try {
			await deletePolicy(deleteTarget.name).unwrap();
			toast.success(t("circuitBreaker.deleted"));
		} catch (err) {
			toast.error(getErrorMessage(err));
		} finally {
			setDeleteTarget(null);
		}
	};

	if (isLoading) {
		return <FullPageLoader />;
	}
	if (showLoadError(error, data)) {
		return (
			<LoadErrorView entity={t("circuitBreaker.title")} error={error} onRetry={() => void refetch()} testId="circuit-breaker-load-error" />
		);
	}

	return (
		<div className="w-full space-y-4">
			{policies.length === 0 ? (
				<CircuitBreakerEmptyState onAddClick={handleAdd} canCreate={canCreate} />
			) : (
				<>
					<PageTitle title={t("circuitBreaker.title")}>{t("circuitBreaker.description")}</PageTitle>
					<div className="flex justify-end">
						<Button onClick={handleAdd} disabled={!canCreate} data-testid="create-circuit-breaker-btn">
							{t("circuitBreaker.addPolicy")}
						</Button>
					</div>

					<div className="overflow-auto rounded-sm border">
						<Table data-testid="circuit-breaker-table">
							<TableHeader className="bg-muted sticky top-0 z-10">
								<TableRow>
									<TableHead>{t("circuitBreaker.columns.name")}</TableHead>
									<TableHead>{t("circuitBreaker.columns.primary")}</TableHead>
									<TableHead>{t("circuitBreaker.columns.fallback")}</TableHead>
									<TableHead>{t("circuitBreaker.columns.signals")}</TableHead>
									<TableHead>{t("circuitBreaker.columns.cooldown")}</TableHead>
									<TableHead>{t("circuitBreaker.columns.status")}</TableHead>
									<TableHead className="text-right">{t("circuitBreaker.columns.actions")}</TableHead>
								</TableRow>
							</TableHeader>
							<TableBody>
								{policies.map((policy) => (
									<TableRow key={policy.name} data-testid={`circuit-breaker-row-${policy.name}`}>
										<TableCell className="font-medium">{policy.name}</TableCell>
										<TableCell>
											{policy.primary_provider} / {policy.primary_model}
										</TableCell>
										<TableCell>
											{policy.fallback_provider} / {policy.fallback_model}
										</TableCell>
										<TableCell>
											{policy.condition.operator} · {policy.condition.signals.length}
										</TableCell>
										<TableCell>{cooldownToDurationString(policy.default_cooldown)}</TableCell>
										<TableCell>
											<Switch
												checked={policy.enabled}
												disabled={!canUpdate || togglingNames.has(policy.name)}
												onCheckedChange={(enabled) => void handleToggle(policy, enabled)}
												aria-label={t("circuitBreaker.enabled")}
												data-testid={`circuit-breaker-enabled-${policy.name}`}
											/>
										</TableCell>
										<TableCell className="text-right">
											<DropdownMenu>
												<DropdownMenuTrigger asChild>
													<Button
														variant="ghost"
														size="icon"
														aria-label={t("circuitBreaker.actionsAria")}
														data-testid={`circuit-breaker-actions-${policy.name}`}
													>
														<MoreHorizontal className="h-4 w-4" />
													</Button>
												</DropdownMenuTrigger>
												<DropdownMenuContent align="end">
													<DropdownMenuItem
														className="cursor-pointer"
														disabled={!canUpdate}
														onClick={() => handleEdit(policy)}
														data-testid={`circuit-breaker-edit-${policy.name}`}
													>
														<Pencil className="mr-2 h-4 w-4" />
														{tCommon("edit")}
													</DropdownMenuItem>
													<DropdownMenuItem
														className="text-destructive cursor-pointer"
														disabled={!canDelete}
														onClick={() => setDeleteTarget(policy)}
														data-testid={`circuit-breaker-delete-${policy.name}`}
													>
														<Trash2 className="mr-2 h-4 w-4" />
														{tCommon("delete")}
													</DropdownMenuItem>
												</DropdownMenuContent>
											</DropdownMenu>
										</TableCell>
									</TableRow>
								))}
							</TableBody>
						</Table>
					</div>

					<OpenCircuits circuits={circuits} />
				</>
			)}

			<CircuitBreakerSheet open={sheetOpen} policy={editingPolicy} onClose={() => setSheetOpen(false)} />

			<AlertDialog open={!!deleteTarget} onOpenChange={(open) => !open && setDeleteTarget(null)}>
				<AlertDialogContent data-testid="circuit-breaker-delete-dialog">
					<AlertDialogHeader>
						<AlertDialogTitle>{t("circuitBreaker.deleteTitle")}</AlertDialogTitle>
						<AlertDialogDescription>
							<Trans t={t} i18nKey="circuitBreaker.deleteDescription" values={{ name: deleteTarget?.name }} components={{ b0: <b /> }} />
						</AlertDialogDescription>
					</AlertDialogHeader>
					<AlertDialogFooter>
						<AlertDialogCancel data-testid="circuit-breaker-delete-cancel-btn">{tCommon("cancel")}</AlertDialogCancel>
						<AlertDialogAction onClick={() => void handleDelete()} disabled={isDeleting} data-testid="circuit-breaker-delete-confirm-btn">
							{isDeleting ? t("circuitBreaker.deleting") : tCommon("delete")}
						</AlertDialogAction>
					</AlertDialogFooter>
				</AlertDialogContent>
			</AlertDialog>
		</div>
	);
}