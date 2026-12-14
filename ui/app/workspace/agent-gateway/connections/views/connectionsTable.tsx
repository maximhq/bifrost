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
import { PIN_SHADOW_RIGHT } from "@/components/table/columnPinning";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { getLocale } from "@/lib/i18n";
import { dateFnsLocale } from "@/lib/i18n/dateLocale";
import { getErrorMessage } from "@/lib/store";
import { useReauthAgentConnectionMutation, useRevokeAgentConnectionMutation } from "@/lib/store/apis/agentsApi";
import type { AgentConnection } from "@/lib/types/agents";
import { formatDistanceToNow } from "date-fns";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

const EMPTY_VALUE = <span className="text-muted-foreground">—</span>;

// ownerName names who a connection belongs to: the user for a user-owned row,
// the virtual key for a virtual key's, falling back to their IDs.
function ownerName(connection: AgentConnection): string | undefined {
	if (connection.auth_mode === "vk") return connection.virtual_key?.name || connection.virtual_key?.id;
	return connection.user?.name || connection.user?.email || connection.user_id || connection.user?.id;
}

function StatusBadge({ connection }: { connection: AgentConnection }) {
	const { t } = useTranslation("observability");
	let variant: "success" | "warning" | "secondary" = "secondary";
	let label = connection.status;
	if (connection.kind === "sign_in") {
		label = t("agentGateway.connections.statusPending");
	} else if (connection.status === "active") {
		variant = "success";
		label = t("agentGateway.connections.statusActive");
	} else if (connection.status === "needs_reauth") {
		variant = "warning";
		label = t("agentGateway.connections.statusNeedsReauth");
	}
	const badge = (
		<Badge variant={variant} data-testid={`agent-connections-status-${connection.id}`}>
			{label}
		</Badge>
	);
	if (!connection.status_reason) return badge;
	return (
		<Tooltip>
			<TooltipTrigger asChild>{badge}</TooltipTrigger>
			<TooltipContent className="max-w-xs break-words">{connection.status_reason}</TooltipContent>
		</Tooltip>
	);
}

