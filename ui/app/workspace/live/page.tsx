import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { ModelSelector } from "@/components/ui/modelSelector";
import { ProviderSelector } from "@/components/ui/providerSelector";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Textarea } from "@/components/ui/textarea";
import { useLiveSession } from "@/hooks/useLiveSession";
import { groupTranscript, LIVE_MODELS, modelVideoCapability } from "@/lib/live/protocol";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import LiveMedia from "./views/liveMedia";

const liveModelOptions = LIVE_MODELS.map(({ id }) => ({ value: id, label: id }));

export default function LivePlayground() {
	const { t } = useTranslation("live");
	const { state, events, transcript, historyLimited, start, end, requestBackend, setMuted, setCamera } = useLiveSession();
	const [virtualKey, setVirtualKey] = useState("");
	const [model, setModel] = useState<string>(LIVE_MODELS[0].id);
	const [customVideo, setCustomVideo] = useState(false);
	const [voice, setVoice] = useState("marin");
	const [instructions, setInstructions] = useState("");
	const [delegationMode, setDelegationMode] = useState<"responses" | "client">("responses");
	const [backendModel, setBackendModel] = useState("");
	const [clientProvider, setClientProvider] = useState("");
	const [clientModel, setClientModel] = useState("");
	const [webSearch, setWebSearch] = useState(false);
	const knownVideo = modelVideoCapability(model.trim());
	const video = knownVideo ?? customVideo;
	const busy = state.status === "connecting" || state.status === "connected" || state.status === "closing";
	const clientMode = delegationMode === "client";
	const backendReady = clientMode ? !!clientProvider && !!clientModel.trim() : !!backendModel.trim();
	const canStart = !busy && !!model.trim() && !!voice.trim() && (!clientMode || backendReady);
	const turns = useMemo(() => groupTranscript(transcript), [transcript]);

	return (
		<div className="mx-auto w-full max-w-7xl space-y-4 p-4 md:p-6">
			<div className="flex flex-wrap items-center justify-between gap-3">
				<div className="space-y-1">
					<h1 className="text-xl font-semibold">{t("title")}</h1>
					<p className="text-muted-foreground text-sm">{t("description")}</p>
				</div>
				<Badge
					variant={state.status === "connected" ? "success" : state.status === "failed" ? "destructive" : busy ? "warning" : "secondary"}
				>
					{t(`status.${state.status}` as const)}
				</Badge>
			</div>
			{state.issue && (
				<div role="alert" className="border-destructive/50 bg-destructive/5 space-y-1 rounded-sm border p-3 text-sm">
					<p className="font-medium">{t(`issue.${state.issue.code}` as const)}</p>
					{state.issue.detail && <pre className="max-h-40 overflow-auto text-xs break-all whitespace-pre-wrap">{state.issue.detail}</pre>}
				</div>
			)}
			<div className="grid gap-4 lg:grid-cols-2">
				<LiveMedia state={state} setMuted={setMuted} setCamera={setCamera} />
				<Card>
					<CardHeader>
						<CardTitle>{t("settings")}</CardTitle>
					</CardHeader>
					<CardContent>
						<form
							className="space-y-4"
							onSubmit={(event) => {
								event.preventDefault();
								if (canStart)
									start({
										virtualKey: virtualKey.trim(),
										model: model.trim(),
										video,
										voice: voice.trim(),
										instructions,
										backendModel: clientMode ? "" : backendModel,
										webSearch: !clientMode && webSearch,
										clientBackend: clientMode ? { provider: clientProvider, model: clientModel.trim() } : undefined,
									});
							}}
						>
							<div className="space-y-2">
								<Label htmlFor="live-key">{t("virtualKey")}</Label>
								<Input
									id="live-key"
									type="password"
									autoComplete="off"
									placeholder="sk-bf-..."
									value={virtualKey}
									onChange={(event) => setVirtualKey(event.target.value)}
									disabled={busy}
								/>
								<p className="text-muted-foreground text-xs">{t("keyHint")}</p>
							</div>
							<div className="space-y-2">
								<Label htmlFor="live-model">{t("model")}</Label>
								<ModelSelector
									provider="openai"
									inputId="live-model"
									value={model}
									onChange={(next) => {
										setModel(next);
										setCustomVideo(false);
									}}
									disabled={busy}
									extraOptions={liveModelOptions}
									disableDeprecated={false}
									openWithEmptySearch
									allowCustomModel
								/>
								{knownVideo === undefined && (
									<div className="flex items-center gap-2">
										<input
											id="live-custom-video"
											type="checkbox"
											checked={customVideo}
											onChange={(event) => setCustomVideo(event.target.checked)}
											disabled={busy}
										/>
										<Label htmlFor="live-custom-video">{t("enableVideo")}</Label>
									</div>
								)}
								<p className="text-muted-foreground text-xs">{t(video ? "videoModel" : "voiceModel")}</p>
							</div>
							<div className="space-y-2">
								<Label htmlFor="live-voice">{t("voice")}</Label>
								<Input id="live-voice" value={voice} onChange={(event) => setVoice(event.target.value)} disabled={busy} required />
							</div>
							<div className="space-y-2">
								<Label htmlFor="live-instructions">{t("instructions")}</Label>
								<Textarea
									id="live-instructions"
									value={instructions}
									onChange={(event) => setInstructions(event.target.value)}
									placeholder={t("instructionsHint")}
									disabled={busy}
									rows={3}
								/>
							</div>
							<details className="space-y-3 rounded-sm border p-3">
								<summary className="cursor-pointer text-sm font-medium">{t("delegation")}</summary>
								<div className="space-y-2">
									<Label htmlFor="live-delegation-mode">{t("delegationMode")}</Label>
									<Select
										value={delegationMode}
										onValueChange={(value) => setDelegationMode(value === "client" ? "client" : "responses")}
										disabled={busy}
									>
										<SelectTrigger id="live-delegation-mode" data-testid="live-delegation-mode">
											<SelectValue />
										</SelectTrigger>
										<SelectContent>
											<SelectItem value="responses">{t("responsesMode")}</SelectItem>
											<SelectItem value="client">{t("clientMode")}</SelectItem>
										</SelectContent>
									</Select>
								</div>
								{clientMode ? (
									<>
										<div className="space-y-2">
											<Label htmlFor="live-client-provider">{t("clientProvider")}</Label>
											<ProviderSelector
												source="configured"
												inputId="live-client-provider"
												data-testid="live-client-provider"
												value={clientProvider}
												onChange={(provider: string) => {
													setClientProvider(provider);
													setClientModel("");
												}}
												disabled={busy}
											/>
										</div>
										<div className="space-y-2">
											<Label htmlFor="live-client-model">{t("clientModel")}</Label>
											<ModelSelector
												key={clientProvider}
												provider={clientProvider}
												inputId="live-client-model"
												data-testid="live-client-model"
												value={clientModel}
												onChange={setClientModel}
												disabled={busy || !clientProvider}
												disableDeprecated={false}
												allowCustomModel={false}
												openWithEmptySearch
											/>
										</div>
										<p className="text-muted-foreground text-xs">{t("clientDelegationHint")}</p>
									</>
								) : (
									<>
										<div className="space-y-2">
											<Label htmlFor="live-backend">{t("backendModel")}</Label>
											<ModelSelector
												provider="openai"
												inputId="live-backend"
												value={backendModel}
												onChange={setBackendModel}
												disabled={busy}
												allowCustomModel
												placeholder={t("noBackend")}
											/>
											{backendModel && (
												<Button
													type="button"
													variant="ghost"
													size="sm"
													disabled={busy}
													onClick={() => {
														setBackendModel("");
														setWebSearch(false);
													}}
												>
													{t("clearBackend")}
												</Button>
											)}
										</div>
										<div className="flex items-center gap-2">
											<input
												id="live-search"
												type="checkbox"
												checked={webSearch}
												onChange={(event) => setWebSearch(event.target.checked)}
												disabled={busy || !backendModel}
											/>
											<Label htmlFor="live-search">{t("webSearch")}</Label>
										</div>
										<p className="text-muted-foreground text-xs">{t("delegationHint")}</p>
									</>
								)}
							</details>
							<p className="text-muted-foreground text-xs">{t("billingHint")}</p>
							<div className="flex flex-wrap gap-2">
								<Button type="submit" disabled={!canStart}>
									{t("start")}
								</Button>
								<Button type="button" variant="destructive" disabled={!busy || state.status === "closing"} onClick={end}>
									{t(state.status === "connecting" ? "cancel" : "end")}
								</Button>
								<Button
									type="button"
									variant="outline"
									disabled={state.status !== "connected" || !backendReady || state.backendBusy}
									onClick={requestBackend}
									data-testid="live-request-backend"
									title={t(clientMode ? "requestClientBackendHint" : "requestBackendHint")}
								>
									{t(state.backendBusy ? "backendBusy" : clientMode ? "requestClientBackend" : "requestBackend")}
								</Button>
							</div>
							{state.id && (
								<p className="text-muted-foreground text-xs break-all">
									{t("sessionId")}: {state.id}
								</p>
							)}
						</form>
					</CardContent>
				</Card>
			</div>
			<div className="grid gap-4 lg:grid-cols-2">
				<Card>
					<CardHeader>
						<CardTitle>{t("transcript")}</CardTitle>
					</CardHeader>
					<CardContent>
						<div aria-live="polite" className="max-h-80 space-y-3 overflow-y-auto">
							{turns.length === 0 && <p className="text-muted-foreground text-sm">{t("noTranscript")}</p>}
							{turns.map((turn, index) => (
								<div key={index} className="space-y-1 rounded-sm border p-3">
									<div className="text-muted-foreground flex items-center justify-between gap-2 text-xs">
										<span className="font-medium">{t(turn.role)}</span>
										<span className="tabular-nums">{(turn.startMs / 1000).toFixed(1)}s</span>
									</div>
									<p className="text-sm break-words whitespace-pre-wrap">{turn.text}</p>
								</div>
							))}
						</div>
					</CardContent>
				</Card>
				<Card>
					<CardHeader>
						<CardTitle>{t("usage")}</CardTitle>
					</CardHeader>
					<CardContent className="space-y-3">
						<Badge variant={state.finalized ? "success" : "secondary"}>{t(state.finalized ? "finalUsage" : "unconfirmedUsage")}</Badge>
						{state.usage === undefined ? (
							<p className="text-muted-foreground text-sm">{t("noUsage")}</p>
						) : (
							<pre className="bg-muted max-h-60 overflow-auto rounded-sm p-3 text-xs break-all whitespace-pre-wrap">
								{JSON.stringify(state.usage, null, 2)}
							</pre>
						)}
					</CardContent>
				</Card>
			</div>
			<Card>
				<CardHeader>
					<CardTitle>{t("events")}</CardTitle>
				</CardHeader>
				<CardContent className="space-y-2">
					{historyLimited && <p className="text-muted-foreground text-xs">{t("historyLimited")}</p>}
					{events.length === 0 && <p className="text-muted-foreground text-sm">{t("noEvents")}</p>}
					<div className="max-h-96 space-y-1 overflow-auto">
						{[...events].reverse().map((event) => (
							<details key={event.id} className="rounded-sm border p-2">
								<summary className="cursor-pointer font-mono text-xs break-all">
									<Badge variant="outline" className="mr-2">
										{t(event.direction)}
									</Badge>
									{event.type}
								</summary>
								<pre className="mt-2 max-h-80 overflow-auto text-xs break-all whitespace-pre-wrap">{event.raw}</pre>
							</details>
						))}
					</div>
				</CardContent>
			</Card>
		</div>
	);
}