import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Label } from "@/components/ui/label";
import type { LiveState } from "@/lib/live/session";
import { Mic, MicOff, Video, VideoOff } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

interface LiveMediaProps {
	state: LiveState;
	setMuted: (muted: boolean) => void;
	setCamera: (sharing: boolean, deviceId?: string) => void;
}

export default function LiveMedia({ state, setMuted, setCamera }: LiveMediaProps) {
	const { t } = useTranslation("live");
	const video = useRef<HTMLVideoElement>(null);
	const audio = useRef<HTMLAudioElement>(null);
	const [devices, setDevices] = useState<MediaDeviceInfo[]>([]);
	const [deviceId, setDeviceId] = useState("");
	const [playBlocked, setPlayBlocked] = useState(false);

	useEffect(() => {
		if (video.current) video.current.srcObject = state.camera;
	}, [state.camera]);

	useEffect(() => {
		const player = audio.current;
		if (!player) return;
		player.srcObject = state.remoteAudio;
		if (!state.remoteAudio) return;
		let active = true;
		setPlayBlocked(false);
		void player.play().catch(() => {
			if (active) setPlayBlocked(true);
		});
		return () => {
			active = false;
			player.srcObject = null;
		};
	}, [state.remoteAudio]);

	useEffect(() => {
		if (!state.canShare || !navigator.mediaDevices?.enumerateDevices) return;
		let active = true;
		const refresh = () => {
			void navigator.mediaDevices
				.enumerateDevices()
				.then((list) => {
					if (active) setDevices(list.filter((device) => device.kind === "videoinput"));
				})
				.catch(() => {
					/* The default camera remains usable. 默认摄像头仍可使用。 */
				});
		};
		refresh();
		navigator.mediaDevices.addEventListener("devicechange", refresh);
		return () => {
			active = false;
			navigator.mediaDevices.removeEventListener("devicechange", refresh);
		};
	}, [state.canShare, state.camera]);

	const connected = state.status === "connected";
	return (
		<Card>
			<CardHeader>
				<CardTitle>{t("media")}</CardTitle>
			</CardHeader>
			<CardContent className="space-y-4">
				<div className="bg-muted relative flex aspect-video items-center justify-center overflow-hidden rounded-sm border">
					<video
						ref={video}
						autoPlay
						playsInline
						muted
						aria-label={t("preview")}
						className={state.camera ? "size-full object-contain" : "hidden"}
					/>
					{!state.camera && (
						<div className="text-muted-foreground flex flex-col items-center gap-2 text-sm">
							<VideoOff className="size-8" />
							{t("cameraOff")}
						</div>
					)}
				</div>
				<div className="flex flex-wrap gap-2">
					<Button type="button" variant="outline" disabled={!connected} onClick={() => setMuted(!state.muted)}>
						{state.muted ? <MicOff /> : <Mic />}
						{t(state.muted ? "unmute" : "mute")}
					</Button>
					<Button
						type="button"
						variant="outline"
						disabled={!connected || !state.canShare || state.cameraBusy}
						onClick={() => setCamera(!state.camera, deviceId || undefined)}
					>
						{state.camera ? <VideoOff /> : <Video />}
						{t(state.cameraBusy ? "cameraLoading" : state.camera ? "stopCamera" : "shareCamera")}
					</Button>
				</div>
				{connected && !state.canShare && <p className="text-muted-foreground text-sm">{t("videoUnavailable")}</p>}
				{state.canShare && devices.length > 0 && (
					<div className="space-y-2">
						<Label htmlFor="live-camera">{t("cameraDevice")}</Label>
						<select
							id="live-camera"
							className="bg-background w-full rounded-sm border px-3 py-2 text-sm"
							value={deviceId}
							disabled={!connected || state.cameraBusy}
							onChange={(event) => {
								setDeviceId(event.target.value);
								if (state.camera) setCamera(true, event.target.value || undefined);
							}}
						>
							<option value="">{t("defaultCamera")}</option>
							{devices
								.filter((device) => device.deviceId)
								.map((device, index) => (
									<option key={device.deviceId} value={device.deviceId}>
										{device.label || t("cameraNumber", { number: index + 1 })}
									</option>
								))}
						</select>
					</div>
				)}
				<div className="space-y-2">
					<Label>{t("assistantAudio")}</Label>
					<audio ref={audio} autoPlay controls aria-label={t("assistantAudio")} className="w-full" onPlay={() => setPlayBlocked(false)} />
					{state.remoteAudio && playBlocked && <p className="text-muted-foreground text-sm">{t("playAudio")}</p>}
				</div>
			</CardContent>
		</Card>
	);
}