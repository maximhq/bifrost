// Landing page of a relay_auth_required link and of a relay sign-in's callback:
//   - {base}/workspace/relay-sessions/auth?flow={id}#t={token}               a pending OAuth sign-in
//   - {base}/workspace/relay-sessions/auth?flow={id}&kind=headers#t={token}  a pending header submission
//   - {base}/workspace/relay-sessions/auth?status=success|failed&relay=...    the sign-in's outcome
// It reads and completes the flow on the relay routes (/api/relay-sessions/...), never MCP's.

import HeadersForm from "@/components/headersForm";
import FullPageLoader from "@/components/fullPageLoader";
import { Button } from "@/components/ui/button";
import { useToast } from "@/hooks/use-toast";
import { getActiveTempToken } from "@/lib/store/apis/tempToken";
import {
	getErrorCode,
	getErrorMessage,
	useGetRelayHeadersFlowQuery,
	useGetRelayOAuthFlowQuery,
	useIsAuthEnabledQuery,
	useStartRelayOAuthFlowMutation,
	useSubmitRelayHeadersFlowMutation,
} from "@/lib/store";
import { RelayHeadersFlowDetail, RelayOAuthFlowDetail } from "@/lib/types/relaySessions";
import { getCurrentAppPath } from "@/lib/utils/basePath";
import { buildLoginHref } from "@/lib/utils/loginGoto";
import { CheckCircle2, ExternalLink, KeyRound, Loader2, LogIn, ShieldCheck, XCircle } from "lucide-react";
import { useQueryState } from "nuqs";
import React, { useState } from "react";
import { useTranslation } from "react-i18next";

// Mirrors handlers.TempTokenRejectedCode: a presented token was refused.
const TEMP_TOKEN_REJECTED_CODE = "temp_token_rejected";

export default function RelaySessionsAuthPage() {
	const { t: tMcp } = useTranslation("mcp");
	const [flowId] = useQueryState("flow");
	const [kind] = useQueryState("kind");
	const [status] = useQueryState("status");
	if (status === "success" || status === "failed") {
		return <OutcomeView success={status === "success"} />;
	}
	if (!flowId) {
		return <NoticeCard heading={tMcp("sessions.auth.missingFlowTitle")} />;
	}
	return kind === "headers" ? <HeadersView flowId={flowId} /> : <OAuthView flowId={flowId} />;
}

/** OAuthView shows a pending relay sign-in and sends the browser to the provider to complete it. */
function OAuthView({ flowId }: { flowId: string }) {
	const { t } = useTranslation("config");
	const { t: tMcp } = useTranslation("mcp");
	const { toast } = useToast();
	const { data: flow, isLoading, isError, error } = useGetRelayOAuthFlowQuery(flowId);
	const [start, { isLoading: starting }] = useStartRelayOAuthFlowMutation();
	if (isLoading) return <FullPageLoader />;
	if (isError || !flow) return <FlowErrorView error={error} />;
	if (flow.status !== "pending") return <NoticeCard heading={tMcp("sessions.auth.flowNoLonger")} body={t("relays.auth.retryHint")} />;

	const handleStart = async () => {
		try {
			const res = await start(flowId).unwrap();
			window.location.href = res.authorize_url;
		} catch (err) {
			toast({ title: tMcp("sessions.auth.startFailed"), description: getErrorMessage(err), variant: "destructive" });
		}
	};
	return (
		<CenteredCard>
			<IconBadge icon={<ShieldCheck className="text-primary size-6" />} />
			<h1 className="text-xl font-semibold tracking-tight">{t("relays.auth.signInTitle", { name: flow.relay.name })}</h1>
			<p className="text-muted-foreground mt-2 text-sm">{t("relays.auth.signInBody")}</p>
			<FlowDetails flow={flow} />
			<div className="mt-6">
				<Button onClick={handleStart} disabled={starting} data-testid="relay-auth-sign-in-button">
					{starting ? <Loader2 className="size-4 animate-spin" /> : <ExternalLink className="size-4" />}
					<span>{flow.has_active_token ? tMcp("sessions.actions.reauthenticate") : tMcp("sessions.auth.authenticate")}</span>
				</Button>
			</div>
		</CenteredCard>
	);
}

