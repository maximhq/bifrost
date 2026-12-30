import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { WarpIcon } from "@/components/ui/warpIcon";
import { ScrollArea } from "@/components/ui/scrollArea";
import { useWarpAutoScroll } from "@/components/warp/useWarpAutoScroll";
import { useWarpStream } from "@/components/warp/useWarpStream";
import WarpComposer from "@/components/warp/warpComposer";
import { resolveWarpModel, warpModelForRequest, warpModelKey, warpModels } from "@/components/warp/warpComposer.utils";
import WarpHistory from "@/components/warp/warpHistory";
import { useWarpBifrostMCPNotice, WarpBifrostMCPNoticeDialog } from "@/components/warp/warpBifrostMCPNotice";
import { WarpMessage, WarpStreamingMessage } from "@/components/warp/warpMessage";
import WarpQuestionCard from "@/components/warp/warpQuestion";
import { questionCardKey } from "@/components/warp/warpQuestion.utils";
import {
	decodeTurnError,
	indexStatusLabel,
	nextWarpHandoff,
	pendingWarpQuestion,
	shouldDrainQueue,
	turnsFromStoredMessages,
} from "@/components/warp/warpStream.utils";
import { useWarp, type WarpTurn } from "@/lib/contexts/warpContext";
import { useGetWarpConfigQuery, useGetWarpLogIndexStatusQuery, useLazyGetWarpConversationQuery } from "@/lib/store/apis/warpApi";
import type { WarpConversation } from "@/lib/types/warp";
import { cn } from "@/lib/utils";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { Link } from "@tanstack/react-router";
import { ArrowDown, Clock, Database, History, Loader2, SquarePen, X } from "lucide-react";
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { pollWhileVisible } from "@/lib/store/polling";

const STARTERS = [
	"What did I spend on each provider in the last 7 days?",
	"Which model had the worst p99 latency yesterday?",
	"Who are my top 5 users by cost this week?",
	"Show me failed requests in the last 24 hours",
];

