import {
	countActiveSidekiqJobs,
	countFreshUnreadRSSItems,
	countUnreadRSSItems,
	finishedSidekiqJobIds,
	hasRSSPublishedDate,
	isNotificationsUnavailable,
	isSidekiqJobsUnavailable,
	RSS_POLL_MS,
	rssItemIconUrl,
	rssReadId,
	shouldHideNotificationTrigger,
	sidekiqPollInterval,
	visibleRSSItems,
	visibleSidekiqJobs,
} from "@/components/notificationCenter.utils";
import RSSFeedIcon from "@/components/rssFeedIcon";
import SidekiqJobsSection from "@/components/sidekiqJobsSection";
import { useIdleReady } from "@/hooks/useIdleReady";
import { countAttentionNotices, useLiveNotices, type LiveNotice } from "@/lib/registries/liveNotices";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { ScrollArea } from "@/components/ui/scrollArea";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { getErrorMessage } from "@/lib/store/apis/baseApi";
import { useGetNotificationsQuery } from "@/lib/store/apis/notificationsApi";
import { useGetRSSItemsQuery } from "@/lib/store/apis/rssFeedsApi";
import { useCancelSidekiqJobMutation, useGetSidekiqJobsQuery } from "@/lib/store/apis/sidekiqApi";
import { useAppDispatch, useAppSelector } from "@/lib/store/hooks";
import {
	clearAllNotifications,
	markAllNotificationsRead,
	markNotificationRead,
	removeNotification,
	selectNotificationPreferences,
	selectUnreadNotificationsCount,
	selectVisibleNotifications,
} from "@/lib/store/slices/appSlice";
import type { NotificationSeverity } from "@/lib/types/notifications";
import type { RSSFeedError, RSSItem } from "@/lib/types/rssFeeds";
import { cn } from "@/lib/utils";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { useNavigate } from "@tanstack/react-router";
import { formatDistanceToNow } from "date-fns";
import { dateFnsLocale } from "@/lib/i18n/dateLocale";
import { useTranslation } from "react-i18next";
import {
	Bell,
	Check,
	CheckCircle2,
	CircleAlert,
	Inbox,
	Info,
	Newspaper,
	RefreshCw,
	Settings2,
	Timer,
	TriangleAlert,
	X,
} from "lucide-react";
import { LazyMount, OptionalChunk } from "@/components/ui/lazyMount";
import { lazy, useEffect, useMemo, useState } from "react";
import { toast } from "sonner";
// Side-effect import: registers downstream live-notice sources (enterprise
// cluster health). A no-op in OSS builds.
import "@enterprise/lib/registrations/liveNotices";

const RSSSourcesSheet = lazy(() => import("@/components/rssSourcesSheet"));

const severityStyles: Record<NotificationSeverity, string> = {
	info: "bg-blue-500/10 text-blue-600 dark:text-blue-400",
	success: "bg-emerald-500/10 text-emerald-600 dark:text-emerald-400",
	warning: "bg-amber-500/10 text-amber-600 dark:text-amber-400",
	error: "bg-destructive/10 text-destructive",
};

const severityIcons = {
	info: Info,
	success: CheckCircle2,
	warning: TriangleAlert,
	error: CircleAlert,
};

/**
 * Loads the RSS sources sheet on first open and keeps it mounted afterwards, so a delete still in
 * flight keeps its pending state (and its disabled button) when the sheet is closed and reopened.
 * If its code fails to load, the sheet stays hidden and the page stays up.
 */
export function RSSSourcesSheetHost({ open, onClose }: { open: boolean; onClose: () => void }) {
	return (
		<LazyMount open={open}>
			<OptionalChunk>
				<RSSSourcesSheet open={open} onClose={onClose} />
			</OptionalChunk>
		</LazyMount>
	);
}

