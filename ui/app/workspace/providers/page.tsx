import ModelProviderConfig from "@/app/workspace/providers/views/modelProviderConfig";
import FullPageLoader from "@/components/fullPageLoader";
import { LoadErrorView } from "@/components/loadErrorView";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { MultiSelect } from "@/components/ui/multiSelect";
import { LazyMount, usePrefetchWhenIdle } from "@/components/ui/lazyMount";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import { TruncatedLabel } from "@/components/ui/truncatedLabel";
import { useIsMobile } from "@/hooks/use-mobile";
import { DefaultNetworkConfig, DefaultPerformanceConfig } from "@/lib/constants/config";
import { ProviderIconType, RenderProviderIcon } from "@/lib/constants/icons";
import { HiddenProviders, ProviderLabels, ProviderNames, VisibleProviderNames } from "@/lib/constants/logs";
import { useDismissedProviderCollisions } from "@/lib/hooks/useDismissedProviderCollisions";
import {
	getErrorMessage,
	setSelectedProvider,
	useAppDispatch,
	useAppSelector,
	useCreateProviderMutation,
	useGetProvidersQuery,
	useLazyGetProviderQuery,
} from "@/lib/store";
import { KnownProvider, ModelProvider, ModelProviderName, ProviderStatus } from "@/lib/types/config";
import { cn } from "@/lib/utils";
import { decisionProviderIconKey } from "@/lib/utils/decisionModelProviders";
import { CLOUDFLARE_PROVIDER, isMigratableCloudflareProvider } from "@/lib/utils/cloudflareMigration";
import { DATABRICKS_PROVIDER, isCustomDatabricksProvider } from "@/lib/utils/databricksMigration";
import { collectTags, hasAllTags } from "@/lib/utils/metadataTags";
import { showLoadError } from "@/lib/utils/loadError";
import { findCustomProviderCollisions, normalizeProviderName } from "@/lib/utils/providerCollision";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { useNavigate } from "@tanstack/react-router";
import { AlertCircle, ArrowLeft, Server } from "lucide-react";
import { parseAsSafeArrayOf } from "@/lib/queryParamsParser";
import { useQueryState } from "nuqs";
import { lazy, Suspense, useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import { AddProviderDropdown } from "./views/addProviderDropdown";
import { ProvidersEmptyState } from "./views/providersEmptyState";

const loadAddCustomProviderSheet = () => import("./dialogs/addNewCustomProviderSheet");
const loadConfirmDeleteProviderDialog = () => import("./dialogs/confirmDeleteProviderDialog");
const loadConfirmRedirectionDialog = () => import("./dialogs/confirmRedirection");
const loadCloudflareMigrationDialog = () => import("./dialogs/cloudflareMigrationDialog");
const loadDatabricksMigrationDialog = () => import("./dialogs/databricksMigrationDialog");
const loadFirstPartyProviderAvailableDialog = () => import("./dialogs/firstPartyProviderAvailableDialog");

const AddCustomProviderSheet = lazy(loadAddCustomProviderSheet);
const ConfirmDeleteProviderDialog = lazy(loadConfirmDeleteProviderDialog);
const ConfirmRedirectionDialog = lazy(loadConfirmRedirectionDialog);
const CloudflareMigrationDialog = lazy(loadCloudflareMigrationDialog);
const DatabricksMigrationDialog = lazy(loadDatabricksMigrationDialog);
const FirstPartyProviderAvailableDialog = lazy(loadFirstPartyProviderAvailableDialog);

export default function Providers() {
	usePrefetchWhenIdle(
		loadAddCustomProviderSheet,
		loadConfirmDeleteProviderDialog,
		loadConfirmRedirectionDialog,
		loadCloudflareMigrationDialog,
		loadDatabricksMigrationDialog,
		loadFirstPartyProviderAvailableDialog,
	);
	const isMobile = useIsMobile();
	const dispatch = useAppDispatch();
	const navigate = useNavigate();
	const hasProvidersAccess = useRbac(RbacResource.ModelProvider, RbacOperation.View);
	const hasSettingsOnly = useRbac(RbacResource.Settings, RbacOperation.View);
	const hasProviderCreateAccess = useRbac(RbacResource.ModelProvider, RbacOperation.Create);

	const { t } = useTranslation("models");
	const { t: tCommon } = useTranslation("common");

	// Redirect Settings-only users to Custom pricing tab
	useEffect(() => {
		if (!hasProvidersAccess && hasSettingsOnly) {
			navigate({ to: "/workspace/custom-pricing", replace: true });
		}
	}, [hasProvidersAccess, hasSettingsOnly, navigate]);

	const selectedProvider = useAppSelector((state) => state.provider.selectedProvider);
	const providerFormIsDirty = useAppSelector((state) => state.provider.isDirty);

	const [showRedirectionDialog, setShowRedirectionDialog] = useState(false);
	const [showDeleteProviderDialog, setShowDeleteProviderDialog] = useState(false);
	const [pendingRedirection, setPendingRedirection] = useState<string | undefined>(undefined);
	const [showCustomProviderSheet, setShowCustomProviderSheet] = useState(false);
	const [mobileDetailOpen, setMobileDetailOpen] = useState(false);
	const [provider, setProvider] = useQueryState("provider");
	// Tag filter for the providers list only; selection and the redirects below still see every provider.
	const [tagFilter, setTagFilter] = useQueryState("tags", parseAsSafeArrayOf.withDefault([]));
	const { dismissed: dismissedCollisions, dismiss: dismissCollision, hydrated: collisionsHydrated } = useDismissedProviderCollisions();
	const [handledCollisions, setHandledCollisions] = useState<Set<string>>(() => new Set());
	// Custom Databricks or Cloudflare provider the user chose not to migrate for now; cleared on every re-selection.
	const [migrationDeferredFor, setMigrationDeferredFor] = useState<string | undefined>(undefined);
	// The migration dialog is pinned to the provider it opened for: the source disappears from the
	// list mid-migration, and the dialog must survive that.
	const [migrationSession, setMigrationSession] = useState<{ provider: ModelProvider; target: ModelProviderName } | undefined>(undefined);

	const MigrationDialog = migrationSession?.target === CLOUDFLARE_PROVIDER ? CloudflareMigrationDialog : DatabricksMigrationDialog;

	const { data: savedProviders, isLoading: isLoadingProviders, error: providersError, refetch: refetchProviders } = useGetProvidersQuery();
	const [getProvider, { isLoading: isLoadingProvider }] = useLazyGetProviderQuery();
	const [createProvider] = useCreateProviderMutation();

	const configuredProviders = (savedProviders ?? []).slice().sort((a, b) => a.name.localeCompare(b.name));
	const configuredProviderNamesArr = configuredProviders.map((p) => p.name);
	const configuredProviderNamesKey = JSON.stringify(configuredProviderNamesArr);
	const existingInSidebarNames = new Set(configuredProviders.map((p) => p.name));
	const availableTags = collectTags(configuredProviders);
	const listedProviders = configuredProviders.filter((p) => hasAllTags(p.tags, tagFilter));

	const knownProviders = VisibleProviderNames.map((name) => ({ name }));

	// Custom providers whose name matches a provider that is now supported natively.
	// Databricks, and a custom "cloudflare" on Workers AI, are excluded: they get the guided migration
	// dialog below instead of the advisory one.
	// Hidden (unreleased) providers are excluded too, since the user cannot add them yet.
	const activeCollision = collisionsHydrated
		? findCustomProviderCollisions(configuredProviders).find((c) => {
				const key = normalizeProviderName(c.customName);
				const source = configuredProviders.find((p) => p.name === c.customName);
				return (
					c.knownProvider !== DATABRICKS_PROVIDER &&
					!(source && isMigratableCloudflareProvider(source)) &&
					!HiddenProviders.has(c.knownProvider) &&
					!dismissedCollisions.has(key) &&
					!handledCollisions.has(key)
				);
			})
		: undefined;

	// Open the migration dialog when the selected provider is a custom provider named exactly
	// "databricks", or one named exactly "cloudflare" that points at Workers AI, unless the user
	// deferred it for this selection.
	useEffect(() => {
		if (migrationSession || !selectedProvider || provider !== selectedProvider.name || isLoadingProvider) return;
		if (migrationDeferredFor === selectedProvider.name) return;
		if (isCustomDatabricksProvider(selectedProvider)) setMigrationSession({ provider: selectedProvider, target: DATABRICKS_PROVIDER });
		else if (isMigratableCloudflareProvider(selectedProvider))
			setMigrationSession({ provider: selectedProvider, target: CLOUDFLARE_PROVIDER });
	}, [migrationSession, selectedProvider, provider, isLoadingProvider, migrationDeferredFor]);

	useEffect(() => {
		setMigrationDeferredFor(undefined);
	}, [provider]);

	useEffect(() => {
		if (!provider) return;
		const newSelectedProvider = configuredProviders.find((p) => p.name === provider);
		if (newSelectedProvider) {
			dispatch(setSelectedProvider(newSelectedProvider));
		}
		getProvider(provider)
			.unwrap()
			.then((providerInfo) => {
				dispatch(setSelectedProvider(providerInfo));
			})
			.catch((err) => {
				if (err.status === 404) {
					dispatch(
						setSelectedProvider({
							name: provider as ModelProviderName,

							concurrency_and_buffer_size: DefaultPerformanceConfig,
							network_config: DefaultNetworkConfig,
							custom_provider_config: undefined,
							proxy_config: undefined,
							send_back_raw_request: undefined,
							send_back_raw_response: undefined,
							provider_status: "error",
						}),
					);
					return;
				}
				toast.error(t("providers.somethingWentWrong"), {
					description: t("providers.getConfigError", { message: getErrorMessage(err) }),
				});
			});
	}, [provider, isLoadingProviders]);

	useEffect(() => {
		if (selectedProvider || configuredProviders.length === 0 || provider) return;
		setProvider(configuredProviders[0].name);
		// eslint-disable-next-line react-hooks/exhaustive-deps
	}, [selectedProvider, configuredProviderNamesKey]);

	// A provider in the URL is a direct link to its detail view on small screens.
	useEffect(() => {
		if (isMobile && provider) {
			setMobileDetailOpen(true);
		}
	}, [isMobile, provider]);

	// When current provider is no longer configured (e.g. all keys deleted), switch to another configured provider.
	// Held off while a Databricks migration is in progress: it removes the current provider on purpose.
	useEffect(() => {
		if (!provider || configuredProviderNamesArr.length === 0 || migrationSession) return;
		const isCurrentConfigured = configuredProviderNamesArr.includes(provider as ModelProviderName);
		if (!isCurrentConfigured) {
			setProvider(configuredProviderNamesArr[0]);
		}
		// eslint-disable-next-line react-hooks/exhaustive-deps
	}, [provider, configuredProviderNamesKey, migrationSession]);

	if (!hasProvidersAccess && hasSettingsOnly) {
		return <FullPageLoader />;
	}
	if (isLoadingProviders) {
		return <FullPageLoader />;
	}
	if (showLoadError(providersError, savedProviders)) {
		return (
			<div className="mx-auto w-full max-w-7xl">
				<LoadErrorView
					entity={tCommon("entities.providers")}
					error={providersError}
					onRetry={() => void refetchProviders()}
					testId="providers-load-error"
				/>
			</div>
		);
	}

	const handleSelectKnownProvider = async (name: string) => {
		try {
			await createProvider({ provider: name as ModelProviderName }).unwrap();
			setProvider(name);
		} catch (err: any) {
			if (err?.status === 409) {
				setProvider(name);
				return;
			}
			toast.error(t("providers.failedToAdd"), {
				description: getErrorMessage(err),
			});
		}
	};

	const handleCollisionProceed = () => {
		if (!activeCollision) return;
		setHandledCollisions((prev) => new Set(prev).add(normalizeProviderName(activeCollision.customName)));
		if (providerFormIsDirty) {
			setPendingRedirection(activeCollision.customName);
			setShowRedirectionDialog(true);
			return;
		}
		setProvider(activeCollision.customName);
		if (isMobile) setMobileDetailOpen(true);
	};

	if (configuredProviders.length === 0) {
		return (
			<div className="mx-auto w-full max-w-7xl">
				<ProvidersEmptyState
					addProviderDropdown={
						<AddProviderDropdown
							disabled={!hasProviderCreateAccess}
							existingInSidebar={existingInSidebarNames}
							knownProviders={knownProviders}
							onSelectKnownProvider={handleSelectKnownProvider}
							onAddCustomProvider={() => setShowCustomProviderSheet(true)}
							onCustomProviderPrefetch={() => void loadAddCustomProviderSheet()}
							variant="empty"
						/>
					}
				/>
				<LazyMount open={showCustomProviderSheet}>
					<AddCustomProviderSheet
						show={showCustomProviderSheet}
						onClose={() => setShowCustomProviderSheet(false)}
						onSave={(providerName) => {
							setTimeout(() => setProvider(providerName), 300);
							setShowCustomProviderSheet(false);
						}}
					/>
				</LazyMount>
			</div>
		);
	}

	return (
		<div className="flex h-full w-full min-w-0 flex-col gap-4 p-4 md:flex-row md:p-0">
			<LazyMount open={showDeleteProviderDialog}>
				<ConfirmDeleteProviderDialog
					provider={selectedProvider!}
					show={showDeleteProviderDialog}
					onCancel={() => setShowDeleteProviderDialog(false)}
					onDelete={() => {
						const next = configuredProviders.filter((p) => p.name !== selectedProvider?.name)[0];
						setProvider(next?.name ?? null);
						setShowDeleteProviderDialog(false);
					}}
				/>
			</LazyMount>
			{migrationSession && (
				<Suspense fallback={null}>
					<MigrationDialog
						show
						provider={migrationSession.provider}
						onDeferred={() => {
							setMigrationDeferredFor(migrationSession.provider.name);
							setMigrationSession(undefined);
						}}
						onMigrated={() => {
							setMigrationDeferredFor(undefined);
							setMigrationSession(undefined);
							setProvider(migrationSession.target);
							if (isMobile) setMobileDetailOpen(true);
						}}
					/>
				</Suspense>
			)}
			{activeCollision && !migrationSession && (
				<Suspense fallback={null}>
					<FirstPartyProviderAvailableDialog
						show
						customProviderName={activeCollision.customName}
						knownProvider={activeCollision.knownProvider}
						onDismiss={() => dismissCollision(activeCollision.customName)}
						onProceed={handleCollisionProceed}
					/>
				</Suspense>
			)}
			<LazyMount open={showRedirectionDialog}>
				<ConfirmRedirectionDialog
					show={showRedirectionDialog}
					onCancel={() => setShowRedirectionDialog(false)}
					onContinue={() => {
						setShowRedirectionDialog(false);
						if (pendingRedirection) setProvider(pendingRedirection);
						setPendingRedirection(undefined);
					}}
				/>
			</LazyMount>
			<LazyMount open={showCustomProviderSheet}>
				<AddCustomProviderSheet
					show={showCustomProviderSheet}
					onClose={() => setShowCustomProviderSheet(false)}
					onSave={(providerName) => {
						setTimeout(() => setProvider(providerName), 300);
						setShowCustomProviderSheet(false);
					}}
				/>
			</LazyMount>
			<div
				className={cn(
					"w-full flex-col md:flex md:h-[calc(var(--app-content-viewport)_-_55px)] md:w-[300px]",
					mobileDetailOpen ? "hidden" : "flex",
				)}
			>
				<TooltipProvider>
					<div className="flex min-h-0 flex-1 flex-col rounded-md bg-zinc-50/50 md:p-4 md:pb-0 dark:bg-zinc-800/20">
						{/* Pinned lane title */}
						<div className="text-muted-foreground mb-2 shrink-0 text-xs font-medium">{t("providers.configuredProviders")}</div>
						{(availableTags.length > 0 || tagFilter.length > 0) && (
							<div className="mb-2 shrink-0">
								<MultiSelect
									data-testid="providers-tag-filter"
									options={collectTags([...configuredProviders, { tags: tagFilter }]).map((tag) => ({ label: tag, value: tag }))}
									defaultValue={tagFilter}
									resetOnDefaultValueChange
									onValueChange={(values) => setTagFilter(values.length > 0 ? values : null)}
									placeholder="Filter by tags"
									emptyIndicator="No tags found."
									maxCount={2}
									className="border-input text-foreground hover:bg-accent hover:text-accent-foreground min-h-8 rounded-sm bg-transparent text-xs font-normal"
								/>
							</div>
						)}

						{/* Configured providers (standard with keys + custom): the only scrolling region */}
						<div className="custom-scrollbar min-h-0 flex-1 overflow-y-auto">
							{listedProviders.length > 0 ? (
								listedProviders.map((p) => {
									const isCustom = !!p.custom_provider_config || !ProviderNames.includes(p.name as KnownProvider);
									const label = isCustom ? p.name : ProviderLabels[p.name as keyof typeof ProviderLabels];
									const selectProviderItem = () => {
										if (providerFormIsDirty) {
											setPendingRedirection(p.name);
											setShowRedirectionDialog(true);
											return;
										}
										setProvider(p.name);
										if (isMobile) setMobileDetailOpen(true);
									};
									return (
										<div
											key={p.name}
											data-testid={`provider-item-${p.name.replace(/[^a-z0-9]+/gi, "-").toLowerCase()}`}
											className={cn(
												"mb-1 flex h-8 w-full min-w-0 cursor-pointer items-center gap-2 rounded-sm border px-3 text-sm",
												selectedProvider?.name === p.name
													? "bg-secondary opacity-100 hover:opacity-100"
													: "hover:bg-secondary cursor-pointer border-transparent opacity-100 hover:border",
											)}
											role="button"
											tabIndex={0}
											onClick={(e) => {
												e.preventDefault();
												e.stopPropagation();
												selectProviderItem();
											}}
											onKeyDown={(e) => {
												if (e.target !== e.currentTarget) return;
												if (e.key === "Enter" || e.key === " ") {
													e.preventDefault();
													selectProviderItem();
												}
											}}
										>
											{/* A custom provider has no logo of its own, so it shows its base format's. Decision-model
											    providers (Laya, Nimble, Clef) are the one exception: they get their model family's logo
											    instead of Typesafe's. See lib/utils/decisionModelProviders.ts; that logic is specific to the
											    decision models that classifier routers use, not a general custom-provider icon. */}
											<RenderProviderIcon
												provider={
													(isCustom
														? (decisionProviderIconKey(p) ?? p.custom_provider_config?.base_provider_type)
														: p.name) as ProviderIconType
												}
												size="sm"
												className="h-4 w-4 shrink-0"
											/>
											<TruncatedLabel className="flex-1 text-sm">{label}</TruncatedLabel>
											<ProviderTagBadges tags={p.tags} />
											<KeyDiscoveryFailedBadge provider={p} />
											<ProviderStatusBadge status={p.provider_status} />
											{isCustom && (
												<Badge variant="secondary" className="text-muted-foreground ml-auto shrink-0 px-1.5 py-0.5 text-[10px] font-bold">
													{t("providers.customBadge")}
												</Badge>
											)}
										</div>
									);
								})
							) : (
								<div data-testid="providers-lane-empty" className="flex flex-col items-center justify-center gap-2 px-4 py-8 text-center">
									<Server className="text-muted-foreground h-8 w-8" strokeWidth={1} />
									<div className="text-muted-foreground text-xs">
										{tagFilter.length > 0 ? "No providers carry all of the selected tags" : t("providers.laneEmpty")}
									</div>
								</div>
							)}

							{/* Add action: follows the last provider, sticks to the bottom once the list overflows */}
							{hasProviderCreateAccess ? (
								<div className="sticky bottom-0 bg-zinc-50/50 backdrop-blur-sm dark:bg-zinc-800/20">
									<AddProviderDropdown
										disabled={!hasProviderCreateAccess}
										existingInSidebar={existingInSidebarNames}
										knownProviders={knownProviders}
										onSelectKnownProvider={handleSelectKnownProvider}
										onAddCustomProvider={() => setShowCustomProviderSheet(true)}
										onCustomProviderPrefetch={() => void loadAddCustomProviderSheet()}
									/>
								</div>
							) : null}
						</div>
					</div>
				</TooltipProvider>
			</div>
			<div className={cn("min-w-0 w-full", mobileDetailOpen ? "block" : "hidden md:block")}>
				<Button variant="ghost" size="sm" className="mb-3 -ml-2 md:hidden" onClick={() => setMobileDetailOpen(false)}>
					<ArrowLeft className="size-4" />
					{t("providers.title")}
				</Button>
				{isLoadingProvider && (
					<div className="bg-muted/10 flex w-full items-center justify-center rounded-md md:max-h-[calc(var(--app-content-viewport)_-_300px)]">
						<FullPageLoader />
					</div>
				)}
				{!selectedProvider && (
					<div className="bg-muted/10 flex w-full items-center justify-center rounded-md md:max-h-[calc(var(--app-content-viewport)_-_300px)]">
						<div className="text-muted-foreground text-sm">{t("providers.selectProvider")}</div>
					</div>
				)}
				{!isLoadingProvider && selectedProvider && (
					<ModelProviderConfig
						provider={selectedProvider}
						onRequestDelete={() => setShowDeleteProviderDialog(true)}
						onDeletePrefetch={() => void loadConfirmDeleteProviderDialog()}
					/>
				)}
			</div>
		</div>
	);
}

function ProviderStatusBadge({ status }: { status: ProviderStatus }) {
	const { t } = useTranslation("models");
	return status != "active" ? (
		<Tooltip>
			<TooltipTrigger>
				<AlertCircle className="h-3 w-3" />
			</TooltipTrigger>
			<TooltipContent>{status === "error" ? t("providers.statusInitError") : t("providers.statusDeleted")}</TooltipContent>
		</Tooltip>
	) : null;
}

function KeyDiscoveryFailedBadge({
	provider,
}: {
	provider: {
		status?: string;
		description?: string;
	};
}) {
	const { t } = useTranslation("models");
	const providerFailed = provider.status === "list_models_failed";

	if (!providerFailed) return null;

	return (
		<Tooltip>
			<TooltipTrigger>
				<AlertCircle className="h-3 w-3" />
			</TooltipTrigger>
			<TooltipContent>{provider.description || t("providers.discoveryFailed")}</TooltipContent>
		</Tooltip>
	);
}

// Shows the first tag inline and the rest behind a "+N" tooltip, keeping list rows one line.
function ProviderTagBadges({ tags }: { tags?: string[] }) {
	if (!tags || tags.length === 0) return null;
	const [first, ...rest] = tags;
	return (
		<span className="flex shrink-0 items-center gap-1" data-testid="provider-item-tags">
			<Badge variant="outline" className="max-w-20 truncate px-1.5 py-0 text-[10px] font-normal">
				{first}
			</Badge>
			{rest.length > 0 && (
				<Tooltip>
					<TooltipTrigger asChild>
						<Badge variant="outline" className="px-1.5 py-0 text-[10px] font-normal">
							+{rest.length}
						</Badge>
					</TooltipTrigger>
					<TooltipContent>{rest.join(", ")}</TooltipContent>
				</Tooltip>
			)}
		</span>
	);
}