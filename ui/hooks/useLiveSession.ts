import { useEffect, useRef, useState } from "react";
import { type LiveConfig, transcriptFragment, type TranscriptFragment } from "@/lib/live/protocol";
import { INITIAL_LIVE_STATE, LiveSession, type LiveEvent, type LiveState } from "@/lib/live/session";

interface DisplayEvent extends LiveEvent {
	id: number;
}

// The limits affect only the browser's diagnostic history, never traffic through the gateway.
// 限制的是浏览器的诊断历史，不会截断网关转发给客户端的事件或媒体。
const MAX_EVENTS = 150;
const MAX_EVENT_CHARS = 512 * 1024;

export function useLiveSession() {
	const controller = useRef<LiveSession | null>(null);
	const count = useRef(0);
	const [state, setState] = useState<LiveState>(INITIAL_LIVE_STATE);
	const [events, setEvents] = useState<DisplayEvent[]>([]);
	const [transcript, setTranscript] = useState<TranscriptFragment[]>([]);
	const [historyLimited, setHistoryLimited] = useState(false);

	useEffect(() => {
		const dispose = () => {
			controller.current?.dispose();
			controller.current = null;
		};
		const pageHide = () => {
			dispose();
			setState((previous) => ({
				...previous,
				status: "closed",
				camera: null,
				remoteAudio: null,
				canShare: false,
				cameraBusy: false,
				backendBusy: false,
			}));
		};
		window.addEventListener("pagehide", pageHide);
		return () => {
			window.removeEventListener("pagehide", pageHide);
			dispose();
		};
	}, []);

	const start = (config: LiveConfig) => {
		controller.current?.dispose();
		setEvents([]);
		setTranscript([]);
		setHistoryLimited(false);
		count.current = 0;
		const session = new LiveSession(
			(next) => {
				if (controller.current === session) setState(next);
			},
			(event) => {
				if (controller.current !== session) return;
				const id = ++count.current;
				const fragment = event.payload && transcriptFragment(event.payload);
				if (event.direction === "in" && fragment) setTranscript((previous) => [...previous.slice(-999), fragment]);
				if (event.raw.length > MAX_EVENT_CHARS) {
					setHistoryLimited(true);
					return;
				}
				setEvents((previous) => {
					const next = [...previous.slice(-(MAX_EVENTS - 1)), { ...event, id }];
					let size = next.reduce((sum, entry) => sum + entry.raw.length, 0);
					while (size > MAX_EVENT_CHARS && next.length > 1) size -= next.shift()!.raw.length;
					return next;
				});
			},
		);
		controller.current = session;
		void session.start(config);
	};

	return {
		state,
		events,
		transcript,
		historyLimited: historyLimited || (events.length > 0 && events[0].id > 1) || transcript.length >= 1000,
		start,
		end: () => controller.current?.end(),
		requestBackend: () => controller.current?.requestBackend(),
		appendInstructions: (content: string) => controller.current?.appendInstructions(content) ?? false,
		setMuted: (muted: boolean) => controller.current?.setMuted(muted),
		setCamera: (sharing: boolean, deviceId?: string) => controller.current?.setCamera(sharing, deviceId),
	};
}