export default function NotificationCenter() {
	const { t, i18n } = useTranslation("governance");
	const { t: tCommon } = useTranslation("common");
	const dispatch = useAppDispatch();
	const navigate = useNavigate();
	const [open, setOpen] = useState(false);
	const idleReady = useIdleReady();
	const shouldFetchSecondary = idleReady || open;
	const [tab, setTab] = useState<"notifications" | "jobs" | "news">("notifications");
	const [sourcesOpen, setSourcesOpen] = useState(false);
	const notifications = useAppSelector(selectVisibleNotifications);
	const unreadCount = useAppSelector(selectUnreadNotificationsCount);
	const { readIds, dismissedIds } = useAppSelector(selectNotificationPreferences);
	const { isLoading, isFetching, isError, error, refetch } = useGetNotificationsQuery({ limit: 50 });

	// Poll quickly while the tray is open or a job is active, slowly otherwise so a job started
	// elsewhere still lights up the badge. The interval follows the data, hence the effect.
	const [pollMs, setPollMs] = useState(() => sidekiqPollInterval({ open: false, activeCount: 0 }));
	// Without BackgroundJobs:View the poll is skipped outright instead of drawing a 403 every interval.
	const hasBackgroundJobsAccess = useRbac(RbacResource.BackgroundJobs, RbacOperation.View);
	const { data: jobsData, error: jobsError } = useGetSidekiqJobsQuery(undefined, {
		pollingInterval: pollMs,
		skipPollingIfUnfocused: true,
		skip: !hasBackgroundJobsAccess || !shouldFetchSecondary,
	});
	const [cancelJob, { originalArgs: cancellingId, isLoading: isCancelling }] = useCancelSidekiqJobMutation();
	// A 403/503 means this caller never gets jobs; drop the section rather than show an error.
	const jobsAvailable = hasBackgroundJobsAccess && !isSidekiqJobsUnavailable(jobsError);
	const jobs = useMemo(
		() => (jobsAvailable ? visibleSidekiqJobs(jobsData?.jobs ?? [], dismissedIds) : []),
		[jobsAvailable, jobsData, dismissedIds],
	);
	const activeJobCount = countActiveSidekiqJobs(jobs);
	const finishedJobIds = finishedSidekiqJobIds(jobs);
	useEffect(() => {
		setPollMs(sidekiqPollInterval({ open, activeCount: activeJobCount }));
	}, [open, activeJobCount]);

	// News is fetched server-side from the enabled RSS feeds. 403/503 mean this
	// caller never gets news, so the tab is dropped instead of showing an error.
	const {
		data: newsData,
		error: newsError,
		isLoading: isNewsLoading,
		isError: isNewsError,
		refetch: refetchNews,
	} = useGetRSSItemsQuery({ limit: 50 }, { pollingInterval: RSS_POLL_MS, skipPollingIfUnfocused: true, skip: !shouldFetchSecondary });
	// enabled: false is the gateway-wide news switch being off: no tab for anyone,
	// but admins keep a way back to the sources sheet to turn it on again.
	const newsSwitchedOff = newsData?.enabled === false;
	const newsAvailable = !isSidekiqJobsUnavailable(newsError) && !newsSwitchedOff;
	const canManageNews = useRbac(RbacResource.Settings, RbacOperation.Update);
	const allNewsItems = useMemo(() => (newsAvailable ? (newsData?.items ?? []) : []), [newsAvailable, newsData]);
	const newsItems = useMemo(() => visibleRSSItems(allNewsItems, dismissedIds), [allNewsItems, dismissedIds]);
	const newsUnreadCount = countUnreadRSSItems(newsItems, readIds);
	const freshNewsUnreadCount = countFreshUnreadRSSItems(newsItems, readIds, Date.now());
	const liveNotices = useLiveNotices();
	const liveAttention = countAttentionNotices(liveNotices);
	const badgeCount = unreadCount + activeJobCount + liveAttention + freshNewsUnreadCount;
	const showTabs = jobsAvailable || newsAvailable;
	// News switched off while its tab was open: fall back rather than show an empty panel.
	const activeTab = tab === "news" && !newsAvailable ? "notifications" : tab;
	const openSources = () => {
		// The sheet is a modal outside the popover; close the tray so focus moves cleanly.
		setOpen(false);
		setSourcesOpen(true);
	};

	const openNewsItem = (id: string) => dispatch(markNotificationRead(rssReadId(id)));
	const clearNewsItems = (ids: string[]) => ids.forEach((id) => dispatch(removeNotification(rssReadId(id))));

	const openNotification = (id: string, actionPath?: string) => {
		dispatch(markNotificationRead(id));
		if (actionPath) navigate({ to: actionPath });
	};

	// 503 means no config store is configured — a supported deployment that will
	// never recover, so drop the trigger instead of parking a permanent error in
	// the topbar. Transient failures still get the in-tray retry below.
	if (isNotificationsUnavailable(error) && liveNotices.length === 0) return null;

	// Hide the trigger until there is something to open. A failed load is the one
	// empty state that stays visible — see shouldHideNotificationTrigger.
	if (shouldHideNotificationTrigger({ open, isLoading })) return null;

	return (
		<>
			<Popover
				open={open}
				onOpenChange={(next) => {
					if (next) setTab("notifications");
					setOpen(next);
				}}
			>
				<PopoverTrigger asChild>
					<button
						type="button"
						aria-label={
							unreadCount || activeJobCount || liveAttention || freshNewsUnreadCount
								? t("notifications.ariaWithDetails", {
										details: [
											liveAttention && t("notifications.ariaOngoing", { count: liveAttention }),
											unreadCount && t("notifications.ariaUnreadCount", { count: unreadCount }),
											activeJobCount && t("notifications.ariaRunning", { count: activeJobCount }),
											freshNewsUnreadCount && t("notifications.ariaNewInNews", { count: freshNewsUnreadCount }),
										]
											.filter(Boolean)
											.join(", "),
									})
								: t("notifications.aria")
						}
						data-testid="topbar-notifications-btn"
						// size-8 matches the theme toggle and the menu/user-pill trigger. Every topbar trigger has to
						// share one box: Radix anchors sideOffset to the trigger's bounding box, so a shorter trigger
						// opens its surface higher than its neighbours even at an identical offset, and a narrower one
						// breaks the even horizontal rhythm of the icon row.
						className="text-muted-foreground hover:bg-accent hover:text-accent-foreground data-[state=open]:bg-card data-[state=open]:text-accent-foreground flex size-8 shrink-0 cursor-pointer items-center justify-center rounded-md transition-colors data-[state=open]:border"
					>
						{/* The badge hangs off the glyph, not the 32px hit area, so widening the button does not fling
					    the count into the corner. */}
						<span className="relative flex items-center justify-center">
							<Inbox className="size-4" strokeWidth={2} />
							{badgeCount > 0 && (
								<span
									data-testid="topbar-notifications-badge"
									className="absolute -top-1.5 -right-2 flex min-w-4 items-center justify-center rounded-full bg-red-600 px-1 text-[9px] leading-4 font-semibold text-white dark:bg-red-700"
								>
									{badgeCount > 99 ? "99+" : badgeCount}
								</span>
							)}
						</span>
					</button>
				</PopoverTrigger>
				<PopoverContent align="end" sideOffset={2} className="w-[min(26rem,calc(100vw-1rem))] p-0" data-testid="notification-tray">
					<Tabs value={activeTab} onValueChange={(value) => setTab(value as typeof tab)} className="gap-0">
						<div className="flex h-12 items-center justify-between gap-2 border-b px-3">
							<div className="flex min-w-0 flex-1 items-center gap-2">
								{showTabs ? (
									// TabsList caches trigger widths on mount; remount when a tab or count badge appears or goes so they are re-measured.
									<TabsList
										key={`${jobsAvailable}-${newsAvailable}-${unreadCount + liveAttention > 0}-${activeJobCount > 0}-${newsUnreadCount > 0}`}
										className="h-8 rounded-sm"
									>
										<TabsTrigger
											value="notifications"
											className="gap-1.5 rounded-sm px-2 text-xs"
											data-testid="notification-tab-notifications"
										>
											<Bell className="size-3.5" />
											{t("notifications.title")}
											{unreadCount + liveAttention > 0 && <TabCount count={unreadCount + liveAttention} />}
										</TabsTrigger>
										{jobsAvailable && (
											<TabsTrigger
												value="jobs"
												title={t("notifications.backgroundJobs")}
												className="gap-1.5 rounded-sm px-2 text-xs"
												data-testid="notification-tab-jobs"
											>
												<Timer className="size-3.5" />
												{t("notifications.tabJobs")}
												{activeJobCount > 0 && <TabCount count={activeJobCount} />}
											</TabsTrigger>
										)}
										{newsAvailable && (
											<TabsTrigger value="news" className="gap-1.5 rounded-sm px-2 text-xs" data-testid="notification-tab-news">
												<Newspaper className="size-3.5" />
												{t("notifications.tabNews")}
												{newsUnreadCount > 0 && <TabCount count={newsUnreadCount} />}
											</TabsTrigger>
										)}
									</TabsList>
								) : (
									<h2 className="px-1 text-sm font-semibold">{t("notifications.title")}</h2>
								)}
								{isFetching && !isLoading && <RefreshCw className="text-muted-foreground size-3 shrink-0 animate-spin" />}
							</div>
							{activeTab === "notifications" && notifications.length > 0 && (
								<button
									type="button"
									onClick={() => dispatch(markAllNotificationsRead())}
									className="text-muted-foreground hover:text-foreground shrink-0 cursor-pointer text-xs whitespace-nowrap transition-colors"
									data-testid="notifications-mark-all-read"
								>
									{t("notifications.markAllRead")}
								</button>
							)}
							{newsSwitchedOff && canManageNews && <NewsSourcesButton onClick={openSources} />}
							{activeTab === "news" && <NewsSourcesButton onClick={openSources} />}
							{activeTab === "jobs" && finishedJobIds.length > 0 && (
								<button
									type="button"
									onClick={() => finishedJobIds.forEach((id) => dispatch(removeNotification(id)))}
									className="text-muted-foreground hover:text-foreground shrink-0 cursor-pointer text-xs whitespace-nowrap transition-colors"
									data-testid="sidekiq-jobs-clear-finished"
								>
									{t("notifications.clearFinished")}
								</button>
							)}
						</div>

						{jobsAvailable && (
							<TabsContent value="jobs">
								<SidekiqJobsSection
									jobs={jobs}
									cancellingId={isCancelling ? cancellingId : undefined}
									onCancel={async (id) => {
										try {
											const result = await cancelJob(id).unwrap();
											if (!result.cancelled) toast.info(t("notifications.jobAlreadyFinished"));
										} catch (error) {
											toast.error(t("notifications.cancelJobFailed"), { description: getErrorMessage(error) });
										}
									}}
									onDismiss={(ids) => ids.forEach((id) => dispatch(removeNotification(id)))}
								/>
							</TabsContent>
						)}

						{newsAvailable && (
							<TabsContent value="news">
								<NewsList
									items={newsItems}
									readIds={readIds}
									isLoading={isNewsLoading}
									isError={isNewsError}
									failedFeeds={newsData?.errors ?? []}
									feedIcons={newsData?.feed_icons}
									onRetry={() => refetchNews()}
									onOpen={openNewsItem}
									hasUnread={newsUnreadCount > 0}
									onMarkAllRead={() => newsItems.forEach((item) => dispatch(markNotificationRead(rssReadId(item.id))))}
									onDismiss={(id) => clearNewsItems([id])}
									onClearAll={() => clearNewsItems(newsItems.map((item) => item.id))}
									allCleared={allNewsItems.length > 0}
									onManageSources={openSources}
								/>
							</TabsContent>
						)}

						<TabsContent value="notifications">
							{liveNotices.length > 0 && (
								<LiveNoticesSection
									notices={liveNotices}
									onOpen={(path) => {
										setOpen(false);
										navigate({ to: path });
									}}
								/>
							)}
							{isLoading ? (
								<div className="text-muted-foreground flex h-44 items-center justify-center gap-2 text-sm">
									<RefreshCw className="size-4 animate-spin" /> {t("notifications.loading")}
								</div>
							) : isError && !isNotificationsUnavailable(error) ? (
								<div className="flex h-44 flex-col items-center justify-center gap-3 px-6 text-center">
									<p className="text-muted-foreground text-sm">{t("notifications.loadFailed")}</p>
									<button
										type="button"
										onClick={() => refetch()}
										className="text-primary cursor-pointer text-sm font-medium hover:underline"
									>
										{tCommon("retry")}
									</button>
								</div>
							) : notifications.length === 0 && liveNotices.length > 0 ? null : notifications.length === 0 ? (
								<div
									className="flex h-44 flex-col items-center justify-center gap-2 px-6 text-center"
									data-testid="notifications-empty-state"
								>
									<span className="bg-muted text-muted-foreground flex size-9 items-center justify-center rounded-full">
										<Check className="size-4" />
									</span>
									<p className="text-sm font-medium">{t("notifications.emptyTitle")}</p>
									<p className="text-muted-foreground text-xs">{t("notifications.emptyDescription")}</p>
								</div>
							) : (
								<ScrollArea className="h-[min(26rem,calc(100vh-8rem))]">
									<div className="divide-y">
										{notifications.map((notification) => {
											const Icon = severityIcons[notification.severity];
											const isResolved = Boolean(notification.resolved_at);
											const isRead = isResolved || readIds.includes(notification.id);
											return (
												// Open and dismiss are sibling native buttons, never nested. A
												// <button> may not contain interactive content, and role="button"
												// makes the same promise to assistive tech, so a dismiss control
												// inside the row control leaves screen readers announcing one
												// widget where there are two. Siblings also mean Enter and Space
												// come from the platform instead of a hand-rolled key handler.
												<div
													key={notification.id}
													data-testid={`notification-item-${notification.id}`}
													className={cn(
														"group relative flex transition-colors",
														isRead ? "hover:bg-accent/60" : "bg-accent/25 hover:bg-accent/60",
													)}
												>
													<button
														type="button"
														onClick={() => openNotification(notification.id, notification.action_path)}
														data-testid={`notification-open-${notification.id}`}
														className="focus-visible:ring-ring flex min-w-0 flex-1 cursor-pointer gap-3 px-4 py-3 text-left outline-none focus-visible:ring-2 focus-visible:ring-inset"
													>
														<span
															className={cn(
																"mt-0.5 flex size-7 shrink-0 items-center justify-center rounded-full",
																isResolved ? "bg-muted text-muted-foreground" : severityStyles[notification.severity],
															)}
														>
															<Icon className="size-3.5" />
														</span>
														<span className="min-w-0 flex-1 pr-5">
															<span className="flex items-start gap-2">
																<span
																	className={cn(
																		"min-w-0 flex-1 text-sm",
																		!isRead && "font-semibold",
																		isResolved && "text-muted-foreground",
																	)}
																>
																	{notification.title}
																</span>
																{!isRead && (
																	<span
																		className="bg-primary mt-1.5 size-1.5 shrink-0 rounded-full"
																		aria-label={t("notifications.unread")}
																	/>
																)}
															</span>
															<span className="text-muted-foreground mt-0.5 line-clamp-3 block text-xs leading-relaxed">
																{notification.message}
															</span>
															<span className="text-muted-foreground mt-1.5 flex items-center gap-1.5 text-[11px]">
																{isResolved && notification.resolution && (
																	<span
																		className="text-foreground/70 min-w-0 truncate"
																		data-testid={`notification-resolution-${notification.id}`}
																	>
																		{notification.resolution}
																	</span>
																)}
																{isResolved && notification.resolution && <span aria-hidden="true">·</span>}
																<span className="shrink-0 whitespace-nowrap">
																	{formatDistanceToNow(new Date(notification.created_at), {
																		addSuffix: true,
																		locale: dateFnsLocale(i18n.language),
																	})}
																</span>
																{!isResolved && notification.action_label && (
																	<span className="text-primary font-medium">{notification.action_label}</span>
																)}
															</span>
														</span>
													</button>
													<button
														type="button"
														aria-label={t("notifications.dismissAria", { title: notification.title })}
														onClick={() => dispatch(removeNotification(notification.id))}
														data-testid={`notification-dismiss-${notification.id}`}
														className="text-muted-foreground hover:bg-muted hover:text-foreground absolute top-2.5 right-2.5 cursor-pointer rounded p-1 opacity-0 transition-opacity group-hover:opacity-100 focus:opacity-100"
													>
														<X className="size-3" />
													</button>
												</div>
											);
										})}
									</div>
								</ScrollArea>
							)}

							{notifications.length > 0 && (
								<div className="flex h-10 items-center justify-end border-t px-4">
									<button
										type="button"
										onClick={() => dispatch(clearAllNotifications())}
										className="text-muted-foreground hover:text-destructive cursor-pointer text-xs transition-colors"
										data-testid="notifications-clear-all"
									>
										{t("notifications.clearAll")}
									</button>
								</div>
							)}
						</TabsContent>
					</Tabs>
				</PopoverContent>
			</Popover>
			<RSSSourcesSheetHost open={sourcesOpen} onClose={() => setSourcesOpen(false)} />
		</>
	);
}

