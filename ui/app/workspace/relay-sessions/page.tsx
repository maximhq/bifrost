// Relay credentials: each user's and virtual key's own sign-in or header values for per-user relays,
// and the sign-ins still pending, from /api/relay-sessions. A row can be revoked here.

import FullPageLoader from "@/components/fullPageLoader";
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
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { useDebouncedValue } from "@/hooks/useDebounce";
import { useToast } from "@/hooks/use-toast";
import { getErrorMessage, useGetRelaySessionsQuery, useRevokeRelaySessionMutation } from "@/lib/store";
import { RelaySessionRow, RelaySessionStatus } from "@/lib/types/relaySessions";
import { parseAsInteger, parseAsString, useQueryStates } from "nuqs";
import { useState } from "react";
import { useTranslation } from "react-i18next";

const PAGE_SIZE = 50;

// The MCP sessions status labels read the same for relay rows.
const STATUS_KEYS = {
	active: "sessions.status.active",
	pending: "sessions.status.pending",
	needs_reauth: "sessions.status.needsReauth",
	needs_update: "sessions.status.needsUpdate",
	orphaned: "sessions.status.orphaned",
} as const satisfies Record<RelaySessionStatus, string>;

export default function RelaySessionsPage() {
	const { t } = useTranslation("config");
	const { t: tMcp } = useTranslation("mcp");
	const { t: tCommon } = useTranslation("common");
	const { toast } = useToast();
	const [urlState, setUrlState] = useQueryStates(
		{ q: parseAsString.withDefault(""), offset: parseAsInteger.withDefault(0), completed: parseAsString, error: parseAsString },
		{ history: "push" },
	);
	const search = useDebouncedValue(urlState.q, 300);
	const { data, isLoading, isError, error, isFetching } = useGetRelaySessionsQuery({
		q: search || undefined,
		limit: PAGE_SIZE,
		offset: urlState.offset,
	});
	const [revoke, { isLoading: revoking }] = useRevokeRelaySessionMutation();
	const [pendingRevoke, setPendingRevoke] = useState<RelaySessionRow | null>(null);

	if (isLoading) return <FullPageLoader />;
	if (isError) {
		return (
			<div className="border-destructive bg-destructive/10 text-destructive mx-auto w-full max-w-7xl rounded-lg border p-6 text-sm">
				{t("relays.sessions.loadFailed", { message: getErrorMessage(error) })}
			</div>
		);
	}

	const rows = data?.sessions ?? [];
	const total = data?.total_count ?? 0;
	const handleRevoke = async () => {
		if (!pendingRevoke) return;
		try {
			await revoke(pendingRevoke.id).unwrap();
			toast({ title: t("relays.sessions.revoked") });
		} catch (err) {
			toast({ title: getErrorMessage(err), variant: "destructive" });
		} finally {
			setPendingRevoke(null);
		}
	};

	return (
		<div className="mx-auto flex w-full max-w-7xl flex-col gap-4" data-testid="relay-sessions-page">
			<div>
				<h1 className="text-lg font-semibold">{t("relays.sessions.title")}</h1>
				<p className="text-muted-foreground text-sm">{t("relays.sessions.description")}</p>
			</div>
			{urlState.completed === "1" && (
				<Alert data-testid="relay-sessions-completed">
					<AlertDescription>{t("relays.sessions.completed")}</AlertDescription>
				</Alert>
			)}
			{urlState.error && (
				<Alert variant="destructive" data-testid="relay-sessions-callback-failed">
					<AlertDescription>{t("relays.sessions.callbackFailed", { message: urlState.error })}</AlertDescription>
				</Alert>
			)}
			<Input
				value={urlState.q}
				onChange={(e) => void setUrlState({ q: e.target.value || null, offset: 0 })}
				placeholder={t("relays.sessions.searchPlaceholder")}
				aria-label={t("relays.sessions.searchPlaceholder")}
				className="max-w-sm"
				data-testid="relay-sessions-search"
			/>
			{rows.length === 0 ? (
				<div className="text-muted-foreground rounded-md border p-8 text-center text-sm" data-testid="relay-sessions-empty">
					{t("relays.sessions.empty")}
				</div>
			) : (
				<div className="rounded-md border">
					<Table>
						<TableHeader>
							<TableRow>
								<TableHead>{t("relays.sessions.relay")}</TableHead>
								<TableHead>{tMcp("sessions.columns.type")}</TableHead>
								<TableHead>{tMcp("sessions.columns.boundTo")}</TableHead>
								<TableHead>{tMcp("sessions.columns.status")}</TableHead>
								<TableHead>{tMcp("sessions.columns.created")}</TableHead>
								<TableHead />
							</TableRow>
						</TableHeader>
						<TableBody>
							{rows.map((row) => (
								<TableRow key={row.id} data-testid={`relay-session-row-${row.id}`}>
									<TableCell className="font-medium">{row.relay.name}</TableCell>
									<TableCell>
										<Badge variant="outline">
											{row.auth_kind === "headers" ? tMcp("sessions.kind.headers") : tMcp("sessions.kind.oauth")}
										</Badge>
									</TableCell>
									<TableCell>{ownerLabel(row)}</TableCell>
									<TableCell>{tMcp(STATUS_KEYS[row.status])}</TableCell>
									<TableCell className="text-muted-foreground">{new Date(row.created_at).toLocaleString()}</TableCell>
									<TableCell className="text-right">
										<Button
											variant="outline"
											size="sm"
											onClick={() => setPendingRevoke(row)}
											data-testid={`relay-session-revoke-${row.id}`}
										>
											{t("relays.sessions.revoke")}
										</Button>
									</TableCell>
								</TableRow>
							))}
						</TableBody>
					</Table>
				</div>
			)}
			{total > PAGE_SIZE && (
				<div className="flex justify-end gap-2">
					<Button
						variant="outline"
						size="sm"
						disabled={urlState.offset === 0 || isFetching}
						onClick={() => void setUrlState({ offset: Math.max(0, urlState.offset - PAGE_SIZE) })}
					>
						{t("relays.sessions.previous")}
					</Button>
					<Button
						variant="outline"
						size="sm"
						disabled={urlState.offset + PAGE_SIZE >= total || isFetching}
						onClick={() => void setUrlState({ offset: urlState.offset + PAGE_SIZE })}
					>
						{t("relays.sessions.next")}
					</Button>
				</div>
			)}
			<AlertDialog open={!!pendingRevoke} onOpenChange={(open) => !open && setPendingRevoke(null)}>
				<AlertDialogContent>
					<AlertDialogHeader>
						<AlertDialogTitle>{t("relays.sessions.revokeTitle")}</AlertDialogTitle>
						<AlertDialogDescription>{t("relays.sessions.revokeBody")}</AlertDialogDescription>
					</AlertDialogHeader>
					<AlertDialogFooter>
						<AlertDialogCancel disabled={revoking}>{tCommon("cancel")}</AlertDialogCancel>
						<AlertDialogAction onClick={handleRevoke} disabled={revoking} data-testid="relay-session-revoke-confirm">
							{t("relays.sessions.revoke")}
						</AlertDialogAction>
					</AlertDialogFooter>
				</AlertDialogContent>
			</AlertDialog>
		</div>
	);
}

// ownerLabel names who a row belongs to: the user, else the virtual key.
function ownerLabel(row: RelaySessionRow): string {
	if (row.auth_mode === "user") return row.user?.name || row.user_id || "-";
	return row.virtual_key?.name || row.virtual_key?.id || "-";
}