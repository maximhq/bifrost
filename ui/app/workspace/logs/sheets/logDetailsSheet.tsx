import { SheetNavigationButtons } from "@/components/sheetNavigationButtons";
import { Button } from "@/components/ui/button";
import { Sheet, SheetContent, SheetTitle } from "@/components/ui/sheet";
import { useSheetNavigation } from "@/hooks/useSheetNavigation";
import { useGetLogByIdQuery } from "@/lib/store/apis/logsApi";
import { useGetPromptQuery } from "@/lib/store/apis/promptsApi";
import type { LogEntry } from "@/lib/types/logs";
import { Loader2 } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { LogDetailView } from "./logDetailView";

interface LogDetailSheetProps {
	log: LogEntry | null;
	open: boolean;
	onOpenChange: (open: boolean) => void;
	handleDelete?: (log: LogEntry) => void;
	onNavigate?: (direction: "prev" | "next") => void;
	hasPrev?: boolean;
	hasNext?: boolean;
	canReveal?: boolean;
	onViewSession?: (sessionId: string, logId: string) => void;
	onFilterByParentRequestId?: (parentRequestId: string) => void;
	onFilterBySessionId?: (sessionId: string) => void;
	onOpenLog?: (logId: string) => void;
}

// Stop polling after this many consecutive failed detail fetches so a deleted or
// unreachable log does not trigger indefinite 2s requests while the sheet stays open.
const MAX_ERROR_POLL_ATTEMPTS = 3;

export function LogDetailSheet({
	log,
	open,
	onOpenChange,
	handleDelete,
	onNavigate,
	hasPrev = false,
	hasNext = false,
	canReveal = false,
	onViewSession,
	onFilterByParentRequestId,
	onFilterBySessionId,
	onOpenLog,
}: LogDetailSheetProps) {
	const { t } = useTranslation("observability");
	const [pollingInterval, setPollingInterval] = useState(0);
	const [errorRetries, setErrorRetries] = useState(0);
	const lastErrorRequestIdRef = useRef<string | undefined>(undefined);
	const {
		data: fullLog,
		isLoading,
		isFetching,
		isError,
		requestId,
	} = useGetLogByIdQuery(log ? { id: log.id, timestamp: log.timestamp } : "", {
		skip: !open || !log?.id,
		pollingInterval,
		skipPollingIfUnfocused: true,
	});

	useEffect(() => {
		setErrorRetries(0);
		lastErrorRequestIdRef.current = undefined;
	}, [log?.id, open]);

	useEffect(() => {
		if (!isError) {
			setErrorRetries(0);
			lastErrorRequestIdRef.current = undefined;
			return;
		}
		if (!isFetching && requestId && lastErrorRequestIdRef.current !== requestId) {
			lastErrorRequestIdRef.current = requestId;
			setErrorRetries((count) => count + 1);
		}
	}, [isError, isFetching, requestId]);

	const shouldPoll = (isError && errorRetries < MAX_ERROR_POLL_ATTEMPTS) || fullLog?.status === "processing";

	const isFullDataReady = log != null && (isError || (fullLog?.id === log.id && !isLoading));
	// Prefer full log when loaded; otherwise list row — enables prompt fetch in parallel with getLogById
	const selectedPromptId = log ? (fullLog?.id === log.id ? fullLog : log).selected_prompt_id : undefined;
	const { data: selectedPromptData } = useGetPromptQuery(selectedPromptId ?? "", {
		skip: !open || !selectedPromptId,
	});

	useEffect(() => {
		setPollingInterval(shouldPoll ? 2000 : 0);
	}, [shouldPoll]);

	// Keyboard navigation: arrow up/down to navigate between logs
	const { prev: prevKeys, next: nextKeys } = useSheetNavigation({
		enabled: open,
		hasPrev,
		hasNext,
		onNavigate: (direction) => onNavigate?.(direction),
	});

	if (!log) return null;

	// Show a loader only on the initial fetch, not during background polling refetches.
	const displayLog: LogEntry = isFullDataReady && fullLog ? fullLog : log;
	const resolvedSelectedPromptName = selectedPromptData?.prompt?.name ?? displayLog.selected_prompt_name ?? "";

	return (
		<Sheet open={open} onOpenChange={onOpenChange}>
			<SheetContent
				resizeKey="log-details"
				className="border-secondary flex w-full flex-col gap-2 overflow-x-hidden border p-0 sm:max-w-[60%] 2xl:max-w-[40%]"
			>
				{!isFullDataReady ? (
					<div className="flex h-full items-center justify-center">
						<SheetTitle className="sr-only">{t("logs.detail.loadingDetails")}</SheetTitle>
						<Loader2 className="text-muted-foreground h-6 w-6 animate-spin" />
					</div>
				) : (
					<LogDetailView
						log={displayLog}
						resolvedSelectedPromptName={resolvedSelectedPromptName}
						handleDelete={handleDelete}
						canReveal={canReveal}
						onClose={() => onOpenChange(false)}
						onFilterByParentRequestId={onFilterByParentRequestId}
						onFilterBySessionId={onFilterBySessionId}
						onOpenLog={onOpenLog}
						headerAction={
							<>
								{displayLog.parent_request_id && onViewSession ? (
									<Button
										variant="outline"
										size="sm"
										data-testid="session-button-view"
										onClick={() => onViewSession(displayLog.parent_request_id as string, displayLog.id)}
									>
										{t("logs.detail.viewSession")}
									</Button>
								) : null}
								<SheetNavigationButtons
									hasPrev={hasPrev}
									hasNext={hasNext}
									onNavigate={(dir) => onNavigate?.(dir)}
									prevKeys={prevKeys}
									nextKeys={nextKeys}
									entityLabel={t("logs.detail.entityLog")}
								/>
							</>
						}
					/>
				)}
			</SheetContent>
		</Sheet>
	);
}