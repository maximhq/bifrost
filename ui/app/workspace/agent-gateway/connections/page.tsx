import { AgentSelector } from "@/components/entitySelectors/agentSelector";
import FullPageLoader from "@/components/fullPageLoader";
import PageTitle from "@/components/pageTitle";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { getErrorMessage } from "@/lib/store";
import { useGetAgentConnectionsQuery } from "@/lib/store/apis/agentsApi";
import { CheckCircle2, ChevronLeft, ChevronRight, TriangleAlert, X } from "lucide-react";
import { parseAsArrayOf, parseAsInteger, parseAsString, useQueryStates } from "nuqs";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { ConnectionsTable } from "./views/connectionsTable";

const PAGE_SIZE = 25;
const ALL = "__all__";
const STATUS_OPTIONS = [
	{ value: "active", labelKey: "agentGateway.connections.statusActive" },
	{ value: "needs_reauth", labelKey: "agentGateway.connections.statusNeedsReauth" },
	{ value: "pending", labelKey: "agentGateway.connections.statusPending" },
] as const;

// CallbackNotice is the outcome of a sign-in the OAuth callback redirected back
// with: ?completed=1 on success, ?error=<message> on failure.
type CallbackNotice = { kind: "success" } | { kind: "error"; message: string };

export default function AgentConnectionsPage() {
	const { t } = useTranslation("observability");
	const [urlState, setUrlState] = useQueryStates(
		{
			agent: parseAsArrayOf(parseAsString).withDefault([]),
			status: parseAsString.withDefault(""),
			offset: parseAsInteger.withDefault(0),
		},
		{ history: "push" },
	);
	const [callback, setCallback] = useQueryStates({ completed: parseAsString, error: parseAsString });
	const [notice, setNotice] = useState<CallbackNotice | null>(null);
	const offset = urlState.offset;

	const { currentData, isLoading, isFetching, error } = useGetAgentConnectionsQuery({
		agent: urlState.agent.length ? urlState.agent : undefined,
		status: urlState.status ? [urlState.status] : undefined,
		limit: PAGE_SIZE,
		offset,
	});
	const connections = currentData?.connections ?? [];
	const totalCount = currentData?.total ?? 0;
	const hasFilters = Boolean(urlState.agent.length || urlState.status);

	// Keep the callback's outcome on screen and drop its params, so a reload or
	// a shared link does not show it again.
	useEffect(() => {
		if (callback.completed === null && callback.error === null) return;
		setNotice(callback.error !== null ? { kind: "error", message: callback.error } : { kind: "success" });
		void setCallback({ completed: null, error: null }, { history: "replace" });
	}, [callback.completed, callback.error, setCallback]);

	// Step back to the last page when a revoke empties the current one.
	useEffect(() => {
		if (isFetching || !currentData || offset < currentData.total) return;
		void setUrlState(
			{ offset: currentData.total === 0 ? 0 : Math.floor((currentData.total - 1) / PAGE_SIZE) * PAGE_SIZE },
			{ history: "replace" },
		);
	}, [currentData, isFetching, offset, setUrlState]);

	if (isLoading) return <FullPageLoader />;

	return (
		<div className="dark:bg-card no-padding-parent no-border-parent h-[calc(var(--app-content-viewport)_-_var(--app-bottom-padding))]">
			<div className="bg-card flex h-full w-full flex-col overflow-hidden rounded-md border p-4">
				<div className="mb-4 flex flex-wrap items-center justify-between gap-3">
					<PageTitle title={t("agentGateway.connections.title")}>{t("agentGateway.connections.description")}</PageTitle>
					<div className="flex items-center gap-2">
						<AgentSelector
							multiple
							value={urlState.agent}
							onChange={(agents) => void setUrlState({ agent: agents.length ? agents : null, offset: 0 })}
							placeholder={t("agentGateway.connections.allAgents")}
							className="w-64"
							data-testid="agent-connections-agent-filter"
						/>
						<Select
							value={urlState.status || ALL}
							onValueChange={(value) => void setUrlState({ status: value === ALL ? "" : value, offset: 0 })}
						>
							<SelectTrigger size="sm" className="w-44" data-testid="agent-connections-status-filter">
								<SelectValue />
							</SelectTrigger>
							<SelectContent>
								<SelectItem value={ALL}>{t("agentGateway.connections.allStatuses")}</SelectItem>
								{STATUS_OPTIONS.map((option) => (
									<SelectItem key={option.value} value={option.value}>
										{t(option.labelKey)}
									</SelectItem>
								))}
							</SelectContent>
						</Select>
					</div>
				</div>
				{notice ? (
					<Alert
						variant={notice.kind === "success" ? "info" : "destructive"}
						className="mb-3 shrink-0 has-[>svg]:grid-cols-[calc(var(--spacing)*4)_1fr_auto]"
						data-testid={notice.kind === "success" ? "agent-connections-completed-alert" : "agent-connections-error-alert"}
					>
						{notice.kind === "success" ? <CheckCircle2 /> : <TriangleAlert />}
						<AlertTitle>
							{notice.kind === "success" ? t("agentGateway.connections.completedTitle") : t("agentGateway.connections.errorTitle")}
						</AlertTitle>
						<AlertDescription className="break-all">
							{notice.kind === "success" ? t("agentGateway.connections.completedDescription") : notice.message}
						</AlertDescription>
						<Button
							type="button"
							variant="ghost"
							size="icon"
							className="col-start-3 row-span-2 row-start-1 -my-1.5 size-7"
							onClick={() => setNotice(null)}
							aria-label={t("close", { ns: "common" })}
							data-testid="agent-connections-alert-dismiss"
						>
							<X className="size-4" />
						</Button>
					</Alert>
				) : null}
				{error ? <div className="text-destructive mb-3 text-sm">{getErrorMessage(error)}</div> : null}
				<div className="flex grow flex-col overflow-hidden">
					<div className="mb-2 grow overflow-hidden rounded-sm border">
						<ConnectionsTable connections={connections} hasFilters={hasFilters} loading={!currentData && isFetching} />
					</div>
					{totalCount > 0 ? (
						<div className="flex shrink-0 items-center justify-between text-xs" data-testid="pagination">
							<div className="text-muted-foreground">
								{t("logs.entryRange", { start: offset + 1, end: Math.min(offset + PAGE_SIZE, totalCount), total: totalCount })}
							</div>
							<div className="flex items-center gap-2">
								<Button
									variant="ghost"
									size="sm"
									onClick={() => void setUrlState({ offset: Math.max(0, offset - PAGE_SIZE) })}
									disabled={offset === 0}
									aria-label={t("labels.previousPage")}
								>
									<ChevronLeft className="size-3" />
								</Button>
								<span>{t("logs.pageRange", { page: Math.floor(offset / PAGE_SIZE) + 1, total: Math.ceil(totalCount / PAGE_SIZE) })}</span>
								<Button
									variant="ghost"
									size="sm"
									onClick={() => void setUrlState({ offset: offset + PAGE_SIZE })}
									disabled={offset + PAGE_SIZE >= totalCount}
									aria-label={t("labels.nextPage")}
								>
									<ChevronRight className="size-3" />
								</Button>
							</div>
						</div>
					) : null}
				</div>
			</div>
		</div>
	);
}