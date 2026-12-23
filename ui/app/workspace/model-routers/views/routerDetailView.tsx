import FullPageLoader from "@/components/fullPageLoader";
import PageTitle from "@/components/pageTitle";
import { Button } from "@/components/ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdownMenu";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useFeatureFlag } from "@/hooks/useFeatureFlag";
import { FEATURE_FLAGS } from "@/lib/constants/featureFlags";
import { getErrorMessage } from "@/lib/store";
import {
	useDeleteModelRouterMutation,
	useGetComplexityImpactCheckQuery,
	useGetModelRouterQuery,
	useUpdateModelRouterMutation,
} from "@/lib/store/apis/governanceApi";
import { isConditionalRouter } from "@/lib/types/modelRouters";
import { decisionCheckBaseline, draftTestable, impactCheckEnded, stagingWaitsForSettings, TIER_LIST_KEYS } from "./suggestions.utils";
import SuggestionsDraftBar from "./suggestionsDraftBar";
import { CHECK_POLL_MS, impactCheckParser, useImpactCheckStart, useSelectedCheckFollowsDraft } from "./suggestionImpactCheckView";
import SuggestionsTab, { suggestionsViewParser } from "./suggestionsTab";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { Link } from "@tanstack/react-router";
import { ArrowLeft, MoreHorizontal, Pencil, ScrollText, Trash2 } from "lucide-react";
import { parseAsStringLiteral, useQueryState } from "nuqs";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import { ConfigurationTab } from "./configurationTab";
import { DeleteConfirmDialog } from "./formParts";
import { OverviewTab } from "./overviewTab";
import { RouterConfigurationSheets } from "./routerConfigurationEditor";
import { RouterSheet } from "./routerSheet";
import { useRouterConfigForm } from "./useRouterConfigForm";
import { TrafficPeriodPicker } from "./trafficPeriodPicker";
import { trafficLogsSearch, useRouterTraffic, useTrafficFilter } from "./useRouterTraffic";

export const ROUTER_TABS = ["overview", "configuration", "suggestions"] as const;
export type RouterTab = (typeof ROUTER_TABS)[number];

// A count beside a tab's name, as the project page shows them.
function TabCount({ children }: { children: React.ReactNode }) {
	return <span className="text-muted-foreground ml-1 font-mono text-xs">{children}</span>;
}

interface RouterDetailViewProps {
	routerId: string;
	onBack: () => void;
}

