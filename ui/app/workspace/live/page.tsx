import { VirtualKeySelector } from "@/components/entitySelectors/virtualKeySelector";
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
import { useLiveVoices } from "@/hooks/useLiveVoices";
import { liveVoiceProvider } from "@/lib/live/voices";
import {
	historyInput,
	historySettings,
	loadLiveHistory,
	saveLiveHistory,
	type HistorySettings,
	type LiveHistoryRecord,
} from "@/lib/live/history";
import { groupTranscript, LIVE_MODELS, modelVideoCapability, type LiveConfig, type LiveHistoryMessage } from "@/lib/live/protocol";
import { useGetVirtualKeyQuery } from "@/lib/store";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import LiveHistory, { type HistorySelection } from "./views/liveHistory";
import LiveMedia from "./views/liveMedia";
import LiveVoiceSettings, { DEFAULT_VOICE_SETTINGS, voiceSettingsFromHistory, voiceConfig } from "./views/liveVoiceSettings";

const liveModelOptions = LIVE_MODELS.map(({ id }) => ({ value: id, label: id }));

export default function LivePlayground() {
	const { t } = useTranslation("live");
	const { state, events, transcript, historyLimited, start, end, requestBackend, appendInstructions, setMuted, setCamera } =
		useLiveSession();
	const [manualKey, setManualKey] = useState("");
	const [selectedKeyId, setSelectedKeyId] = useState("");
	const [manualEntry, setManualEntry] = useState(false);
	const canViewKeys = useRbac(RbacResource.VirtualKeys, RbacOperation.View);
	const selectKey = canViewKeys && !manualEntry;
	// Reuse governance's authorized by-ID lookup. Only the name/ID is shown in the picker;
	// the resolved value is used for inference, never written to local history.
	// 复用治理模块的鉴权与详情查询：下拉仅显示名称和 ID，实际密钥仅用于推理，不保存到历史。
	const keyQuery = useGetVirtualKeyQuery(selectedKeyId, { skip: !selectKey || !selectedKeyId, refetchOnMountOrArgChange: true });
	const selectedKey = keyQuery.currentData?.virtual_key;
	const keyReady =
		!selectKey ||
		!selectedKeyId ||
		(!keyQuery.isFetching && !!selectedKey?.is_active && !!selectedKey.value && !selectedKey.value.includes("*"));
	const virtualKey = selectKey ? (selectedKey?.value ?? "") : manualKey;
	const [model, setModel] = useState<string>(LIVE_MODELS[0].id);
	const [customVideo, setCustomVideo] = useState(false);
	const [voiceSettings, setVoiceSettings] = useState(DEFAULT_VOICE_SETTINGS);
	const [runtimeInstruction, setRuntimeInstruction] = useState("");
	const [instructions, setInstructions] = useState("");
	const [delegationMode, setDelegationMode] = useState<"responses" | "client">("responses");
	const [backendModel, setBackendModel] = useState("");
	const [clientProvider, setClientProvider] = useState("");
	const [clientModel, setClientModel] = useState("");
	const [webSearch, setWebSearch] = useState(false);
	const [store, setStore] = useState(false);
	const [records, setRecords] = useState(loadLiveHistory);
	const [selection, setSelection] = useState<HistorySelection>();
	const [historyError, setHistoryError] = useState(false);
	// Snapshot the started call, not whatever settings the user edits after ending it.
	// 保存实际启动时的配置，而不是结束通话后用户可能修改过的界面配置。
	const [activeHistory, setActiveHistory] = useState<{ settings: HistorySettings; previous: LiveHistoryMessage[] }>();
	const fork = selection?.mode === "fork";
	const knownVideo = modelVideoCapability(model.trim());
	const video = knownVideo ?? customVideo;
	const busy = state.status === "connecting" || state.status === "connected" || state.status === "closing";
	const settingsLocked = busy || fork;
	const clientMode = delegationMode === "client";
	const backendReady = clientMode ? !!clientProvider && !!clientModel.trim() : !!backendModel.trim();
	const audioConfig = voiceConfig(voiceSettings);
	const voiceProvider = liveVoiceProvider(model.trim());
	const voiceLibrary = useLiveVoices(voiceProvider, virtualKey.trim(), keyReady);
	const selectedVoiceId = typeof audioConfig.voice === "object" ? audioConfig.voice.id : undefined;
	const selectedVoice = voiceLibrary.voices.find((voice) => voice.id === selectedVoiceId);
	const gainReady =
		audioConfig.gainDb === undefined || (Number.isFinite(audioConfig.gainDb) && audioConfig.gainDb >= -12 && audioConfig.gainDb <= 12);
	// A selected saved voice belongs to the credential/provider that created its directory.
	// 中文：更换密钥或供应商后，不自动使用旧目录中的音色。
	const voiceReady = !voiceSettings.savedScope || voiceSettings.savedScope === voiceLibrary.scope || fork;
	useEffect(() => {
		if (!voiceReady) setVoiceSettings((current) => ({ ...current, voiceInput: "", voiceDescription: "", savedScope: undefined }));
	}, [voiceReady]);
	const canStart = !busy && keyReady && !!model.trim() && gainReady && voiceReady && (!clientMode || backendReady);
	const turns = useMemo(() => groupTranscript(transcript), [transcript]);
	const canSave =
		!!state.id && !!activeHistory && (transcript.length > 0 || activeHistory.previous.length > 0 || (state.finalized && state.stored));

	const updateRecords = (next: LiveHistoryRecord[]) => {
		try {
			setRecords(saveLiveHistory(next));
			setHistoryError(false);
		} catch {
			setHistoryError(true);
		}
	};
	const saveCurrent = () => {
		if (!canSave || !activeHistory || busy) return;
		const record: LiveHistoryRecord = {
			id: state.id,
			savedAt: Date.now(),
			settings: activeHistory.settings,
			forkable: state.finalized && state.stored,
			input: historyInput(activeHistory.previous, transcript),
		};
		updateRecords([record, ...records.filter((entry) => entry.id !== record.id)]);
	};
	const selectHistory = (next?: HistorySelection) => {
		setSelection(next);
		if (next?.mode !== "fork") return;
		const source = next.record.settings;
		setModel(source.model);
		setCustomVideo(source.video);
		setVoiceSettings(voiceSettingsFromHistory(source, voiceLibrary.builtIn));
		setInstructions("");
		setDelegationMode(source.clientBackend ? "client" : "responses");
		setBackendModel(source.backendModel);
		setWebSearch(source.webSearch);
		setClientProvider(source.clientBackend?.provider ?? "");
		setClientModel(source.clientBackend?.model ?? "");
	};
	const startConversation = () => {
		if (!canStart) return;
		const config: LiveConfig = {
			virtualKey: virtualKey.trim(),
			apiKeyID: selectedVoice?.key_id,
			model: model.trim(),
			video,
			...audioConfig,
			instructions,
			backendModel: clientMode ? "" : backendModel,
			webSearch: !clientMode && webSearch,
			clientBackend: clientMode ? { provider: clientProvider, model: clientModel.trim() } : undefined,
			store,
			// Text is also available to Client Delegation; the native fork request
			// itself omits input and inherits its history directly from OpenAI.
			// 客户端委托可使用本地文本；原生 Fork 请求不发送 input，由 OpenAI 继承。
			input: selection?.record.input,
			forkSessionId: selection?.mode === "fork" ? selection.record.id : undefined,
		};
		setRuntimeInstruction("");
		setActiveHistory({ settings: historySettings(config), previous: selection?.record.input ?? [] });
		start(config);
	};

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
								startConversation();
							}}
						>
							<div className="space-y-2">
								<Label htmlFor="live-key">{t("virtualKey")}</Label>
								{selectKey ? (
									<>
										<VirtualKeySelector
											id="live-key"
											data-testid="live-key-selector"
											value={selectedKeyId}
											onChange={setSelectedKeyId}
											disabled={busy}
											placeholder={t("keyByName")}
										/>
										{selectedKeyId && !keyReady && !keyQuery.isFetching && (
											<p role="alert" className="text-destructive text-xs">
												{t("keyUnavailable")}
											</p>
										)}
										{selectedKeyId && (
											<Button type="button" variant="ghost" size="sm" disabled={busy} onClick={() => setSelectedKeyId("")}>
												{t("keyClear")}
											</Button>
										)}
									</>
								) : (
									<Input
										id="live-key"
										type="password"
										autoComplete="off"
										placeholder="sk-bf-..."
										value={manualKey}
										onChange={(event) => setManualKey(event.target.value)}
										disabled={busy}
									/>
								)}
								{canViewKeys && (
									<Button
										type="button"
										variant="ghost"
										size="sm"
										disabled={busy}
										onClick={() => {
											setManualEntry(!manualEntry);
											setManualKey("");
											setSelectedKeyId("");
										}}
										data-testid="live-key-mode"
									>
										{t(selectKey ? "keyManual" : "keyByName")}
									</Button>
								)}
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
									disabled={settingsLocked}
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
											disabled={settingsLocked}
										/>
										<Label htmlFor="live-custom-video">{t("enableVideo")}</Label>
									</div>
								)}
								<p className="text-muted-foreground text-xs">{t(video ? "videoModel" : "voiceModel")}</p>
							</div>
							<LiveVoiceSettings
								value={voiceSettings}
								onChange={setVoiceSettings}
								disabled={settingsLocked}
								virtualKey={virtualKey.trim()}
								provider={voiceProvider}
								library={voiceLibrary}
							/>
							<div className="space-y-2">
								<Label htmlFor="live-instructions">{t("instructions")}</Label>
								<Textarea
									id="live-instructions"
									value={instructions}
									onChange={(event) => setInstructions(event.target.value)}
									placeholder={t(fork ? "forkInherited" : "instructionsHint")}
									disabled={settingsLocked}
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
										disabled={settingsLocked}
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
												disabled={settingsLocked}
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
												disabled={settingsLocked || !clientProvider}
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
												disabled={settingsLocked}
												allowCustomModel
												placeholder={t("noBackend")}
											/>
											{backendModel && (
												<Button
													type="button"
													variant="ghost"
													size="sm"
													disabled={settingsLocked}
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
												disabled={settingsLocked || !backendModel}
											/>
											<Label htmlFor="live-search">{t("webSearch")}</Label>
										</div>
										<p className="text-muted-foreground text-xs">{t("delegationHint")}</p>
									</>
								)}
							</details>
							<div className="space-y-1">
								<div className="flex items-center gap-2">
									<input
										id="live-store"
										type="checkbox"
										checked={store}
										onChange={(event) => setStore(event.target.checked)}
										disabled={busy}
									/>
									<Label htmlFor="live-store">{t("storeSession")}</Label>
								</div>
								<p className="text-muted-foreground text-xs">{t("storeSessionHint")}</p>
							</div>
							{selection && (
								<p className="text-muted-foreground text-xs break-all">
									{t(selection.mode === "fork" ? "selectedFork" : "selectedText", { id: selection.record.id })}
								</p>
							)}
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
							{state.status === "connected" && (
								<div className="space-y-2">
									<Label htmlFor="live-runtime-instruction">{t("runtimeInstruction")}</Label>
									<Textarea
										id="live-runtime-instruction"
										value={runtimeInstruction}
										onChange={(event) => setRuntimeInstruction(event.target.value)}
										placeholder={t("runtimeInstructionHint")}
										rows={2}
									/>
									<Button
										type="button"
										variant="outline"
										disabled={!runtimeInstruction.trim()}
										onClick={() => {
											if (appendInstructions(runtimeInstruction)) setRuntimeInstruction("");
										}}
										data-testid="live-append-instructions"
									>
										{t("sendInstruction")}
									</Button>
								</div>
							)}
							{state.id && (
								<p className="text-muted-foreground text-xs break-all">
									{t("sessionId")}: {state.id}
								</p>
							)}
						</form>
					</CardContent>
				</Card>
			</div>
			<LiveHistory
				records={records}
				selection={selection}
				busy={busy}
				canSave={canSave}
				error={historyError}
				onSave={saveCurrent}
				onSelect={selectHistory}
				onRemove={(id) => {
					updateRecords(records.filter((record) => record.id !== id));
					if (selection?.record.id === id) setSelection(undefined);
				}}
			/>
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