export default function WarpPanel() {
	const { t } = useTranslation("shell");
	const starters = [t("warp.starters.spend"), t("warp.starters.latency"), t("warp.starters.users"), t("warp.starters.failed")];
	// Node in state, not a ref: the controls mount after the loading branch, so a [] effect would miss them.
	const [controlsNode, setControlsNode] = useState<HTMLDivElement | null>(null);
	const [controlsHeight, setControlsHeight] = useState(112);
	useLayoutEffect(() => {
		if (!controlsNode || typeof ResizeObserver === "undefined") return;
		const observer = new ResizeObserver(() => setControlsHeight(controlsNode.offsetHeight));
		observer.observe(controlsNode);
		setControlsHeight(controlsNode.offsetHeight);
		return () => observer.disconnect();
	}, [controlsNode]);

	const warp = useWarp();
	const {
		data: config,
		isLoading: isConfigLoading,
		// Saving settings refetches config; without isFetching a stale `configured: false` shows "not set up".
		isFetching: isConfigFetching,
		isError: isConfigError,
		refetch: refetchConfig,
		// Refetched each time the dock opens, so models an administrator added or removed since show up.
	} = useGetWarpConfigQuery(undefined, { refetchOnMountOrArgChange: true });
	// Changing Warp's settings is Warp Update; everyone else gets the panel without the routes into them.
	const canConfigure = useRbac(RbacResource.Warp, RbacOperation.Update);

	// The launcher unmounts when the dock opens, so focus would otherwise fall back to the body.
	const closeRef = useRef<HTMLButtonElement>(null);
	useEffect(() => {
		if (warp?.isOpen) closeRef.current?.focus();
	}, [warp?.isOpen]);

	const {
		streamingText,
		streamingToolCalls,
		isStreaming,
		error,
		question,
		clearQuestion,
		send,
		stop,
		discard,
		resetConversation,
		openConversation,
	} = useWarpStream();

	const { containerRef, contentRef, isPinned, scrollToBottom } = useWarpAutoScroll();

	const [showHistory, setShowHistory] = useState(false);
	const activeConversationId = warp?.conversationId || undefined;
	const [loadConversation] = useLazyGetWarpConversationQuery();

	const isConfigured = config?.configured ?? false;
	// While Warp uses the Bifrost MCP (bifrost_mcp_enabled), it does not answer without
	// it: admins get the setup popup on every open, everyone else an ask-an-admin
	// message, and no one a composer. Decoupled (for now), it answers from its own tools.
	const bifrostMCPEnabled = !!config?.bifrost_mcp_enabled;
	const bifrostMCPAvailable = !!config?.bifrost_mcp_available;
	const needsBifrostMCP = isConfigured && bifrostMCPEnabled && !bifrostMCPAvailable;
	const bifrostMCPNotice = useWarpBifrostMCPNotice({ bifrostMCPEnabled, warpEnabled: isConfigured, bifrostMCPAvailable, setupOnly: true });

	const models = useMemo(() => warpModels(config), [config]);
	const selectedModel = resolveWarpModel(models, warp?.selectedModelKey ?? null);
	const requestModel = warpModelForRequest(models, selectedModel);
	// A turn that named a model and failed may have named one an administrator
	// just removed. Rereading the config drops the switcher back to what is
	// still exposed, so the retry does not repeat the same refusal.
	const sentModelRef = useRef(false);
	useEffect(() => {
		if (!error || !sentModelRef.current) return;
		sentModelRef.current = false;
		void refetchConfig();
	}, [error, refetchConfig]);
	// The Bifrost MCP can go away after the config was read; the refusal says so,
	// and rereading the config swaps the transcript for the setup state.
	useEffect(() => {
		if (error && decodeTurnError(error).code === "no_bifrost_mcp") void refetchConfig();
	}, [error, refetchConfig]);

	const [indexPollMs, setIndexPollMs] = useState(30000);
	const { data: indexStatus, isError: isIndexStatusError } = useGetWarpLogIndexStatusQuery(undefined, {
		skip: !isConfigured,
		...pollWhileVisible(indexPollMs),
	});
	useEffect(() => {
		setIndexPollMs(indexStatus?.state === "indexing" ? 5000 : 30000);
	}, [indexStatus?.state]);
	const indexChip = indexStatus;
	// A missing chip reads as "all fine", so a failed status request shows an explicit notice instead.
	const indexStatusUnavailable = !indexChip && isIndexStatusError;

	// Ids, not positions: removing or draining one must not remount, and so re-animate, the rest.
	const [queue, setQueue] = useState<{ id: number; text: string }[]>([]);
	const nextQueueId = useRef(0);
	// Blocks the drain during a stored load, or a follow-up is filed under the thread being left.
	const [isOpeningStored, setIsOpeningStored] = useState(false);
	// ask closes over the transcript, so the drain effect reads it via a ref to avoid rerunning every render.
	const askRef = useRef<((text: string) => void) | null>(null);
	const wasStreaming = useRef(isStreaming);
	// Bumped by any action that moves the panel on, so a late stored load cannot overwrite newer state.
	const openStoredEpoch = useRef(0);
	// Epoch bump and flag clear must happen together, or the queue stays blocked or drains too early.
	const abandonStoredLoad = () => {
		openStoredEpoch.current++;
		setIsOpeningStored(false);
	};
	useEffect(() => {
		// Return before updating wasStreaming so the streaming-to-idle transition survives the load.
		if (isOpeningStored) return;
		const drain = shouldDrainQueue(wasStreaming.current, isStreaming, queue.length, question !== null, !!error);
		wasStreaming.current = isStreaming;
		if (!drain) return;
		const [next, ...rest] = queue;
		setQueue(rest);
		askRef.current?.(next.text);
	}, [isStreaming, queue, question, error, isOpeningStored]);

	// A question handed over from outside (the ⌘K palette) starts its own thread once the panel is free.
	const startThreadRef = useRef<((text: string) => void) | null>(null);
	const handoffSeq = warp?.handoffSeq ?? 0;
	const takeHandoff = warp?.takeHandoff;
	const stream = warp?.stream;
	// Waits out the answer in flight and the follow-ups queued behind it, so they land in the thread they were written for.
	// Queued follow-ups hold the handoff even after an error or a clarification question: starting a thread clears the queue.
	const isBusy = isStreaming || isOpeningStored || queue.length > 0;
	useEffect(() => {
		if (!takeHandoff || !stream) return;
		const gate = {
			isConfigLoading,
			isConfigFetching,
			isConfigError,
			isConfigured,
			isBusy,
			isStreamingNow: stream.getSnapshot().isStreaming,
		};
		const text = nextWarpHandoff(gate, takeHandoff);
		if (text) startThreadRef.current?.(text);
	}, [handoffSeq, takeHandoff, stream, isConfigLoading, isConfigFetching, isConfigError, isConfigured, isBusy]);

	if (!warp) return null;

	const openStored = async (conversation: WarpConversation) => {
		// Clear the queue only after a successful load, so a failed open keeps queued messages.
		setIsOpeningStored(true);
		const epoch = ++openStoredEpoch.current;
		let detail;
		try {
			detail = await loadConversation(conversation.id).unwrap();
		} finally {
			// Only the load that still owns the epoch may unblock the queue.
			if (epoch === openStoredEpoch.current) setIsOpeningStored(false);
		}
		if (epoch !== openStoredEpoch.current) return;
		setQueue([]);
		// discard, not stop: stop() keeps the in-flight turn, which would land in the opened thread.
		discard();
		const stored = turnsFromStoredMessages(detail.messages);
		warp.replaceTurns(stored);
		openConversation(detail.id);
		// After openConversation, which clears the previous thread's question.
		warp.setQuestion(pendingWarpQuestion(stored));
		setShowHistory(false);
	};
	// "Turned off" and "never set up" both report configured:false but need different fixes.
	const isDisabledButComplete = !!config && !config.enabled && !!config.provider && !!config.model;

	const sendTurn = (text: string, history: WarpTurn[], label?: string, answeredQuestion?: string) => {
		abandonStoredLoad();
		warp.appendTurn({ role: "user", content: text, displayContent: label, answeredQuestion });
		clearQuestion();
		// Sending re-pins the transcript, or the new message lands off-screen.
		scrollToBottom();
		sentModelRef.current = !!requestModel;
		void send(history, text, requestModel);
	};
	const ask = (text: string, label?: string) => sendTurn(text, warp.turns, label, question?.question);
	askRef.current = ask;
	// Same steps as New chat. The history is passed as empty because warp.turns still holds the old thread this render.
	startThreadRef.current = (text: string) => {
		resetConversation();
		setQueue([]);
		warp.clear();
		setShowHistory(false);
		sendTurn(text, []);
	};

	// The queue does not auto-drain after an error; this is the manual way to resume it.
	const resumeQueue = () => {
		const [next, ...rest] = queue;
		if (next === undefined) return;
		setQueue(rest);
		askRef.current?.(next.text);
	};

	return (
		<div className="flex h-full min-h-0 w-full flex-col" data-testid="warp-panel">
			{canConfigure && <WarpBifrostMCPNoticeDialog notice={bifrostMCPNotice} />}
			<header className="flex h-13 shrink-0 items-center justify-between gap-2 border-b px-4">
				<div className="flex min-w-0 items-center gap-2">
					{/* -mt-0.5 corrects the glyph's optical centre, which sits below its box centre. */}
					<WarpIcon className="text-muted-foreground -mt-0.5 size-5 shrink-0" />
					<h2 className="truncate text-sm font-semibold">{t("nav.warp")}</h2>
					<Badge variant="secondary" className="shrink-0 text-[10px] font-normal">
						{t("warp.panel.preview")}
					</Badge>
					{indexChip && <WarpIndexChip status={indexChip} />}
					{indexStatusUnavailable && (
						<span
							className="text-muted-foreground border-border rounded-full border px-2 py-0.5 text-[11px]"
							data-testid="warp-index-status-unavailable"
							title={t("warp.panel.indexStatusTitle")}
						>
							{t("warp.panel.indexStatusUnavailable")}
						</span>
					)}
				</div>
				<div className="flex shrink-0 items-center gap-1">
					{isConfigured && !needsBifrostMCP && (
						<button
							type="button"
							aria-label={showHistory ? t("warp.panel.backToChat") : t("warp.panel.chatHistory")}
							aria-pressed={showHistory}
							data-testid="warp-history-btn"
							onClick={() => {
								abandonStoredLoad();
								setShowHistory((current) => !current);
							}}
							className={cn(
								"text-muted-foreground hover:bg-accent hover:text-accent-foreground flex size-7 cursor-pointer items-center justify-center rounded-md transition-colors",
								showHistory && "bg-accent text-accent-foreground",
							)}
						>
							<History className="size-3.5" />
						</button>
					)}
					{warp.turns.length > 0 && (
						<button
							type="button"
							aria-label={t("warp.panel.newChat")}
							data-testid="warp-new-chat-btn"
							onClick={() => {
								abandonStoredLoad();
								resetConversation();
								setShowHistory(false);
								setQueue([]);
								warp.clear();
							}}
							className="text-muted-foreground hover:bg-accent hover:text-accent-foreground flex size-7 cursor-pointer items-center justify-center rounded-md transition-colors"
						>
							<SquarePen className="size-3.5" />
						</button>
					)}
					<button
						ref={closeRef}
						type="button"
						aria-label={t("warp.panel.close")}
						data-testid="warp-close-btn"
						onClick={warp.close}
						className="text-muted-foreground hover:bg-accent hover:text-accent-foreground flex size-7 cursor-pointer items-center justify-center rounded-md transition-colors"
					>
						<X className="size-4" />
					</button>
				</div>
			</header>

			{/* A refetch only replaces the view while the cached config says "not set up": that is the
			    stale answer worth hiding. A configured Warp keeps its transcript and composer on screen. */}
			{isConfigLoading || (isConfigFetching && !isConfigured) ? (
				// An undefined config reads as unconfigured, so without this the setup prompt flashes on open.
				<div className="flex min-h-0 flex-1 items-center justify-center px-6" data-testid="warp-config-loading">
					<p className="text-muted-foreground text-xs">{t("warp.panel.loading")}</p>
				</div>
			) : isConfigError ? (
				<div className="flex min-h-0 flex-1 items-center justify-center px-6 text-center" data-testid="warp-config-error">
					<p className="text-destructive text-xs" role="alert">
						{t("warp.panel.loadFailed")}
					</p>
				</div>
			) : needsBifrostMCP ? (
				<div
					className="flex min-h-0 flex-1 flex-col items-center justify-center gap-2 px-6 text-center"
					data-testid="warp-needs-bifrost-mcp"
				>
					<span className="bg-muted text-muted-foreground flex size-9 items-center justify-center rounded-full">
						<WarpIcon className="size-5" />
					</span>
					<p className="text-sm font-medium">{t("warp.panel.needsBifrostMCP")}</p>
					{canConfigure ? (
						<>
							<p className="text-muted-foreground text-xs">{t("warp.panel.needsBifrostMCPHint")}</p>
							<Button size="sm" className="mt-1" onClick={bifrostMCPNotice.review} data-testid="warp-bifrost-mcp-set-up">
								{t("warp.panel.setUpBifrostMCP")}
							</Button>
						</>
					) : (
						<p className="text-muted-foreground text-xs" data-testid="warp-ask-admin-bifrost-mcp">
							{t("warp.panel.askAdminBifrostMCP")}
						</p>
					)}
				</div>
			) : isConfigured && showHistory ? (
				<div className="min-h-0 flex-1" data-testid="warp-history-view">
					<WarpHistory
						activeConversationId={activeConversationId}
						onOpen={openStored}
						onDeleted={(id) => {
							if (id !== activeConversationId) return;
							discard();
							setQueue([]);
							warp.clear();
							// Forget the id too, or the next message recreates the deleted thread.
							resetConversation();
						}}
					/>
				</div>
			) : !isConfigured ? (
				<div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-2 px-6 text-center" data-testid="warp-unconfigured">
					<span className="bg-muted text-muted-foreground flex size-9 items-center justify-center rounded-full">
						<WarpIcon className="size-5" />
					</span>
					<p className="text-sm font-medium">{isDisabledButComplete ? t("warp.panel.turnedOff") : t("warp.panel.notSetUp")}</p>
					{canConfigure ? (
						<>
							<p className="text-muted-foreground text-xs">
								{isDisabledButComplete ? t("warp.panel.enableHint") : t("warp.panel.chooseModel")}
							</p>
							<Button asChild size="sm" className="mt-1" data-testid="warp-configure-link">
								<Link to="/workspace/config/warp">{isDisabledButComplete ? t("warp.panel.openSettings") : t("warp.panel.configure")}</Link>
							</Button>
						</>
					) : (
						<p className="text-muted-foreground text-xs" data-testid="warp-ask-admin">
							{isDisabledButComplete ? t("warp.panel.askAdminTurnOn") : t("warp.panel.askAdminSetUp")}
						</p>
					)}
				</div>
			) : (
				<div className="relative flex min-h-0 flex-1 flex-col">
					{/* no-table stops a wide markdown table from stretching the Radix viewport past the panel. */}
					<div className="relative min-h-0 flex-1" ref={containerRef}>
						<ScrollArea className="h-full" viewportClassName="no-table">
							{/* Bottom padding tracks the floating controls, which grow when a question card shows. */}
							<div className="min-w-0 space-y-5 p-4" style={{ paddingBottom: controlsHeight + 16 }} ref={contentRef}>
								{warp.turns.length === 0 && !isStreaming ? (
									<div className="space-y-3 pt-6" data-testid="warp-empty-state">
										<p className="text-sm font-medium">{t("warp.panel.emptyTitle")}</p>
										<div className="space-y-1.5">
											{starters.map((starter) => (
												<button
													key={starter}
													type="button"
													onClick={() => ask(starter)}
													className="hover:bg-accent text-muted-foreground hover:text-foreground w-full cursor-pointer rounded-md border px-3 py-2 text-left text-xs transition-colors"
												>
													{starter}
												</button>
											))}
										</div>
									</div>
								) : (
									warp.turns.map((turn, index) => <WarpMessage key={index} turn={turn} isLatest={index === warp.turns.length - 1} />)
								)}
								{isStreaming && <WarpStreamingMessage text={streamingText} toolCalls={streamingToolCalls} isStreaming={isStreaming} />}
								{queue.length > 0 && (
									<div className="space-y-2">
										{error && (
											<Button type="button" size="sm" variant="outline" data-testid="warp-resume-queue" onClick={resumeQueue}>
												{t("warp.panel.resumeQueue")}
											</Button>
										)}
										{/* Drawn as the message it will become, dimmed until it sends, with a status line under it like a chat app's. */}
										<ul className="space-y-3" data-testid="warp-queued">
											{queue.map((item, index) => (
												<li key={item.id} className="warp-message-send space-y-1" data-testid="warp-queued-item">
													<div className="bg-muted/20 text-muted-foreground rounded-md border px-3 py-2 text-sm break-words whitespace-pre-wrap">
														{item.text}
													</div>
													<div className="text-muted-foreground flex items-center justify-end gap-1.5 text-[11px]">
														<Clock aria-hidden="true" className="size-3 shrink-0" />
														<span>{index === 0 && isStreaming ? t("warp.panel.sendsWhenFinished") : t("warp.panel.queued")}</span>
														<span aria-hidden="true">·</span>
														<button
															type="button"
															aria-label={t("warp.panel.removeQueued")}
															data-testid="warp-queued-remove"
															onClick={() => setQueue((current) => current.filter((queued) => queued.id !== item.id))}
															className="hover:text-foreground cursor-pointer rounded-sm px-1 py-0.5 transition-colors"
														>
															{t("warp.panel.remove")}
														</button>
													</div>
												</li>
											))}
										</ul>
									</div>
								)}
							</div>
						</ScrollArea>

						{/* Always mounted so it can scale out as well as in; invisible takes it out of the tab order and hit testing. */}
						<Button
							type="button"
							size="icon"
							variant="secondary"
							onClick={scrollToBottom}
							aria-label={t("warp.panel.jumpToLatest")}
							aria-hidden={isPinned}
							data-testid="warp-jump-to-latest"
							// Measured offset: a pending question makes the controls taller than any fixed value.
							style={{ bottom: controlsHeight + 16 }}
							className={cn(
								"absolute left-1/2 size-7 -translate-x-1/2 rounded-full shadow-md transition-[opacity,scale,visibility] duration-200 ease-out motion-reduce:transition-none",
								isPinned && "invisible scale-75 opacity-0",
							)}
						>
							<ArrowDown className="size-3.5" />
						</Button>
					</div>

					<div className="bg-card absolute inset-x-0 bottom-0" ref={setControlsNode}>
						<WarpComposer
							isStreaming={isStreaming}
							tray={
								question && !isStreaming ? (
									<WarpQuestionCard
										// A new question must not inherit the state of the card still folding back.
										key={questionCardKey(question)}
										question={question}
										onAnswer={ask}
										onSkip={() => {
											ask(t("warp.question.skipAnswer"));
										}}
									/>
								) : undefined
							}
							onCommand={(command) => {
								if (command.id === "clear") {
									stop();
									clearQuestion();
									resetConversation();
									setQueue([]);
									warp.clear();
								}
							}}
							models={models}
							selectedModel={selectedModel}
							onSelectModel={(model) => warp.selectModel(warpModelKey(model))}
							canConfigure={canConfigure}
							onSend={ask}
							onQueue={(text) => setQueue((current) => [...current, { id: nextQueueId.current++, text }])}
							// Stopping also drops queued follow-ups so they don't fire right after the cut.
							onStop={() => {
								setQueue([]);
								stop();
							}}
						/>
					</div>
				</div>
			)}
		</div>
	);
}
function WarpIndexChip({ status }: { status: Parameters<typeof indexStatusLabel>[0] }) {
	const { label, shortLabel, tone, detail } = indexStatusLabel(status);
	return (
		<Badge
			variant={tone === "error" ? "destructive" : "secondary"}
			title={detail ?? label}
			data-testid="warp-index-chip"
			data-state={status.state}
			className={cn("flex shrink-0 items-center gap-1 text-[10px] font-normal", tone === "muted" && "text-muted-foreground")}
		>
			{tone === "busy" ? <Loader2 className="size-2.5 animate-spin" /> : <Database className="size-2.5" />}
			{shortLabel ? (
				<>
					<span className="sm:hidden">{shortLabel}</span>
					<span className="hidden sm:inline">{label}</span>
				</>
			) : (
				label
			)}
		</Badge>
	);
}