import { ClientDelegation } from "./clientDelegation";
import { asObject, createLiveSession, LiveHTTPError, parseEvent, type LiveConfig, type LivePayload } from "./protocol";

export type LiveStatus = "idle" | "connecting" | "connected" | "closing" | "closed" | "failed";
export type LiveIssue = "connection" | "camera" | "backend" | "insecure" | "incomplete" | "upstream" | "timeout";
export interface LiveState {
	status: LiveStatus;
	id: string;
	camera: MediaStream | null;
	remoteAudio: MediaStream | null;
	canShare: boolean;
	cameraBusy: boolean;
	muted: boolean;
	backendBusy: boolean;
	issue?: { code: LiveIssue; detail?: string };
	usage?: unknown;
	finalized: boolean;
	stored: boolean;
}

export const INITIAL_LIVE_STATE: LiveState = {
	status: "idle",
	id: "",
	camera: null,
	remoteAudio: null,
	canShare: false,
	cameraBusy: false,
	muted: false,
	backendBusy: false,
	finalized: false,
	stored: false,
};

export interface LiveEvent {
	direction: "in" | "out";
	raw: string;
	payload?: LivePayload;
	type: string;
}

function stopStream(stream?: MediaStream | null) {
	stream?.getTracks().forEach((track) => track.stop());
}

function errorDetail(error: unknown) {
	if (error instanceof Error) return error.name === "Error" ? error.message : `${error.name}: ${error.message}`;
	return String(error);
}

function waitForICE(peer: RTCPeerConnection, signal: AbortSignal): Promise<void> {
	return new Promise((resolve, reject) => {
		const cleanup = () => {
			clearTimeout(timer);
			peer.removeEventListener("icegatheringstatechange", check);
			signal.removeEventListener("abort", abort);
		};
		const abort = () => {
			cleanup();
			reject(new Error("Connection cancelled"));
		};
		const check = () => {
			if (peer.iceGatheringState === "complete") {
				cleanup();
				resolve();
			}
		};
		const timer = setTimeout(() => {
			cleanup();
			reject(new Error("ICE gathering timed out"));
		}, 10_000);
		peer.addEventListener("icegatheringstatechange", check);
		signal.addEventListener("abort", abort, { once: true });
		if (signal.aborted) abort();
		else check();
	});
}

/**
 * One controller owns exactly one WebRTC session. React only displays snapshots;
 * media tracks and asynchronous browser permission prompts are handled here.
 * 一个控制器对应一次 WebRTC 会话。React 只负责展示；媒体轨道和异步权限
 * 请求集中在此处理，避免页面重渲染造成重复连接或设备没有释放。
 */
export class LiveSession {
	private state: LiveState = { ...INITIAL_LIVE_STATE };
	private readonly abort = new AbortController();
	private peer?: RTCPeerConnection;
	private events?: RTCDataChannel;
	private microphone?: MediaStream;
	private camera?: MediaStream;
	private video?: RTCRtpTransceiver;
	private timer?: ReturnType<typeof setTimeout>;
	private disposed = false;
	private backendEnabled = false;
	private clientDelegation?: ClientDelegation;

	constructor(
		private onState: (state: LiveState) => void,
		private onEvent: (event: LiveEvent) => void,
	) {}

	private patch(patch: Partial<LiveState>) {
		this.state = { ...this.state, ...patch };
		if (!this.disposed) this.onState(this.state);
	}

	private get active() {
		return !this.disposed && !this.abort.signal.aborted;
	}

	private fail(code: LiveIssue, detail?: string) {
		if (!this.active) return;
		// A generic transport failure must not hide the upstream event explaining it.
		// 通用的断线或超时提示不能覆盖已经收到的上游原始错误。
		const issue =
			!detail && (code === "incomplete" || code === "timeout") && this.state.issue?.code === "upstream"
				? this.state.issue
				: { code, detail };
		this.patch({ status: "failed", issue });
		this.release();
	}

	private emit(direction: LiveEvent["direction"], raw: string, type?: string) {
		const payload = parseEvent(raw);
		if (!this.disposed)
			this.onEvent({ direction, raw, payload, type: type ?? (typeof payload?.type === "string" ? payload.type : "unknown") });
		return payload;
	}

