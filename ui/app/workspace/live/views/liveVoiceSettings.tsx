import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Textarea } from "@/components/ui/textarea";
import type { HistorySettings } from "@/lib/live/history";
import { SPEECH_EAGERNESS, type LiveConfig, type SpeechEagerness } from "@/lib/live/protocol";
import { useTranslation } from "react-i18next";
import type { SavedVoice, VoiceDirectory } from "@/lib/live/voices";
import LiveVoiceLibrary from "./liveVoiceLibrary";

const CUSTOM_VOICE = "__custom__";
const OTHER_VOICE = "__other__";

export const DEFAULT_VOICE_SETTINGS = {
	voice: "marin",
	voiceInput: "",
	voiceDescription: "",
	savedScope: undefined as number | undefined,
	speechEagerness: "medium" as SpeechEagerness,
	pace: "",
	gain: "",
};

type VoiceSettings = typeof DEFAULT_VOICE_SETTINGS;

// Keep form-only choices and empty strings out of the provider's request.
// 界面专用选择项及空输入不应变成上游 API 参数。
export function voiceConfig(
	settings: VoiceSettings,
): Pick<LiveConfig, "voice" | "speechEagerness" | "voiceDescription" | "pace" | "gainDb"> {
	const name = settings.voiceInput.trim();
	return {
		voice: settings.voice === CUSTOM_VOICE ? (name ? { id: name } : "") : settings.voice === OTHER_VOICE ? name : settings.voice,
		speechEagerness: settings.speechEagerness,
		voiceDescription: settings.voice === CUSTOM_VOICE && name ? settings.voiceDescription : undefined,
		pace: settings.pace,
		gainDb: settings.gain.trim() ? Number(settings.gain) : undefined,
	};
}

// A native fork inherits settings on OpenAI's side. Display the saved public
// settings without restoring private prompt text from browser storage.
// 原生 Fork 由 OpenAI 继承配置；仅显示已保存的公开设置，不从浏览器恢复私有提示词。
export function voiceSettingsFromHistory(source: HistorySettings, builtIn: readonly string[]): VoiceSettings {
	const { voice } = source;
	const named = typeof voice === "string" && builtIn.includes(voice);
	return {
		...DEFAULT_VOICE_SETTINGS,
		voice: typeof voice === "object" ? CUSTOM_VOICE : named ? voice : voice ? OTHER_VOICE : "marin",
		voiceInput: typeof voice === "object" ? voice.id : named ? "" : voice,
		speechEagerness: source.speechEagerness ?? "medium",
		gain: source.gainDb?.toString() ?? "",
	};
}