export function ConnectionsTable({
	connections,
	hasFilters,
	loading,
}: {
	connections: AgentConnection[];
	hasFilters: boolean;
	/** The rows for the current filters are still loading. */
	loading: boolean;
}) {
	const { t } = useTranslation("observability");
	const [reauth, { isLoading: isReconnecting }] = useReauthAgentConnectionMutation();
	const [revoke, { isLoading: isRevoking }] = useRevokeAgentConnectionMutation();
	const [revokeTarget, setRevokeTarget] = useState<AgentConnection | null>(null);
	const isSignIn = revokeTarget?.kind === "sign_in";

	const relativeTime = (value?: string) =>
		value ? formatDistanceToNow(new Date(value), { addSuffix: true, locale: dateFnsLocale(getLocale()) }) : EMPTY_VALUE;

	const reconnect = async (connection: AgentConnection) => {
		try {
			const { authorize_url } = await reauth(connection.id).unwrap();
			window.location.assign(authorize_url);
		} catch (error) {
			toast.error(t("agentGateway.connections.reconnectFailed"), { description: getErrorMessage(error) });
		}
	};

	const confirmRevoke = async () => {
		const target = revokeTarget;
		if (!target) return;
		try {
			await revoke(target.id).unwrap();
			toast.success(target.kind === "sign_in" ? t("agentGateway.connections.signInCancelled") : t("agentGateway.connections.revoked"));
			// Close the dialog only if it still shows this row.
			setRevokeTarget((current) => (current?.id === target.id ? null : current));
		} catch (error) {
			toast.error(getErrorMessage(error));
		}
	};

	return (
		<>
			<Table containerClassName="h-full overflow-auto" className="w-full" data-testid="agent-connections-table">
				<TableHeader className="bg-muted sticky top-0 z-20">
					<TableRow>
						<TableHead className="font-semibold">{t("filters.agent")}</TableHead>
						<TableHead className="font-semibold">{t("agentGateway.connections.owner")}</TableHead>
						<TableHead className="font-semibold">{t("filters.status")}</TableHead>
						<TableHead className="font-semibold">{t("agentGateway.connections.scopes")}</TableHead>
						<TableHead className="font-semibold">{t("agentGateway.connections.expires")}</TableHead>
						<TableHead className="font-semibold">{t("agentGateway.connections.lastRefreshed")}</TableHead>
						<TableHead className="font-semibold">{t("agentGateway.connections.created")}</TableHead>
						<TableHead className={`bg-muted sticky right-0 z-10 ${PIN_SHADOW_RIGHT}`} />
					</TableRow>
				</TableHeader>
				<TableBody>
					{connections.length === 0 && loading ? (
						<TableRow>
							<TableCell colSpan={8} className="text-muted-foreground h-24 text-center text-sm" data-testid="agent-connections-loading">
								{t("loading", { ns: "common" })}
							</TableCell>
						</TableRow>
					) : connections.length === 0 ? (
						<TableRow>
							<TableCell
								colSpan={8}
								className="text-muted-foreground h-24 text-center text-sm whitespace-normal"
								data-testid={hasFilters ? "agent-connections-no-match" : "agent-connections-empty"}
							>
								{hasFilters ? t("agentGateway.connections.noMatch") : t("agentGateway.connections.empty")}
							</TableCell>
						</TableRow>
					) : (
						connections.map((connection) => {
							const owner = ownerName(connection);
							return (
								<TableRow key={connection.id} className="group" data-testid={`agent-connections-row-${connection.id}`}>
									<TableCell className="font-medium">
										<div className="max-w-[240px] truncate">{connection.agent_name}</div>
									</TableCell>
									<TableCell>
										<div className="max-w-[220px] truncate text-sm">{owner ?? EMPTY_VALUE}</div>
										<div className="text-muted-foreground text-xs">
											{connection.auth_mode === "vk" ? t("labels.virtualKey") : t("labels.user")}
										</div>
									</TableCell>
									<TableCell>
										<StatusBadge connection={connection} />
									</TableCell>
									<TableCell className="font-mono text-xs" title={connection.scopes?.join(" ")}>
										<div className="max-w-[240px] truncate">{connection.scopes?.length ? connection.scopes.join(" ") : EMPTY_VALUE}</div>
									</TableCell>
									<TableCell className="text-muted-foreground text-sm">{relativeTime(connection.expires_at)}</TableCell>
									<TableCell className="text-muted-foreground text-sm">{relativeTime(connection.last_refreshed_at)}</TableCell>
									<TableCell className="text-muted-foreground text-sm">{relativeTime(connection.created_at)}</TableCell>
									<TableCell
										className={`group-hover:bg-muted dark:bg-card dark:group-hover:bg-muted sticky right-0 z-10 bg-white ${PIN_SHADOW_RIGHT}`}
									>
										<div className="flex justify-end gap-2">
											{connection.can_reconnect ? (
												<Button
													variant="outline"
													size="sm"
													disabled={isReconnecting}
													onClick={() => void reconnect(connection)}
													data-testid={`agent-connections-reconnect-${connection.id}`}
												>
													{t("agentGateway.connections.reconnect")}
												</Button>
											) : null}
											{connection.can_revoke ? (
												<Button
													variant="outline"
													size="sm"
													onClick={() => setRevokeTarget(connection)}
													data-testid={`agent-connections-revoke-${connection.id}`}
												>
													{connection.kind === "sign_in"
														? t("agentGateway.connections.cancelSignIn")
														: t("agentGateway.connections.revoke")}
												</Button>
											) : null}
										</div>
									</TableCell>
								</TableRow>
							);
						})
					)}
				</TableBody>
			</Table>
			<AlertDialog open={revokeTarget !== null} onOpenChange={(open) => !open && setRevokeTarget(null)}>
				<AlertDialogContent>
					<AlertDialogHeader>
						<AlertDialogTitle>
							{isSignIn ? t("agentGateway.connections.cancelSignInTitle") : t("agentGateway.connections.revokeTitle")}
						</AlertDialogTitle>
						<AlertDialogDescription>
							{isSignIn
								? t("agentGateway.connections.cancelSignInDescription", { agent: revokeTarget?.agent_name })
								: t("agentGateway.connections.revokeDescription", { agent: revokeTarget?.agent_name })}
						</AlertDialogDescription>
					</AlertDialogHeader>
					<AlertDialogFooter>
						<AlertDialogCancel data-testid="agent-connections-revoke-cancel">{t("labels.cancel")}</AlertDialogCancel>
						<AlertDialogAction
							disabled={isRevoking}
							onClick={(event) => {
								event.preventDefault();
								void confirmRevoke();
							}}
							data-testid="agent-connections-revoke-confirm"
						>
							{isSignIn ? t("agentGateway.connections.cancelSignIn") : t("agentGateway.connections.revoke")}
						</AlertDialogAction>
					</AlertDialogFooter>
				</AlertDialogContent>
			</AlertDialog>
		</>
	);
}