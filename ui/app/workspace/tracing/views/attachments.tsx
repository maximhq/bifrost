import { useGetTraceUploadUrlQuery } from "@/lib/store";
import { Download, ExternalLink, FileText, Loader2, Pause, Play, SkipBack, SkipForward } from "lucide-react";
import { useCallback, useEffect, useRef, useState } from "react";
import { cn } from "@/lib/utils";
import { useTranslation } from "react-i18next";
import { attachmentTracks, continuesConversation, playerSource, type AudioTrack, type SpanAttachment } from "../traceTree";

/** Shows one attachment where it can be shown (image, audio, video) and offers it as a download. */
function AttachmentCard({ attachment, compact = false }: { attachment: SpanAttachment; compact?: boolean }) {
	const { t } = useTranslation("observability");
	const upload = useGetTraceUploadUrlQuery(attachment.uploadId ?? "", { skip: attachment.kind !== "upload" });
	const src = attachment.kind === "upload" ? upload.data : attachment.src;
	const { media } = attachment;
	const name = attachment.name || t(`tracing.attachments.name.${media}`, { index: attachment.position });
	// A file at an outside URL loads only on a click: loading it on open would tell its host who viewed the trace and when.
	const [outsideShown, setOutsideShown] = useState(false);
	const missing = attachment.kind === "upload" && (upload.isError || (!upload.isFetching && !upload.data?.startsWith("blob:")));

	let preview: React.ReactNode;
	if (attachment.kind === "upload" && upload.isFetching) {
		preview = <Loader2 className="text-muted-foreground size-4 animate-spin" />;
	} else if (missing || !src) {
		preview = <span className="text-muted-foreground px-3 text-center text-xs">{t("tracing.attachments.missing")}</span>;
	} else if (attachment.kind === "url" && !outsideShown && media !== "file") {
		preview = (
			<button
				type="button"
				onClick={() => setOutsideShown(true)}
				className="text-muted-foreground hover:text-foreground px-3 text-center text-xs underline decoration-dotted"
				data-testid={`trace-attachment-load-${attachment.position}`}
			>
				{t("tracing.attachments.loadOutside")}
			</button>
		);
	} else if (media === "image") {
		preview = <img src={src} alt={name} className="max-h-full max-w-full object-contain" />;
	} else if (media === "audio") {
		preview = <audio controls src={src} className="w-full px-2" />;
	} else if (media === "video") {
		preview = <video controls src={src} className="max-h-full max-w-full" />;
	} else {
		preview = <FileText className="text-muted-foreground size-8" />;
	}

	return (
		<div
			className="flex min-w-0 flex-col overflow-hidden rounded-md border"
			data-testid={`trace-attachment-${attachment.uploadId ?? attachment.position}`}
		>
			<div className={cn("bg-muted/40 flex items-center justify-center overflow-hidden", compact ? "h-24" : "h-36")}>{preview}</div>
			<div className="flex items-center gap-2 border-t px-2.5 py-2">
				<div className="min-w-0 flex-1">
					<div className="truncate text-xs font-medium" title={name}>
						{name}
					</div>
					<div className="text-muted-foreground truncate text-[11px]">
						{attachment.contentType || t("tracing.attachments.unknownType")} · {t(`tracing.attachments.kind.${attachment.kind}`)}
					</div>
				</div>
				{src && !missing && (
					<a
						href={src}
						{...(attachment.kind === "url" ? { target: "_blank", rel: "noreferrer" } : { download: name })}
						className="text-muted-foreground hover:text-foreground hover:bg-muted flex size-7 shrink-0 items-center justify-center rounded-md"
						aria-label={attachment.kind === "url" ? t("tracing.attachments.open") : t("tracing.attachments.download")}
						data-testid={`trace-attachment-action-${attachment.uploadId ?? attachment.position}`}
					>
						{attachment.kind === "url" ? <ExternalLink className="size-3.5" /> : <Download className="size-3.5" />}
					</a>
				)}
			</div>
		</div>
	);
}