	async start(config: LiveConfig) {
		if (this.state.status !== "idle" || !this.active) return;
		this.backendEnabled = !config.clientBackend && !!config.backendModel.trim();
		if (config.clientBackend) {
			this.clientDelegation = new ClientDelegation(
				config.clientBackend,
				config.virtualKey,
				(event) => this.send(event),
				(backendBusy) => this.patch({ backendBusy, ...(backendBusy && this.state.issue?.code === "backend" ? { issue: undefined } : {}) }),
				(error) => {
					if (error instanceof LiveHTTPError) {
						this.emit("in", error.body, "Backend HTTP " + error.status);
						this.patch({ issue: { code: "backend", detail: error.message + "\n" + error.body } });
					} else this.patch({ issue: { code: "backend", detail: errorDetail(error) } });
				},
				config.input,
			);
		}
		this.patch({ status: "connecting", stored: config.store === true });
		if (!window.isSecureContext || !navigator.mediaDevices?.getUserMedia || typeof RTCPeerConnection === "undefined") {
			this.fail("insecure");
			return;
		}
		try {
			const peer = new RTCPeerConnection();
			this.peer = peer;
			peer.addEventListener("track", (event) => {
				if (this.active && event.track.kind === "audio") this.patch({ remoteAudio: new MediaStream([event.track]) });
			});
			peer.addEventListener("connectionstatechange", () => {
				if (peer.connectionState === "failed" || peer.connectionState === "closed") this.fail("incomplete");
			});
			const microphone = await navigator.mediaDevices.getUserMedia({ audio: true });
			// Permission may resolve after the user cancels. Release the late stream immediately.
			// 用户取消连接后权限请求仍可能返回，此时必须立刻释放新获取的麦克风。
			if (!this.active) return stopStream(microphone);
			this.microphone = microphone;
			for (const track of microphone.getAudioTracks()) peer.addTrack(track, microphone);

			// Reserve a send-only video m-line before the offer; request camera permission later.
			// 根据会话设置预协商 H264 轨道，实际打开摄像头时不重建会话。
			if (config.video) {
				const h264 = RTCRtpSender.getCapabilities?.("video")?.codecs.filter((codec) => codec.mimeType.toLowerCase() === "video/h264");
				if (h264?.length) {
					this.video = peer.addTransceiver("video", { direction: "sendonly" });
					this.video.setCodecPreferences(h264);
				}
			}
			const events = peer.createDataChannel("oai-events");
			this.events = events;
			events.addEventListener("message", ({ data }) => {
				if (this.active && typeof data === "string") this.receive(data);
			});
			events.addEventListener("close", () => this.fail("incomplete"));
			this.timer = setTimeout(() => this.fail("timeout"), 45_000);
			await peer.setLocalDescription(await peer.createOffer());
			await waitForICE(peer, this.abort.signal);
			const sdp = peer.localDescription?.sdp;
			if (!sdp) throw new Error("Missing local SDP offer");
			if (!this.active) return;
			const result = await createLiveSession(config, sdp, this.abort.signal);
			if (!this.active) return;
			this.patch({ id: result.id });
			await peer.setRemoteDescription({ type: "answer", sdp: result.sdp });
			// HTTP starts the session; wait for session.started, never send session.start.
			// HTTP 已经启动会话；必须等 session.started，不能重复发送 session.start。
		} catch (error) {
			if (!this.active) return;
			if (error instanceof LiveHTTPError) {
				this.emit("in", error.body, "HTTP " + error.status);
				this.fail("upstream", error.message + "\n" + error.body);
			} else {
				this.fail("connection", errorDetail(error));
			}
		}
	}

	private receive(raw: string) {
		const event = this.emit("in", raw);
		if (!event) return;
		switch (event.type) {
			case "session.started": {
				if (this.state.status !== "connecting") break;
				clearTimeout(this.timer);
				const session = asObject(event.session);
				const sessionId = session?.id;
				this.patch({
					status: "connected",
					stored: typeof session?.store === "boolean" ? session.store : this.state.stored,
					canShare: this.video?.currentDirection === "sendonly",
					...(typeof sessionId === "string" && sessionId ? { id: sessionId } : {}),
				});
				break;
			}
			case "session.usage.updated":
				this.patch({ usage: event.usage });
				break;
			case "session.closed": {
				const stored = asObject(event.session)?.store;
				this.patch({
					status: "closed",
					usage: event.usage ?? this.state.usage,
					finalized: true,
					stored: typeof stored === "boolean" ? stored : this.state.stored,
				});
				this.release();
				break;
			}
			case "error":
				// Command errors are not necessarily fatal; keep the original event and the call.
				// 命令错误不等于连接中断；显示原始事件且不擅自结束对话。
				this.patch({ issue: { code: "upstream", detail: raw } });
				break;
		}
		if (this.state.status === "connected") this.clientDelegation?.receive(event, this.state.id);
	}

	private send(event: LivePayload) {
		if (this.events?.readyState !== "open") throw new Error("Event channel is not open");
		const raw = JSON.stringify(event);
		this.events.send(raw);
		this.emit("out", raw);
	}