interface NewsListProps {
	items: RSSItem[];
	readIds: string[];
	isLoading: boolean;
	isError: boolean;
	failedFeeds: RSSFeedError[];
	feedIcons?: Record<string, string>;
	onRetry: () => void;
	onOpen: (id: string) => void;
	hasUnread: boolean;
	onMarkAllRead: () => void;
	onDismiss: (id: string) => void;
	onClearAll: () => void;
	/** True when the feeds returned items but every one was cleared in this browser. */
	allCleared: boolean;
	onManageSources: () => void;
}

function NewsList({
	items,
	readIds,
	isLoading,
	isError,
	failedFeeds,
	feedIcons,
	onRetry,
	onOpen,
	hasUnread,
	onMarkAllRead,
	onDismiss,
	onClearAll,
	allCleared,
	onManageSources,
}: NewsListProps) {
	const { t, i18n } = useTranslation("governance");
	const { t: tCommon } = useTranslation("common");
	if (isLoading) {
		return (
			<div className="text-muted-foreground flex h-44 items-center justify-center gap-2 text-sm">
				<RefreshCw className="size-4 animate-spin" /> {t("notifications.loadingNews")}
			</div>
		);
	}
	if (isError) {
		return (
			<div className="flex h-44 flex-col items-center justify-center gap-3 px-6 text-center">
				<p className="text-muted-foreground text-sm">{t("notifications.newsLoadFailed")}</p>
				<button type="button" onClick={onRetry} className="text-primary cursor-pointer text-sm font-medium hover:underline">
					{tCommon("retry")}
				</button>
			</div>
		);
	}
	const read = new Set(readIds);
	return (
		<>
			{items.length === 0 && allCleared ? (
				<div className="flex h-44 flex-col items-center justify-center gap-2 px-6 text-center" data-testid="rss-cleared-state">
					<span className="bg-muted text-muted-foreground flex size-9 items-center justify-center rounded-full">
						<Check className="size-4" />
					</span>
					<p className="text-sm font-medium">{t("notifications.emptyTitle")}</p>
					<p className="text-muted-foreground text-xs">{t("notifications.newsCaughtUpDescription")}</p>
				</div>
			) : items.length === 0 ? (
				<div className="flex h-44 flex-col items-center justify-center gap-2 px-6 text-center" data-testid="rss-empty-state">
					<span className="bg-muted text-muted-foreground flex size-9 items-center justify-center rounded-full">
						<Newspaper className="size-4" />
					</span>
					<p className="text-sm font-medium">{t("notifications.noNewsYet")}</p>
					<button type="button" onClick={onManageSources} className="text-primary cursor-pointer text-xs font-medium hover:underline">
						{t("notifications.chooseNewsSources")}
					</button>
				</div>
			) : (
				<ScrollArea className="h-[min(26rem,calc(100vh-8rem))]">
					<div className="divide-y">
						{items.map((item) => {
							const isRead = read.has(rssReadId(item.id));
							return (
								// Open and dismiss are siblings, never nested: an <a> may not contain a <button>.
								<div
									key={item.id}
									className={cn("group relative flex transition-colors", isRead ? "hover:bg-accent/60" : "bg-accent/25 hover:bg-accent/60")}
								>
									<a
										href={item.link}
										target="_blank"
										rel="noopener noreferrer"
										onClick={() => onOpen(item.id)}
										data-testid={`rss-item-${item.id}`}
										className="focus-visible:ring-ring flex min-w-0 flex-1 gap-3 px-4 py-3 pr-9 outline-none focus-visible:ring-2 focus-visible:ring-inset"
									>
										<span className="bg-background mt-0.5 flex size-7 shrink-0 items-center justify-center rounded-full border">
											<RSSFeedIcon
												icon={item.feed_icon}
												iconUrl={rssItemIconUrl(feedIcons, item.feed_id)}
												feedUrl={item.feed_url}
												name={item.feed_name}
												size={14}
											/>
										</span>
										<span className="min-w-0 flex-1">
											<span className="flex items-start gap-2">
												<span className={cn("min-w-0 flex-1 text-sm", !isRead && "font-semibold")}>{item.title}</span>
												{!isRead && (
													<span className="bg-primary mt-1.5 size-1.5 shrink-0 rounded-full" aria-label={t("notifications.unread")} />
												)}
											</span>
											{item.summary && (
												<span className="text-muted-foreground mt-0.5 line-clamp-2 block text-xs leading-relaxed">{item.summary}</span>
											)}
											<span className="text-muted-foreground mt-1.5 flex items-center gap-2 text-[11px]">
												<span className="truncate font-medium">{item.feed_name}</span>
												{hasRSSPublishedDate(item.published_at) && (
													<span className="shrink-0">
														{formatDistanceToNow(new Date(item.published_at), { addSuffix: true, locale: dateFnsLocale(i18n.language) })}
													</span>
												)}
											</span>
										</span>
									</a>
									<button
										type="button"
										aria-label={t("notifications.clearItemAria", { title: item.title })}
										onClick={() => onDismiss(item.id)}
										data-testid={`rss-dismiss-${item.id}`}
										className="text-muted-foreground hover:bg-muted hover:text-foreground absolute top-2.5 right-2.5 cursor-pointer rounded p-1 opacity-0 transition-opacity group-hover:opacity-100 focus:opacity-100"
									>
										<X className="size-3" />
									</button>
								</div>
							);
						})}
					</div>
				</ScrollArea>
			)}
			{failedFeeds.length > 0 && (
				<div className="text-muted-foreground border-t px-4 py-2 text-[11px]" data-testid="rss-failed-feeds">
					{t("notifications.feedsLoadFailed", { feeds: failedFeeds.map((feed) => feed.feed_name).join(", ") })}
				</div>
			)}
			{items.length > 0 && (
				<div className="flex h-10 items-center justify-end gap-4 border-t px-4">
					{hasUnread && (
						<button
							type="button"
							onClick={onMarkAllRead}
							className="text-muted-foreground hover:text-foreground cursor-pointer text-xs transition-colors"
							data-testid="rss-mark-all-read"
						>
							{t("notifications.markAllRead")}
						</button>
					)}
					<button
						type="button"
						onClick={onClearAll}
						className="text-muted-foreground hover:text-destructive cursor-pointer text-xs transition-colors"
						data-testid="rss-clear-all"
					>
						{t("notifications.clearAll")}
					</button>
				</div>
			)}
		</>
	);
}

