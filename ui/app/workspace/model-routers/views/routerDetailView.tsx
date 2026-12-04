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
	useGetModelRouterQuery,
	useSetModelRouterRoutingMutation,
	useUpdateModelRouterMutation,
} from "@/lib/store/apis/governanceApi";
import { isConditionalRouter, MAX_SEMANTIC_PHRASES } from "@/lib/types/complexityRouter";
import SuggestionsDraftBar from "./suggestionsDraftBar";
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
import { type RouterTrafficRead, type TrafficFilter, trafficLogsSearch } from "./useRouterTraffic";

export const ROUTER_TABS = ["overview", "configuration", "suggestions"] as const;
export type RouterTab = (typeof ROUTER_TABS)[number];

// A count beside a tab's name, as the project page shows them.
function TabCount({ children }: { children: React.ReactNode }) {
	return <span className="text-muted-foreground ml-1 font-mono text-xs">{children}</span>;
}

interface RouterDetailViewProps {
	routerId: string;
	// What every router took over the chosen period, read once by the page, with the state of that read.
	traffic: RouterTrafficRead;
	// That period, so the overview's tier split reads the same one, and what the picker needs to change it.
	trafficFilter: TrafficFilter;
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
export default function RouterDetailView({ routerId, traffic, trafficFilter, onBack }: RouterDetailViewProps) {
	const { t } = useTranslation("models");
	const { t: tc } = useTranslation("common");
	const { t: tmr } = useTranslation("models", { keyPrefix: "routing.modelRouters" });
	const canUpdate = useRbac(RbacResource.Routers, RbacOperation.Update);
	const canDelete = useRbac(RbacResource.Routers, RbacOperation.Delete);
	const [tab, setTab] = useQueryState("tab", parseAsStringLiteral(ROUTER_TABS).withDefault("overview").withOptions({ history: "push" }));
	const [suggestionsView, setSuggestionsView] = useQueryState("view", suggestionsViewParser);
	// The suggestions dashboard ships behind a flag; their APIs work either way.
	const suggestionsFlagOn = useFeatureFlag(FEATURE_FLAGS.phraseSuggestions);
	const { data, isLoading, error, refetch } = useGetModelRouterQuery(routerId, { refetchOnMountOrArgChange: true });
	const [updateRouter] = useUpdateModelRouterMutation();
	const [setRouting] = useSetModelRouterRoutingMutation();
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
	const showSuggestions = !conditional && suggestionsFlagOn && config.live.classifier === "semantic";
	// Suggestions only serve the semantic classifier, and only show with their
	// flag on, so a link to a tab the router does not have lands on its overview.
	const currentTab: RouterTab = (tab === "suggestions" && !showSuggestions) || (tab === "configuration" && conditional) ? "overview" : tab;
	const turnOn = () => {
		setRouting({ id: routerId, routing: { enabled: true } })
			.unwrap()
			.then(() => toast.success(tmr("turnedOn", { name: data.name }), { position: "top-right" }))
			.catch((err) => toast.error(tmr("toggleFailed", { name: data.name, error: getErrorMessage(err) })));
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
						canUpdate={canUpdate}
						onTurnOn={turnOn}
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
							staged={config.staging.active}
							keywords={config.live.keywords ?? config.form.getValues("keywords")}
							tierCounts={{
								SIMPLE: config.live.keywords?.simple_keywords.length ?? 0,
								MEDIUM: config.live.keywords?.medium_keywords.length ?? 0,
								COMPLEX: config.live.keywords?.complex_keywords.length ?? 0,
							}}
							minSimilarity={data.semantic?.min_similarity}
							draftMinSimilarity={config.live.semantic?.min_similarity}
							remainingPhrases={Math.max(0, MAX_SEMANTIC_PHRASES - config.derived.totalPhrases)}
							onStage={config.staging.stage}
							onUnstage={config.staging.unstage}
							onEditStaged={config.staging.edit}
							stagingLocked={config.isSaving}
							onOpenSettings={() => config.sheets.setOpen("suggestions")}
							captureUnavailableReason={config.status.semantic?.capture_unavailable_reason}
						/>
					</TabsContent>
				)}
			</Tabs>

			{showSuggestions && config.staging.active.length > 0 && (
				<SuggestionsDraftBar
					groups={config.staging.active.length}
					onImpact={currentTab === "suggestions" && suggestionsView === "impact"}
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