/** HeadersView takes the user's own values for the headers a relay declares and stores them. */
function HeadersView({ flowId }: { flowId: string }) {
	const { t } = useTranslation("config");
	const { t: tMcp } = useTranslation("mcp");
	const { toast } = useToast();
	const { data: flow, isLoading, isError, error } = useGetRelayHeadersFlowQuery(flowId);
	const [submit, { isLoading: saving }] = useSubmitRelayHeadersFlowMutation();
	const [saved, setSaved] = useState(false);
	if (saved && flow) {
		return (
			<CenteredCard>
				<IconBadge icon={<CheckCircle2 className="text-primary size-6" />} />
				<h1 className="text-xl font-semibold tracking-tight">{t("relays.auth.savedTitle")}</h1>
				<p className="text-muted-foreground mt-2 text-sm" data-testid="relay-auth-headers-saved">
					{t("relays.auth.savedBody", { name: flow.relay.name })}
				</p>
			</CenteredCard>
		);
	}
	if (isLoading) return <FullPageLoader />;
	if (isError || !flow) return <FlowErrorView error={error} />;
	if (flow.status !== "pending")
		return <NoticeCard heading={tMcp("sessions.auth.submissionExpiredTitle")} body={t("relays.auth.retryHint")} />;

	const handleSubmit = async (values: Record<string, string>) => {
		try {
			await submit({ flowId, headers: values }).unwrap();
			setSaved(true);
		} catch (err) {
			toast({ title: tMcp("sessions.auth.submissionFailed"), description: getErrorMessage(err), variant: "destructive" });
		}
	};
	return (
		<CenteredCard>
			<IconBadge icon={<KeyRound className="text-primary size-6" />} />
			<h1 className="text-xl font-semibold tracking-tight">{t("relays.auth.headersTitle", { name: flow.relay.name })}</h1>
			<p className="text-muted-foreground mt-2 text-sm">{t("relays.auth.headersBody")}</p>
			<FlowDetails flow={flow} />
			<div className="mt-6">
				<HeadersForm
					requiredKeys={flow.required_header_keys}
					previouslySubmittedKeys={flow.submitted_keys}
					onSubmit={handleSubmit}
					busy={saving}
					submitLabel={tMcp("sessions.auth.submit")}
					testIdPrefix="relay-auth-headers"
				/>
			</div>
		</CenteredCard>
	);
}

/** OutcomeView reports how a relay sign-in that ended on the provider's callback went. */
function OutcomeView({ success }: { success: boolean }) {
	const { t } = useTranslation("config");
	const { t: tMcp } = useTranslation("mcp");
	const [relay] = useQueryState("relay");
	const [error] = useQueryState("error");
	return (
		<CenteredCard>
			<IconBadge
				icon={success ? <CheckCircle2 className="text-primary size-6" /> : <XCircle className="text-destructive size-6" />}
				destructive={!success}
			/>
			<h1 className="text-xl font-semibold tracking-tight" data-testid={success ? "relay-auth-success" : "relay-auth-failed"}>
				{success ? tMcp("sessions.auth.successTitle") : tMcp("sessions.auth.failedTitle")}
			</h1>
			<p className="text-muted-foreground mt-2 text-sm">
				{success ? t("relays.auth.successBody", { name: relay ?? "" }) : error || tMcp("sessions.auth.failedFallback")}
			</p>
			{!success && <p className="text-muted-foreground mt-2 text-sm">{t("relays.auth.retryHint")}</p>}
		</CenteredCard>
	);
}