// RouterDetailView is one model router's page, laid out like a project's: the
// router's name in the topbar, its tabs, and beside them its actions (the
// requests it took, editing it, deleting it). The router is edited in its
// sheet: its details, which requests it takes and where it sends them. Only a
// classifier router has more to set up, its classifier and its suggestions,
// and each has a tab; a conditional router's page is its overview alone, with
// no tab bar. A save that turns it on lands on the overview, whose status line
// then says it is taking requests.
export default function RouterDetailView({ routerId, onBack }: RouterDetailViewProps) {
	const { t } = useTranslation("models");
	const { t: tc } = useTranslation("common");
	const { t: tmr } = useTranslation("models", { keyPrefix: "routing.modelRouters" });
	const canUpdate = useRbac(RbacResource.Routers, RbacOperation.Update);
	const canDelete = useRbac(RbacResource.Routers, RbacOperation.Delete);
	// The period the overview's figures cover, kept in the URL, and what every
	// router took over it, read in one call.
	const trafficFilter = useTrafficFilter();
	const traffic = useRouterTraffic(trafficFilter.window);
	const [tab, setTab] = useQueryState("tab", parseAsStringLiteral(ROUTER_TABS).withDefault("overview").withOptions({ history: "push" }));
	const [suggestionsView, setSuggestionsView] = useQueryState("view", suggestionsViewParser);
	// The suggestions dashboard ships behind a flag; their APIs work either way.
	const suggestionsFlagOn = useFeatureFlag(FEATURE_FLAGS.phraseSuggestions);
	const { data, isLoading, error, refetch } = useGetModelRouterQuery(routerId, { refetchOnMountOrArgChange: true });
	const [updateRouter] = useUpdateModelRouterMutation();
	const [deleteRouter, { isLoading: isDeleting }] = useDeleteModelRouterMutation();
	// Whether the router sheet is open.
	const [sheetOpen, setSheetOpen] = useState(false);
	const [deleteOpen, setDeleteOpen] = useState(false);

	const config = useRouterConfigForm({
		saved: data,
		routerId,
		canUpdate,
		// Only the classifier is sent: the name and description are edited on
		// their own, and the update keeps whatever it is not sent, so a rename
		// made elsewhere since this page loaded is not written back.
		save: (payload) => updateRouter({ ...payload, id: routerId }).unwrap(),
	});
	// The save count when the draft bar's Apply was pressed: once a save has
	// gone through since, the impact view has nothing left to show. A failed
	// save leaves it open, with the error beside the draft actions.
	const [applyFrom, setApplyFrom] = useState<number | null>(null);
	useEffect(() => {
		if (applyFrom === null || config.saveCount === applyFrom) return;
		setApplyFrom(null);
		void setSuggestionsView(null);
	}, [applyFrom, config.saveCount, setSuggestionsView]);
	// A decision-model router's draft is checked by a job the draft bar starts.
	const checkBaseline = decisionCheckBaseline(data?.decision);
	const impactCheck = useImpactCheckStart(routerId, config.staging.forKind, checkBaseline);
	// The check selected on the page, read while it runs, so the draft bar
	// offers it again instead of a new one until it ends.
	const [selectedCheckId, setSelectedCheckId] = useQueryState("check", impactCheckParser);
	// What a check is of: the staged tier examples and signals. While none is
	// staged, the check is still read, so it is stopped or let go once it ends.
	const checkStaged = config.staging.active.filter((entry) => entry.list === "examples" || entry.list === "signals").length;
	const followsCheck = Boolean(selectedCheckId);
	const [selectedCheckRuns, setSelectedCheckRuns] = useState(true);
	const { currentData: selectedCheck, error: selectedCheckError } = useGetComplexityImpactCheckQuery(
		{ routerId, checkId: selectedCheckId ?? "" },
		{ skip: !followsCheck, pollingInterval: followsCheck && selectedCheckRuns ? CHECK_POLL_MS : 0, skipPollingIfUnfocused: true },
	);
	const selectedCheckEnded = impactCheckEnded(selectedCheck);
	useEffect(() => setSelectedCheckRuns(!selectedCheckEnded), [selectedCheckEnded]);
	// A selected check that no longer exists is no longer selected, so the
	// draft can be checked again; a read that failed otherwise keeps it.
	const selectedCheckGone =
		typeof selectedCheckError === "object" &&
		selectedCheckError !== null &&
		"status" in selectedCheckError &&
		selectedCheckError.status === 404;
	useEffect(() => {
		if (selectedCheckGone) void setSelectedCheckId(null);
	}, [selectedCheckGone, setSelectedCheckId]);
	const orphanCheck = useSelectedCheckFollowsDraft({
		routerId,
		checkId: selectedCheckId,
		setCheckId: setSelectedCheckId,
		ownStaged: checkStaged,
		ended: selectedCheck ? selectedCheckEnded : undefined,
		ready: Boolean(data),
	});

	if (isLoading && !data) {
		return (
			<>
				<PageTitle breadcrumbs={[{ label: tmr("title"), to: "/workspace/model-routers" }, { label: routerId }]} />
				<FullPageLoader />
			</>
		);
	}

	if (!data) {
		return (
			<div className="flex flex-col gap-4" data-testid="model-router-missing">
				<PageTitle breadcrumbs={[{ label: tmr("title"), to: "/workspace/model-routers" }, { label: routerId }]} />
				<p className="text-sm font-medium">{t("routing.complexityLoadFailed")}</p>
				{error ? <p className="text-muted-foreground text-sm">{getErrorMessage(error)}</p> : null}
				<div className="flex gap-2">
					<Button data-testid="model-router-fetch-retry-button" type="button" variant="outline" size="sm" onClick={() => refetch()}>
						{tc("retry")}
					</Button>
					<Button data-testid="model-router-fetch-back-button" type="button" variant="ghost" size="sm" onClick={onBack}>
						<ArrowLeft className="size-4" />
						{tmr("title")}
					</Button>
				</div>
			</div>
		);
	}

	// A conditional router has no classifier, so it has no Classifier or
	// Suggestions tab, and its overview is its whole page.
	const conditional = isConditionalRouter(data);
	// Suggestions serve the semantic classifier (phrases) and the decision
	// model (tier examples), and only show with their flag on, so a link to
	// a tab the router does not have lands on its overview.
	const showSuggestions =
		!conditional && suggestionsFlagOn && (config.live.classifier === "semantic" || config.live.classifier === "decision");
	const currentTab: RouterTab = (tab === "suggestions" && !showSuggestions) || (tab === "configuration" && conditional) ? "overview" : tab;
	const suggestionKind = config.staging.kind;
	const stagingLists = config.staging.lists;
	const tierCounts = {
		SIMPLE: stagingLists?.[TIER_LIST_KEYS.SIMPLE].length ?? 0,
		MEDIUM: stagingLists?.[TIER_LIST_KEYS.MEDIUM].length ?? 0,
		COMPLEX: stagingLists?.[TIER_LIST_KEYS.COMPLEX].length ?? 0,
	};

	const confirmDelete = () => {
		deleteRouter(routerId)
			.unwrap()
			.then(() => {
				toast.success(tmr("deleted"), { position: "top-right" });
				setDeleteOpen(false);
				onBack();
			})
			.catch((err) => {
				toast.error(getErrorMessage(err));
				setDeleteOpen(false);
			});
	};

	return (
		<div className="flex min-h-0 grow flex-col gap-3 overflow-hidden p-0.5" data-testid="model-router-detail">
			{/* The topbar carries the router's name; the page itself starts at the tabs. */}
			<PageTitle
				breadcrumbs={[{ label: tmr("title"), to: "/workspace/model-routers" }, { label: data.name }]}
				tags={
					data.migrated_from_routing_rules
						? [{ label: tmr("migrated"), title: tmr("migratedHint"), "data-testid": "model-router-migrated" }]
						: []
				}
			>
				{data.description || tmr("noDescription")}
			</PageTitle>

			{orphanCheck.cancelError && (
				<div
					role="alert"
					className="border-destructive/50 text-destructive flex flex-wrap items-center gap-2 rounded-sm border px-3 py-2 text-sm"
					data-testid="complexity-suggestions-orphan-check"
				>
					<span className="min-w-0 flex-1">
						{t("routing.complexityUi.suggestions.impactCheck.orphanCancelFailed", { error: orphanCheck.cancelError })}
					</span>
					<Button
						type="button"
						variant="outline"
						size="sm"
						disabled={orphanCheck.cancelling}
						onClick={orphanCheck.cancel}
						data-testid="complexity-suggestions-orphan-check-cancel"
					>
						{t("routing.complexityUi.suggestions.impactCheck.cancel")}
					</Button>
				</div>
			)}

			<Tabs value={currentTab} onValueChange={(value) => void setTab(value as RouterTab)} className="min-h-0 grow gap-3">
				<div className="flex flex-wrap items-center gap-2" data-testid="model-router-header">
					<div className="custom-scrollbar min-w-0 flex-1 overflow-x-auto">
						{!conditional && (
							<TabsList className="w-max min-w-max rounded-sm [&_[data-state=active]]:shadow-none">
								<TabsTrigger value="overview" data-testid="model-router-tab-overview">
									{tmr("tabs.overview")}
								</TabsTrigger>
								<TabsTrigger value="configuration" data-testid="model-router-tab-configuration">
									{t("routing.complexityUi.stepClassifier")}
									{config.derived.isDirty && (
										<span className="ml-1.5 size-1.5 rounded-full bg-amber-500" role="status" aria-label={tmr("tabs.unsaved")} />
									)}
								</TabsTrigger>
								{showSuggestions && (
									<TabsTrigger value="suggestions" data-testid="complexity-router-tab-suggestions">
										{tmr("tabs.suggestions")}
										{config.staging.pendingSuggestions > 0 && (
											<span data-testid="complexity-router-tab-suggestions-count">
												<TabCount>{config.staging.pendingSuggestions}</TabCount>
											</span>
										)}
									</TabsTrigger>
								)}
							</TabsList>
						)}
					</div>
					<div className="ml-auto flex items-center gap-3">
						{/* The period only changes the overview's figures, so it shows there alone. */}
						{currentTab === "overview" && <TrafficPeriodPicker filter={trafficFilter} testId="model-router-filter-daterange" />}
						<DropdownMenu>
							<DropdownMenuTrigger asChild>
								<Button
									variant="outline"
									size="icon"
									className="mr-0.5 h-9 w-9"
									aria-label={tmr("actionsAria", { name: data.name })}
									data-testid="model-router-actions-btn"
								>
									<MoreHorizontal className="h-4 w-4" />
								</Button>
							</DropdownMenuTrigger>
							<DropdownMenuContent align="end" className="shadow-none">
								<DropdownMenuItem asChild data-testid="model-router-view-logs-btn" className="cursor-pointer">
									<Link to="/workspace/logs" search={{ model_router_ids: [routerId], ...trafficLogsSearch(trafficFilter.selection) }}>
										<ScrollText className="h-4 w-4" />
										{tmr("viewLogs")}
									</Link>
								</DropdownMenuItem>
								{canUpdate && (
									<DropdownMenuItem onClick={() => setSheetOpen(true)} data-testid="model-router-edit-button" className="cursor-pointer">
										<Pencil className="h-4 w-4" />
										{tc("edit")}
									</DropdownMenuItem>
								)}
								{canDelete && (
									<DropdownMenuItem
										variant="destructive"
										onClick={() => setDeleteOpen(true)}
										data-testid="model-router-delete-btn"
										className="cursor-pointer"
									>
										<Trash2 className="h-4 w-4" />
										{tc("delete")}
									</DropdownMenuItem>
								)}
							</DropdownMenuContent>
						</DropdownMenu>
					</div>
				</div>

				<TabsContent value="overview" className="flex min-h-0 flex-col overflow-hidden">
					<OverviewTab
						router={data}
						traffic={traffic.byRouter ? (traffic.byRouter.get(routerId) ?? { requests: 0, cost: 0, costTrend: null }) : undefined}
						trafficState={traffic.state}
						trafficFilter={trafficFilter}
						onNavigate={(next) => void setTab(next)}
						onEdit={() => setSheetOpen(true)}
					/>
				</TabsContent>
				<TabsContent value="configuration" className="flex min-h-0 flex-col overflow-hidden">
					<ConfigurationTab config={config} />
				</TabsContent>
				{showSuggestions && (
					<TabsContent value="suggestions" className="custom-scrollbar flex min-h-0 flex-col overflow-y-auto">
						<SuggestionsTab
							routerId={routerId}
							canUpdate={canUpdate}
							enabled={Boolean(data.suggestions?.enabled)}
							lookbackDays={data.suggestions?.lookback_days ?? config.live.suggestions.lookback_days}
							kind={suggestionKind}
							staged={config.staging.forKind}
							tierCounts={tierCounts}
							// The similarity cutoff and the capture status are the semantic
							// classifier's: a decision-model router has neither.
							minSimilarity={suggestionKind === "phrases" ? data.semantic?.min_similarity : undefined}
							draftMinSimilarity={config.live.semantic?.min_similarity}
							testable={draftTestable(suggestionKind, data.classifier)}
							checkWaitsForSave={suggestionKind === "examples" && config.derived.hasUnsavedDecisionCheckChanges}
							checkLocked={config.isSaving}
							checkBaseline={checkBaseline}
							checkStart={impactCheck}
							onStage={config.staging.stage}
							onUnstage={config.staging.unstage}
							onEditStaged={config.staging.edit}
							// A decision router's guidance is staged into only once its
							// shipped examples have filled it.
							stagingLocked={config.isSaving || !config.staging.ready}
							stagingWaiting={stagingWaitsForSettings({ canUpdate, isSaving: config.isSaving, ready: config.staging.ready })}
							settingsFailed={config.status.isError}
							onRetrySettings={() => void config.status.refetch()}
							onOpenSettings={() => config.sheets.setOpen("suggestions")}
							captureUnavailableReason={suggestionKind === "phrases" ? config.status.semantic?.capture_unavailable_reason : undefined}
						/>
					</TabsContent>
				)}
			</Tabs>

			{showSuggestions && config.staging.active.length > 0 && (
				<SuggestionsDraftBar
					groups={config.staging.groups}
					testsExamples={suggestionKind === "examples"}
					startingCheck={impactCheck.starting}
					testable={draftTestable(suggestionKind, data.classifier)}
					checkWaitsForSave={suggestionKind === "examples" && config.derived.hasUnsavedDecisionCheckChanges}
					onImpact={currentTab === "suggestions" && suggestionsView === "impact"}
					reviewable={config.staging.forKind.length > 0}
					canSave={config.canSave}
					isSaving={config.isSaving}
					error={config.submitError}
					invalidFields={config.invalidFields}
					onOpenConfiguration={() => void setTab("configuration")}
					onDiscard={() => {
						config.staging.discard();
						void setSuggestionsView(null);
					}}
					onReviewImpact={() => {
						void setTab("suggestions");
						void setSuggestionsView("impact");
					}}
					onCheckImpact={(maxRequests) => {
						// A menu opened before a save started must not start one now.
						if (config.isSaving || config.derived.hasUnsavedDecisionCheckChanges) return;
						void impactCheck.start(maxRequests).then((started) => {
							if (!started) return;
							void setTab("suggestions");
							void setSuggestionsView("impact");
						});
					}}
					onViewCheck={
						selectedCheckId
							? () => {
									void setTab("suggestions");
									void setSuggestionsView("impact");
								}
							: undefined
					}
					checkRunning={Boolean(selectedCheckId) && !selectedCheckEnded}
					onApply={() => {
						setApplyFrom(config.saveCount);
						void config.submit();
					}}
				/>
			)}

			<RouterConfigurationSheets config={config} />
			{sheetOpen && (
				<RouterSheet
					router={data}
					canUpdate={canUpdate}
					onClose={() => setSheetOpen(false)}
					onSaved={({ turnedOn }) => {
						if (turnedOn) void setTab("overview");
					}}
				/>
			)}
			<DeleteConfirmDialog
				open={deleteOpen}
				onOpenChange={setDeleteOpen}
				title={tmr("deleteTitle", { name: data.name })}
				description={tmr("deleteDescription")}
				isDeleting={isDeleting}
				onConfirm={confirmDelete}
			/>
		</div>
	);
}