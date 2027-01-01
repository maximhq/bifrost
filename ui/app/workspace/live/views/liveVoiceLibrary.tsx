import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogTrigger } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Textarea } from "@/components/ui/textarea";
import { LiveHTTPError } from "@/lib/live/protocol";
import { createVoice, deleteVoice, importVoice, VOICE_CREATION_MODELS, type SavedVoice, type VoiceDirectory } from "@/lib/live/voices";
import { useState } from "react";
import { useTranslation } from "react-i18next";

// Keep original provider/gateway error bodies visible, including during directory retries.
// 中文：保留上游或网关的原始错误正文，包括目录刷新失败的情况。
function formatVoiceError(error: unknown) {
	return error instanceof LiveHTTPError ? `HTTP ${error.status}\n${error.body}` : String(error);
}

export default function LiveVoiceLibrary({
	virtualKey,
	provider,
	voices,
	disabled,
	onUpdate,
	onRemove,
	onRefresh,
	onSelect,
}: {
	virtualKey: string;
	provider: string;
	voices: SavedVoice[];
	disabled: boolean;
	onUpdate: (directory: VoiceDirectory) => void;
	onRemove: (id: string) => void;
	onRefresh: () => Promise<VoiceDirectory>;
	onSelect: (voice: SavedVoice) => void;
}) {
	const { t } = useTranslation("live");
	const { t: tCommon } = useTranslation("common");
	const [open, setOpen] = useState(false);
	const [busy, setBusy] = useState(false);
	const [issue, setIssue] = useState("");
	const [name, setName] = useState("");
	const [prompt, setPrompt] = useState("");
	const [model, setModel] = useState("auto");
	const [script, setScript] = useState("");
	const [importId, setImportId] = useState("");
	const [importName, setImportName] = useState("");
	const [importPrompt, setImportPrompt] = useState("");
	const [pendingDelete, setPendingDelete] = useState<SavedVoice>();
	const [created, setCreated] = useState<Awaited<ReturnType<typeof createVoice>>>();

	const remember = (voice: SavedVoice) => {
		onSelect(voice);
		setOpen(false);
	};
	const run = async (action: () => Promise<void>) => {
		setBusy(true);
		setIssue("");
		try {
			await action();
		} catch (error) {
			setIssue(formatVoiceError(error));
		} finally {
			setBusy(false);
		}
	};
	// A confirmed upstream mutation is independent of the subsequent directory read.
	// 中文：已成功的上游写操作与后续目录读取分开；刷新失败时不重复付费创建。
	const refreshCreated = async (voice: Awaited<ReturnType<typeof createVoice>>, recover = false) => {
		let directory = await onRefresh();
		// Import a confirmed ID only on explicit recovery, after checking whether it was saved.
		// 中文：用户主动恢复时先查目录，确实缺失才导入已创建的 ID，不再调用付费创建接口。
		if (recover && voice.directoryWarning && !directory.custom.some((entry) => entry.id === voice.id)) {
			directory = await importVoice(virtualKey, provider, { id: voice.id, name: voice.name, prompt: voice.prompt });
		}
		onUpdate(directory);
		const saved = directory.custom.find((entry) => entry.id === voice.id);
		if (!saved) throw new Error(`${t("voiceStorageError")} ${voice.id}`);
		setCreated(undefined);
		remember(saved);
	};
	const create = () =>
		run(async () => {
			const voice = await createVoice(virtualKey, provider, {
				name: name.trim(),
				prompt: prompt.trim(),
				...(model !== "auto" ? { model } : {}),
				...(script.trim() ? { script_hint: script.trim() } : {}),
			});
			const confirmed = { ...voice, prompt: voice.prompt ?? prompt.trim() };
			setCreated(confirmed);
			setName("");
			setPrompt("");
			setScript("");
			try {
				await refreshCreated(confirmed);
			} catch (error) {
				throw new Error(`${voice.id}: ${formatVoiceError(error)}`);
			}
		});
	const remove = (voice: SavedVoice) =>
		run(async () => {
			const warning = await deleteVoice(virtualKey, provider, voice);
			onRemove(voice.id);
			setPendingDelete(undefined);
			try {
				onUpdate(await onRefresh());
			} catch (error) {
				if (warning) throw new Error(`${warning}\n${formatVoiceError(error)}`);
				throw error;
			}
			if (warning) setIssue(warning);
		});

	return (
		<Dialog
			open={open}
			onOpenChange={(next) => {
				if (!busy) {
					setOpen(next);
					if (!next) setPendingDelete(undefined);
					else
						void run(async () => {
							onUpdate(await onRefresh());
						});
				}
			}}
		>
			<DialogTrigger asChild>
				<Button type="button" variant="outline" size="sm" disabled={disabled} data-testid="live-voice-library">
					{t("manageVoices")}
				</Button>
			</DialogTrigger>
			<DialogContent
				showCloseButton={!busy}
				className="max-h-[85dvh] overflow-y-auto"
				onEscapeKeyDown={(event) => {
					if (busy) event.preventDefault();
				}}
			>
				<DialogHeader>
					<DialogTitle>{t("manageVoices")}</DialogTitle>
					<DialogDescription>{t("voiceLibraryHint")}</DialogDescription>
				</DialogHeader>
				{created && (
					<div className="space-y-2">
						<p className="text-sm break-all">{created.id}</p>
						{created.directoryWarning && (
							<pre className="text-destructive max-h-40 overflow-auto text-xs break-all whitespace-pre-wrap">
								{created.directoryWarning}
							</pre>
						)}
						<Button
							type="button"
							variant="outline"
							size="sm"
							disabled={busy}
							data-testid="live-voice-recover"
							onClick={() => void run(() => refreshCreated(created, true))}
						>
							{created.directoryWarning ? t("importVoice") : tCommon("retry")}
						</Button>
					</div>
				)}
				{issue && (
					<pre role="alert" className="text-destructive max-h-40 overflow-auto text-xs break-all whitespace-pre-wrap">
						{issue}
					</pre>
				)}
				<div className="space-y-2">
					{voices.length === 0 && <p className="text-muted-foreground text-sm">{t("noSavedVoices")}</p>}
					{voices.map((voice) => (
						<div key={voice.id} className="space-y-1 rounded-sm border p-2">
							<p className="text-sm font-medium break-all">{voice.name}</p>
							<p className="text-muted-foreground text-xs break-all">{voice.id}</p>
							{voice.prompt && <p className="text-muted-foreground line-clamp-3 text-xs whitespace-pre-wrap">{voice.prompt}</p>}
							<div className="flex flex-wrap gap-2">
								<Button
									type="button"
									size="sm"
									variant="outline"
									disabled={busy}
									onClick={() => {
										onSelect(voice);
										setOpen(false);
									}}
								>
									{t("useSavedVoice")}
								</Button>
								<Button
									type="button"
									size="sm"
									variant="outline"
									disabled={busy}
									data-testid="live-voice-delete"
									onClick={() => setPendingDelete(voice)}
								>
									{t("deleteVoice")}
								</Button>
							</div>
							{pendingDelete?.id === voice.id && (
								<div className="space-y-2">
									<p className="text-destructive text-sm">{t("deleteVoiceConfirm", { name: voice.name })}</p>
									<div className="flex gap-2">
										<Button
											type="button"
											size="sm"
											variant="destructive"
											disabled={busy}
											onClick={() => void remove(voice)}
											data-testid="live-voice-delete-confirm"
										>
											{t("deleteVoice")}
										</Button>
										<Button type="button" size="sm" variant="ghost" disabled={busy} onClick={() => setPendingDelete(undefined)}>
											{t("cancel")}
										</Button>
									</div>
								</div>
							)}
						</div>
					))}
				</div>
				<details className="space-y-2 rounded-sm border p-3">
					<summary className="cursor-pointer text-sm font-medium">{t("createVoice")}</summary>
					<Label htmlFor="voice-create-name">{t("voiceName")}</Label>
					<Input id="voice-create-name" value={name} maxLength={256} onChange={(event) => setName(event.target.value)} disabled={busy} />
					<Label htmlFor="voice-create-prompt">{t("voiceDesignPrompt")}</Label>
					<Textarea
						id="voice-create-prompt"
						value={prompt}
						rows={4}
						maxLength={2000}
						onChange={(event) => setPrompt(event.target.value)}
						placeholder={t("voiceDesignHint")}
						disabled={busy}
					/>
					<Label htmlFor="voice-create-model">{t("voiceCreationModel")}</Label>
					<Select value={model} onValueChange={setModel} disabled={busy}>
						<SelectTrigger id="voice-create-model">
							<SelectValue />
						</SelectTrigger>
						<SelectContent>
							{VOICE_CREATION_MODELS.map((version) => (
								<SelectItem key={version} value={version}>
									{version}
								</SelectItem>
							))}
						</SelectContent>
					</Select>
					<Label htmlFor="voice-create-script">{t("voiceScriptHint")}</Label>
					<Textarea
						id="voice-create-script"
						value={script}
						maxLength={2000}
						rows={2}
						onChange={(event) => setScript(event.target.value)}
						placeholder={t("voiceScriptPlaceholder")}
						disabled={busy}
					/>
					<Button
						type="button"
						disabled={busy || !!created || !name.trim() || !prompt.trim()}
						onClick={() => void create()}
						data-testid="live-voice-create"
					>
						{t(busy ? "voiceWorking" : "createVoice")}
					</Button>
				</details>
				<details className="space-y-2 rounded-sm border p-3">
					<summary className="cursor-pointer text-sm font-medium">{t("importVoice")}</summary>
					<Label htmlFor="voice-import-id">{t("customVoiceId")}</Label>
					<Input
						id="voice-import-id"
						value={importId}
						maxLength={128}
						onChange={(event) => setImportId(event.target.value)}
						disabled={busy}
					/>
					<Label htmlFor="voice-import-name">{t("voiceName")}</Label>
					<Input
						id="voice-import-name"
						value={importName}
						maxLength={256}
						onChange={(event) => setImportName(event.target.value)}
						disabled={busy}
					/>
					<Label htmlFor="voice-import-prompt">{t("customVoiceDescription")}</Label>
					<Textarea
						id="voice-import-prompt"
						value={importPrompt}
						rows={2}
						onChange={(event) => setImportPrompt(event.target.value)}
						disabled={busy}
						placeholder={t("customVoiceDescriptionHint")}
					/>
					<Button
						type="button"
						disabled={busy || !importId.trim() || !importName.trim()}
						onClick={() =>
							void run(async () => {
								const directory = await importVoice(virtualKey, provider, {
									id: importId.trim(),
									name: importName.trim(),
									prompt: importPrompt.trim() || undefined,
								});
								onUpdate(directory);
								const saved = directory.custom.find((entry) => entry.id === importId.trim());
								if (!saved) throw new Error(t("voiceStorageError"));
								remember(saved);
								setImportId("");
								setImportName("");
								setImportPrompt("");
							})
						}
						data-testid="live-voice-import"
					>
						{t("importVoice")}
					</Button>
				</details>
			</DialogContent>
		</Dialog>
	);
}