	// Route the manual request according to the active session\u0027s delegation mode.
	// 根据当前会话的委托模式分发主动调用，不修改正在协商的媒体通道。
	requestBackend() {
		if (this.state.status !== "connected") return;
		// Client mode runs an independent text request; null delegation_id marks an
		// application-initiated update. Responses mode keeps its native command.
		// 客户端主动调用使用独立文字请求和 null 委托 ID；Responses 模式仍使用官方命令。
		if (this.clientDelegation) {
			this.clientDelegation.request(this.state.id);
			return;
		}
		if (!this.backendEnabled) return;
		try {
			this.send({ type: "response.create", event_id: crypto.randomUUID() });
		} catch (error) {
			this.patch({ issue: { code: "backend", detail: errorDetail(error) } });
		}
	}

	// Append behavior instructions through the same event channel as other Live commands.
	// 复用 Live 事件通道追加行为指令；不重新协商音视频或重新创建会话。
	appendInstructions(content: string): boolean {
		if (this.state.status !== "connected" || !content.trim()) return false;
		try {
			this.send({ type: "session.instructions.append", event_id: crypto.randomUUID(), delegation_id: null, content: content.trim() });
			return true;
		} catch (error) {
			this.patch({ issue: { code: "connection", detail: errorDetail(error) } });
			return false;
		}
	}

	private reportCamera(sharing: boolean) {
		this.send({
			type: "session.thinking.append",
			event_id: crypto.randomUUID(),
			delegation_id: null,
			content: sharing
				? "The caller is sharing their camera."
				: "The caller stopped sharing their camera. The last view may be out of date.",
		});
	}

	async setCamera(sharing: boolean, deviceId?: string) {
		if (this.state.status !== "connected" || !this.state.canShare || this.state.cameraBusy || !this.video) return;
		const sender = this.video.sender;
		this.patch({ cameraBusy: true });
		let next: MediaStream | undefined;
		try {
			if (sharing) {
				next = await navigator.mediaDevices.getUserMedia({ video: deviceId ? { deviceId: { exact: deviceId } } : { facingMode: "user" } });
				const track = next.getVideoTracks()[0];
				if (!track) throw new Error("No camera track");
				if (!this.active || this.state.status !== "connected") return;
				await sender.replaceTrack(track);
				if (!this.active || this.state.status !== "connected") return;
				if (track.readyState === "ended") {
					await sender.replaceTrack(null);
					stopStream(this.camera);
					this.camera = undefined;
					this.patch({ camera: null });
					throw new Error("Camera track ended");
				}
				stopStream(this.camera);
				this.camera = next;
				next = undefined;
				track.addEventListener("ended", () => {
					if (this.camera?.getVideoTracks()[0] === track) void this.setCamera(false);
				});
			} else {
				stopStream(this.camera);
				this.camera = undefined;
				this.patch({ camera: null });
				await sender.replaceTrack(null);
			}
			if (this.active && this.state.status === "connected") {
				this.patch({ camera: this.camera ?? null, ...(this.state.issue?.code === "camera" ? { issue: undefined } : {}) });
				this.reportCamera(sharing);
			}
		} catch (error) {
			if (this.active) this.patch({ issue: { code: "camera", detail: errorDetail(error) } });
		} finally {
			stopStream(next);
			if (this.active) this.patch({ cameraBusy: false });
		}
	}

	setMuted(muted: boolean) {
		if (this.state.status !== "connected") return;
		this.microphone?.getAudioTracks().forEach((track) => {
			track.enabled = !muted;
		});
		this.patch({ muted });
	}

	end() {
		if (!this.active) return;
		if (this.state.status === "connecting") {
			this.patch({ status: "closed" });
			this.release();
			return;
		}
		if (this.state.status !== "connected") return;
		this.setMuted(true);
		stopStream(this.camera);
		this.camera = undefined;
		this.patch({ status: "closing", camera: null });
		this.clientDelegation?.stop();
		try {
			// Keep the data channel and playback alive for final usage, with a bounded wait.
			// 关闭摄像头和麦克风输入，但保留播放与事件通道，等待最终用量。
			this.send({ type: "session.close" });
			this.timer = setTimeout(() => this.fail("incomplete"), 15_000);
		} catch (error) {
			this.fail("incomplete", errorDetail(error));
		}
	}

	dispose() {
		this.disposed = true;
		if (!this.abort.signal.aborted && this.state.status === "connected") {
			try {
				this.send({ type: "session.close" });
			} catch {
				/* Best effort on page exit. 页面退出时尽力关闭。 */
			}
		}
		this.release();
	}

	private release() {
		this.abort.abort();
		this.clientDelegation?.stop();
		clearTimeout(this.timer);
		stopStream(this.camera);
		stopStream(this.microphone);
		this.camera = undefined;
		this.microphone = undefined;
		this.events?.close();
		this.peer?.close();
		this.events = undefined;
		this.peer = undefined;
		this.video = undefined;
		this.patch({ camera: null, remoteAudio: null, canShare: false, cameraBusy: false });
	}
}