/** The files a span refers to, as a grid of previews. */
export function AttachmentList({ attachments, compact = false }: { attachments: SpanAttachment[]; compact?: boolean }) {
	const { t } = useTranslation("observability");
	if (attachments.length === 0) return null;
	if (compact) {
		// Under a thread message: small cards, no heading.
		return (
			<div className="mt-1.5 grid max-w-xl grid-cols-2 gap-2 sm:grid-cols-3" data-testid="trace-thread-attachments">
				{attachments.map((attachment) => (
					<AttachmentCard key={attachment.uploadId ?? attachment.src ?? attachment.position} attachment={attachment} compact />
				))}
			</div>
		);
	}
	return (
		<section className="space-y-2" data-testid="trace-span-attachments">
			<h4 className="text-muted-foreground text-xs font-medium tracking-wide uppercase">
				{t("tracing.attachments.heading", { count: attachments.length })}
			</h4>
			<ConversationPlayer tracks={attachmentTracks(attachments)} />
			<div className="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-3">
				{attachments.map((attachment) => (
					<AttachmentCard key={attachment.uploadId ?? attachment.src ?? attachment.position} attachment={attachment} />
				))}
			</div>
		</section>
	);
}
/**
 * The playable URL of one attachment: its data or outside URL, or the uploaded file fetched with auth.
 * failed is set when the upload cannot be fetched, so a player can move on instead of waiting. The
 * current track's own result is read (currentData), never the previous track's.
 */
function useAttachmentSrc(attachment: SpanAttachment | undefined): { src?: string; failed: boolean } {
	const upload = useGetTraceUploadUrlQuery(attachment?.uploadId ?? "", { skip: attachment?.kind !== "upload" });
	if (!attachment) return { failed: false };
	if (attachment.kind !== "upload") return { src: attachment.src, failed: !attachment.src };
	const fetched = upload.currentData;
	if (fetched?.startsWith("blob:")) return { src: fetched, failed: false };
	return { failed: upload.isError || (fetched !== undefined && !upload.isFetching) };
}

/**
 * Plays every audio part of a conversation one after another, as the call sounded: user, assistant,
 * user, and so on. Only the current track is fetched. onTrackChange reports which track is playing,
 * so the view can mark its message; -1 when playback stops.
 */