/** FlowErrorView answers a flow that could not be read: a link that needs a sign-in, is someone else's, or is gone. */
function FlowErrorView({ error }: { error: unknown }) {
	const { t } = useTranslation("config");
	const { t: tMcp } = useTranslation("mcp");
	const { data: authState } = useIsAuthEnabledQuery();
	const [usingTempToken] = useState(() => getActiveTempToken() !== null);
	const status = (error as { status?: number } | undefined)?.status;
	const signedOut = authState?.is_auth_enabled === true && authState.has_valid_token === false;
	if (status === 401) {
		// A rejected token means the link is finished; any other 401 is fixed by signing in.
		if (getErrorCode(error) !== TEMP_TOKEN_REJECTED_CODE && (signedOut || !usingTempToken)) {
			return (
				<CenteredCard>
					<h1 className="text-xl font-semibold">{tMcp("sessions.auth.signInRequiredTitle")}</h1>
					<div className="mt-6">
						<Button asChild>
							<a href={buildLoginHref(getCurrentAppPath())} data-testid="relay-auth-sign-in-to-bifrost">
								<LogIn className="size-4" />
								{tMcp("sessions.auth.signInRequiredAction")}
							</a>
						</Button>
					</div>
				</CenteredCard>
			);
		}
		return <NoticeCard heading={tMcp("sessions.auth.invalidLinkTitle")} body={t("relays.auth.retryHint")} />;
	}
	if (status === 403) return <NoticeCard heading={tMcp("sessions.auth.notYoursTitle")} body={t("relays.auth.retryHint")} />;
	if (status === 404 || status === 410) return <NoticeCard heading={tMcp("sessions.auth.flowExpired")} body={t("relays.auth.retryHint")} />;
	return <NoticeCard heading={tMcp("sessions.auth.loadFailedTitle")} body={getErrorMessage(error)} />;
}

/** FlowDetails lists the relay, who the flow belongs to and when its link expires. */
function FlowDetails({ flow }: { flow: RelayOAuthFlowDetail | RelayHeadersFlowDetail }) {
	const { t } = useTranslation("config");
	const { t: tMcp } = useTranslation("mcp");
	const owner = flow.flow_mode === "user" ? flow.user?.name || flow.user_id : flow.virtual_key?.name || flow.virtual_key?.id;
	return (
		<dl className="bg-muted/40 mt-6 space-y-3 rounded-sm border p-4 text-sm">
			<DetailRow label={t("relays.sessions.relay")} value={flow.relay.name} />
			<DetailRow label={tMcp("sessions.columns.boundTo")} value={owner ?? "-"} />
			<DetailRow label={tMcp("sessions.auth.flowExpires")} value={new Date(flow.expires_at).toLocaleString()} />
		</dl>
	);
}

/** DetailRow is one label and value of FlowDetails. */
function DetailRow({ label, value }: { label: string; value: React.ReactNode }) {
	return (
		<div className="flex items-start justify-between gap-4">
			<dt className="text-muted-foreground">{label}</dt>
			<dd className="text-right font-medium break-all">{value}</dd>
		</div>
	);
}

/** NoticeCard is a card with a heading and an optional body. */
function NoticeCard({ heading, body }: { heading: string; body?: string }) {
	return (
		<CenteredCard>
			<h1 className="text-xl font-semibold">{heading}</h1>
			{body && <p className="text-muted-foreground mt-2 text-sm">{body}</p>}
		</CenteredCard>
	);
}

/** IconBadge is the round icon at the top of a card. */
function IconBadge({ icon, destructive = false }: { icon: React.ReactNode; destructive?: boolean }) {
	return (
		<div className={`${destructive ? "bg-destructive/10" : "bg-primary/10"} mb-5 flex size-12 items-center justify-center rounded-full`}>
			{icon}
		</div>
	);
}

/** CenteredCard centers the page's one card. */
function CenteredCard({ children }: { children: React.ReactNode }) {
	return (
		<div className="mx-auto flex min-h-[60vh] w-full max-w-xl items-center justify-center p-6">
			<div className="bg-card w-full rounded-sm border p-8 shadow-sm" data-testid="relay-auth-card">
				{children}
			</div>
		</div>
	);
}