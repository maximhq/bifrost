import { Button } from "@/components/ui/button";
import { useCopyToClipboard } from "@/hooks/useCopyToClipboard";
import { IS_ENTERPRISE } from "@/lib/constants/config";
import { cn } from "@/lib/utils";
import { useGetTraceConnectInfoQuery } from "@/lib/store";
import { Link } from "@tanstack/react-router";
import { ChartNoAxesGantt, Copy, KeyRound } from "lucide-react";
import { useTranslation } from "react-i18next";
import { sdkSetup, setupKeyMode } from "../tracingSetup";

/**
 * Shown before the first trace arrives, and from the Traces toolbar afterwards. Pointing an SDK at
 * Bifrost is one URL. What it sends as its API key follows the gateway: nothing when admin auth is
 * not set up, the dashboard username and password when it is, and on enterprise an API key made for
 * tracing. inDialog leaves out the "no traces yet" heading, for a dialog that has its own title.
 */
export function TracingEmptyState({ inDialog = false }: { inDialog?: boolean }) {
	const { t } = useTranslation("observability");
	const { data, isError, refetch } = useGetTraceConnectInfoQuery();
	const { copy } = useCopyToClipboard();
	// The mode, and with it the setup, is known only once connect info loads; until then the
	// loading or error line shows, on enterprise too.
	const mode = setupKeyMode(data, IS_ENTERPRISE);
	const rows = data && mode ? sdkSetup(data.endpoints, mode) : [];
	return (
		<div
			className={cn("flex flex-col items-center justify-center gap-4 text-center", inDialog ? "pt-2" : "h-full p-10")}
			data-testid="tracing-empty-state"
		>
			{!inDialog && <ChartNoAxesGantt className="text-muted-foreground h-8 w-8" />}
			<div className="space-y-1">
				{!inDialog && <h2 className="text-base font-medium">{t("tracing.empty.title")}</h2>}
				{mode ? (
					<p className="text-muted-foreground max-w-xl text-sm" data-testid="tracing-empty-auth-note">
						{mode === "apiKey"
							? t("tracing.empty.descriptionEnterprise")
							: mode === "admin"
								? t("tracing.empty.descriptionAuth")
								: t("tracing.empty.descriptionOpen")}
					</p>
				) : (
					<p className="text-muted-foreground max-w-xl text-sm" data-testid="tracing-empty-connect-info-state">
						{isError ? t("tracing.empty.connectInfoFailed") : t("loading", { ns: "common" })}
					</p>
				)}
			</div>
			{isError && !data && (
				<Button variant="outline" size="sm" data-testid="tracing-empty-retry-button" onClick={() => void refetch()}>
					{t("retry", { ns: "common" })}
				</Button>
			)}
			{IS_ENTERPRISE && (
				<Button asChild variant="outline" size="sm" data-testid="tracing-empty-create-api-key">
					<Link to="/workspace/config/api-keys">
						<KeyRound className="mr-1 h-4 w-4" />
						{t("tracing.empty.createApiKey")}
					</Link>
				</Button>
			)}
			<div className="grid w-full max-w-3xl gap-2 text-left md:grid-cols-2">
				{rows.map((row) => {
					const slug = row.sdk.split(" ")[0].toLowerCase();
					return (
						<div key={row.sdk} className="rounded-md border p-3" data-testid={`tracing-empty-setup-${slug}`}>
							<div className="mb-1 flex items-center justify-between">
								<span className="text-sm font-medium">{row.sdk}</span>
								<Button
									variant="ghost"
									size="icon"
									className="size-7"
									aria-label={t("tracing.empty.copySetup", { sdk: row.sdk })}
									data-testid={`tracing-empty-copy-button-${slug}`}
									onClick={() => copy(row.setup)}
								>
									<Copy className="size-3.5" />
								</Button>
							</div>
							<pre className="text-muted-foreground text-xs break-all whitespace-pre-wrap">{row.setup}</pre>
						</div>
					);
				})}
			</div>
		</div>
	);
}