function NewsSourcesButton({ onClick }: { onClick: () => void }) {
	const { t } = useTranslation("governance");
	return (
		<button
			type="button"
			aria-label={t("notifications.newsSources")}
			title={t("notifications.newsSources")}
			onClick={onClick}
			className="text-muted-foreground hover:bg-accent hover:text-foreground flex size-7 shrink-0 cursor-pointer items-center justify-center rounded-md transition-colors"
			data-testid="rss-sources-btn"
		>
			<Settings2 className="size-3.5" />
		</button>
	);
}

/**
 * LiveNoticesSection lists conditions that hold right now (see lib/registries/liveNotices).
 * They sit above stored notifications and carry no read or dismiss controls: they clear
 * themselves when the condition does.
 */
function LiveNoticesSection({ notices, onOpen }: { notices: LiveNotice[]; onOpen: (path: string) => void }) {
	const { t } = useTranslation("governance");
	return (
		<div className="border-b" data-testid="live-notices">
			<div className="text-muted-foreground px-4 pt-2.5 pb-1 text-[11px] font-medium tracking-wide uppercase">
				{t("notifications.ongoing")}
			</div>
			<div className="divide-y">
				{notices.map((notice) => {
					const Icon = severityIcons[notice.severity];
					const body = (
						<>
							<span className={cn("mt-0.5 flex size-7 shrink-0 items-center justify-center rounded-full", severityStyles[notice.severity])}>
								<Icon className="size-3.5" />
							</span>
							<span className="min-w-0 flex-1">
								<span className="block text-sm font-medium">{notice.title}</span>
								<span className="text-muted-foreground mt-0.5 line-clamp-3 block text-xs leading-relaxed">{notice.message}</span>
								{notice.details && notice.details.length > 0 && (
									<span className="text-muted-foreground mt-1 flex flex-col font-mono text-[11px]">
										{notice.details.map((line) => (
											<span key={line} className="truncate">
												{line}
											</span>
										))}
									</span>
								)}
								{notice.actionLabel && notice.actionPath && (
									<span className="text-primary mt-1.5 block text-[11px] font-medium">{notice.actionLabel}</span>
								)}
							</span>
						</>
					);
					return notice.actionPath ? (
						<button
							key={notice.id}
							type="button"
							onClick={() => onOpen(notice.actionPath!)}
							data-testid={`live-notice-${notice.id}`}
							className="hover:bg-accent/60 focus-visible:ring-ring flex w-full cursor-pointer gap-3 px-4 py-3 text-left outline-none focus-visible:ring-2 focus-visible:ring-inset"
						>
							{body}
						</button>
					) : (
						<div key={notice.id} data-testid={`live-notice-${notice.id}`} className="flex gap-3 px-4 py-3">
							{body}
						</div>
					);
				})}
			</div>
		</div>
	);
}

function TabCount({ count }: { count: number }) {
	return (
		<span className="bg-primary/10 text-primary min-w-4 rounded-full px-1 text-center text-[10px] leading-4 font-semibold tabular-nums">
			{count > 99 ? "99+" : count}
		</span>
	);
}