export default function LiveVoiceSettings({
	value,
	onChange,
	disabled,
	virtualKey,
	provider,
	library,
}: {
	value: VoiceSettings;
	onChange: (settings: VoiceSettings) => void;
	disabled: boolean;
	virtualKey: string;
	provider: string;
	library: {
		scope?: number;
		builtIn: string[];
		voices: SavedVoice[];
		writable: boolean;
		error: string;
		update: (directory: VoiceDirectory) => void;
		refresh: () => Promise<VoiceDirectory>;
	};
}) {
	const { t } = useTranslation("live");
	const custom = value.voice === CUSTOM_VOICE;
	const change = (next: Partial<VoiceSettings>) => onChange({ ...value, ...next });
	const savedVoice = custom ? library.voices.find((voice) => voice.id === value.voiceInput) : undefined;
	const choose = (voice: SavedVoice) =>
		change({ voice: CUSTOM_VOICE, voiceInput: voice.id, voiceDescription: voice.prompt ?? "", savedScope: library.scope });
	return (
		<>
			<div className="space-y-2">
				<Label htmlFor="live-voice">{t("voice")}</Label>
				<Select
					value={value.voice}
					onValueChange={(voice) => change({ voice, voiceInput: "", voiceDescription: "", savedScope: undefined })}
					disabled={disabled}
				>
					<SelectTrigger id="live-voice" data-testid="live-voice">
						<SelectValue />
					</SelectTrigger>
					<SelectContent>
						{(library.builtIn.includes(value.voice) || value.voice === CUSTOM_VOICE || value.voice === OTHER_VOICE
							? library.builtIn
							: [...library.builtIn, value.voice]
						).map((voice) => (
							<SelectItem key={voice} value={voice}>
								{voice}
							</SelectItem>
						))}
						<SelectItem value={CUSTOM_VOICE}>{t("customVoiceId")}</SelectItem>
						<SelectItem value={OTHER_VOICE}>{t("otherVoiceName")}</SelectItem>
					</SelectContent>
				</Select>
				{library.error && (
					<p role="alert" className="text-destructive text-xs break-all">
						{library.error}
					</p>
				)}
				{(custom || value.voice === OTHER_VOICE) && (
					<div className="space-y-2">
						{custom && (
							<>
								<Label htmlFor="live-saved-voice">{t("savedVoice")}</Label>
								<Select
									value={savedVoice?.id ?? "__manual__"}
									disabled={disabled}
									onValueChange={(id) => {
										const voice = library.voices.find((entry) => entry.id === id);
										if (voice) choose(voice);
										else change({ voiceInput: "", voiceDescription: "", savedScope: undefined });
									}}
								>
									<SelectTrigger id="live-saved-voice" data-testid="live-saved-voice">
										<SelectValue />
									</SelectTrigger>
									<SelectContent>
										<SelectItem value="__manual__">{t("customVoiceId")}</SelectItem>
										{library.voices.map((voice) => (
											<SelectItem key={voice.id} value={voice.id}>
												{voice.name}
											</SelectItem>
										))}
									</SelectContent>
								</Select>
								<LiveVoiceLibrary
									key={library.scope ?? provider}
									virtualKey={virtualKey}
									provider={provider}
									voices={library.voices}
									disabled={disabled || !library.scope || !library.writable}
									onUpdate={(directory) => {
										library.update(directory);
										if (savedVoice && !directory.custom.some((voice) => voice.id === savedVoice.id))
											change({ voiceInput: "", voiceDescription: "", savedScope: undefined });
									}}
									onRemove={(id) => {
										library.update({
											built_in: library.builtIn,
											custom: library.voices.filter((voice) => voice.id !== id),
											writable: library.writable,
										});
										if (value.voiceInput === id) change({ voiceInput: "", voiceDescription: "", savedScope: undefined });
									}}
									onRefresh={library.refresh}
									onSelect={choose}
								/>
								{library.scope && !library.writable && (
									<p role="alert" className="text-destructive text-xs">
										{t("voiceStorageError")}
									</p>
								)}
							</>
						)}
						<Label htmlFor="live-voice-input">{t(custom ? "customVoiceId" : "otherVoiceName")}</Label>
						<Input
							id="live-voice-input"
							value={value.voiceInput}
							placeholder={t("blankVoiceDefault")}
							onChange={(event) => change({ voiceInput: event.target.value, savedScope: undefined })}
							disabled={disabled || !!savedVoice}
							maxLength={custom ? 128 : undefined}
						/>
					</div>
				)}
				{custom && (
					<div className="space-y-2">
						<Label htmlFor="live-voice-description">{t("customVoiceDescription")}</Label>
						<Textarea
							id="live-voice-description"
							value={value.voiceDescription}
							placeholder={t("customVoiceDescriptionHint")}
							onChange={(event) => change({ voiceDescription: event.target.value })}
							disabled={disabled || !value.voiceInput.trim()}
							rows={3}
						/>
					</div>
				)}
			</div>
			<div className="space-y-2">
				<Label htmlFor="live-eagerness">{t("replyEagerness")}</Label>
				<Select
					value={value.speechEagerness}
					onValueChange={(speechEagerness) => change({ speechEagerness: speechEagerness as SpeechEagerness })}
					disabled={disabled}
				>
					<SelectTrigger id="live-eagerness" data-testid="live-eagerness">
						<SelectValue />
					</SelectTrigger>
					<SelectContent>
						{SPEECH_EAGERNESS.map((level) => (
							<SelectItem key={level} value={level}>
								{t(`eagerness.${level}`)}
							</SelectItem>
						))}
					</SelectContent>
				</Select>
			</div>
			<div className="space-y-2">
				<Label htmlFor="live-pace">{t("pace")}</Label>
				<Input
					id="live-pace"
					value={value.pace}
					placeholder={t("paceHint")}
					onChange={(event) => change({ pace: event.target.value })}
					disabled={disabled}
				/>
			</div>
			<div className="space-y-2">
				<Label htmlFor="live-gain">{t("gain")}</Label>
				<Input
					id="live-gain"
					type="number"
					min={-12}
					max={12}
					step="any"
					value={value.gain}
					placeholder={t("gainHint")}
					onChange={(event) => change({ gain: event.target.value })}
					disabled={disabled}
				/>
			</div>
		</>
	);
}