export function ConversationPlayer({ tracks, onTrackChange }: { tracks: AudioTrack[]; onTrackChange?: (index: number) => void }) {
	const { t } = useTranslation("observability");
	const audio = useRef<HTMLAudioElement>(null);
	const [index, setIndex] = useState(0);
	const [playing, setPlaying] = useState(false);
	const [progress, setProgress] = useState(0);
	const current = tracks[Math.min(index, tracks.length - 1)];
	const { src: fetchedSrc, failed: fetchFailed } = useAttachmentSrc(current?.attachment);
	// Pressing Play is the viewer's consent to load outside tracks; until then they get no source.
	const [consented, setConsented] = useState(false);
	const src = playerSource(current, fetchedSrc, consented);
	// The track and source the audio element could not load or decode (an expired URL, a format the
	// browser cannot play). Such a track is skipped like one whose upload cannot be fetched.
	const [brokenKey, setBrokenKey] = useState("");
	const failed = fetchFailed || (!!src && brokenKey === `${index}:${src}`);
	// The track and source a play() was last started for: resuming the same one keeps its position.
	const startedRef = useRef("");
	// Each play() call gets a number. A rejection from a call that a newer one superseded (the
	// browser aborts it when the source changes) must not stop the newer playback.
	const attemptRef = useRef(0);

	// A different conversation starts over from its first track, stopped. Tracks appended to the same
	// conversation (a trace still arriving) keep the current track and its playback.
	const trackKeys = tracks.map((track) => track.attachment.uploadId ?? track.attachment.src ?? track.attachment.name);
	const tracksKey = trackKeys.join("\u0000");
	const previousKeysRef = useRef<string[]>([]);
	useEffect(() => {
		const keys = tracksKey ? tracksKey.split("\u0000") : [];
		const continues = continuesConversation(previousKeysRef.current, keys);
		previousKeysRef.current = keys;
		if (continues) return;
		audio.current?.pause();
		setIndex(0);
		setPlaying(false);
		setProgress(0);
		setBrokenKey("");
		setConsented(false);
		startedRef.current = "";
	}, [tracksKey]);

	const play = useCallback((el: HTMLAudioElement) => {
		const attempt = ++attemptRef.current;
		const key = startedRef.current;
		void el.play().catch((error: unknown) => {
			if (attempt !== attemptRef.current || (error instanceof DOMException && error.name === "AbortError")) return;
			// A source the browser cannot play is skipped; any other refusal (autoplay blocked) stops.
			if (error instanceof DOMException && error.name === "NotSupportedError") setBrokenKey(key);
			else setPlaying(false);
		});
	}, []);

	// A new track starts from the beginning while the conversation is playing. Keyed on the track, not
	// only the source: two turns can carry the same clip, and an unchanged src would not restart.
	// The element follows the playing state: anything that stops playback pauses it too.
	useEffect(() => {
		const el = audio.current;
		if (!el) return;
		if (!playing) {
			el.pause();
			return;
		}
		if (!src || failed) {
			el.pause();
			return;
		}
		const key = `${index}:${src}`;
		if (startedRef.current !== key) {
			el.currentTime = 0;
			startedRef.current = key;
		}
		play(el);
	}, [src, playing, index, play, failed]);
	// A track that cannot be fetched is skipped, as if it had ended.
	useEffect(() => {
		if (!playing || !failed) return;
		if (index + 1 < tracks.length) {
			setProgress(0);
			setIndex(index + 1);
		} else {
			setPlaying(false);
		}
	}, [failed, playing, index, tracks.length]);
	useEffect(() => {
		onTrackChange?.(playing ? index : -1);
	}, [index, playing, onTrackChange]);

	if (tracks.length < 2) return null;
	const go = (next: number) => {
		setProgress(0);
		setIndex(Math.max(0, Math.min(next, tracks.length - 1)));
	};
	const toggle = () => {
		if (playing) {
			audio.current?.pause();
			setPlaying(false);
			return;
		}
		setPlaying(true);
		setConsented(true);
		// Started inside the click as well: browsers allow playback that a user gesture begins. An
		// outside track gets its source here, before the render that consent brings.
		const playable = fetchedSrc;
		if (audio.current && playable) {
			if (audio.current.getAttribute("src") !== playable) audio.current.src = playable;
			if (startedRef.current !== `${index}:${playable}`) {
				audio.current.currentTime = 0;
				startedRef.current = `${index}:${playable}`;
			}
			play(audio.current);
		}
	};
	return (
		<div className="bg-muted/40 flex items-center gap-2 rounded-md border px-2 py-1.5" data-testid="trace-conversation-player">
			<audio
				ref={audio}
				src={src}
				preload={current?.attachment.kind === "url" ? "none" : "auto"}
				onError={() => {
					if (src) setBrokenKey(`${index}:${src}`);
				}}
				onTimeUpdate={(event) => {
					const el = event.currentTarget;
					setProgress(el.duration > 0 ? el.currentTime / el.duration : 0);
				}}
				onEnded={() => {
					if (index + 1 < tracks.length) go(index + 1);
					else {
						setPlaying(false);
						go(0);
					}
				}}
			/>
			<button
				type="button"
				onClick={() => go(index - 1)}
				disabled={index === 0}
				className="text-muted-foreground hover:text-foreground flex size-7 items-center justify-center rounded-md disabled:opacity-40"
				aria-label={t("tracing.player.previous")}
				data-testid="trace-conversation-player-previous"
			>
				<SkipBack className="size-3.5" />
			</button>
			<button
				type="button"
				onClick={toggle}
				className="bg-primary text-primary-foreground flex h-7 items-center gap-1.5 rounded-md px-2.5 text-xs font-medium"
				data-testid="trace-conversation-player-toggle"
			>
				{playing ? <Pause className="size-3.5" /> : <Play className="size-3.5" />}
				{playing ? t("tracing.player.pause") : t("tracing.player.play")}
			</button>
			<button
				type="button"
				onClick={() => go(index + 1)}
				disabled={index >= tracks.length - 1}
				className="text-muted-foreground hover:text-foreground flex size-7 items-center justify-center rounded-md disabled:opacity-40"
				aria-label={t("tracing.player.next")}
				data-testid="trace-conversation-player-next"
			>
				<SkipForward className="size-3.5" />
			</button>
			<span className="text-muted-foreground shrink-0 text-xs tabular-nums">
				{t("tracing.player.position", { current: index + 1, total: tracks.length })} · <span className="capitalize">{current?.role}</span>
			</span>
			{/* One segment per track: played ones full, the current one by its progress. */}
			<div className="flex min-w-0 flex-1 gap-0.5" aria-hidden="true">
				{tracks.map((track, i) => (
					<button
						key={`${track.messageIndex}-${i}`}
						type="button"
						tabIndex={-1}
						onClick={() => go(i)}
						className="bg-border h-1.5 flex-1 overflow-hidden rounded-md"
						data-testid={`trace-conversation-player-segment-${i}`}
					>
						<span className="bg-primary block h-full" style={{ width: `${(i < index ? 1 : i === index ? progress : 0) * 100}%` }} />
					</button>
				))}
			</div>
		</div>
	);
}