import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createLiveSession, LiveHTTPError, modelVideoCapability, transcriptFragment, type LiveConfig } from "./protocol";
import { LiveSession, type LiveEvent, type LiveState } from "./session";

const config: LiveConfig = {
	virtualKey: "sk-bf-test",
	model: "gpt-live-1.2",
	video: true,
	voice: "marin",
	instructions: "Reply briefly.",
	backendModel: "",
	webSearch: false,
};

class FakeTrack extends EventTarget {
	enabled = true;
	readyState = "live";
	constructor(public kind: string) {
		super();
	}
	stop() {
		this.readyState = "ended";
	}
}

class FakeStream {
	constructor(private tracks: FakeTrack[]) {}
	getTracks() {
		return this.tracks;
	}
	getAudioTracks() {
		return this.tracks.filter((track) => track.kind === "audio");
	}
	getVideoTracks() {
		return this.tracks.filter((track) => track.kind === "video");
	}
}

class FakeChannel extends EventTarget {
	readyState = "open";
	send = vi.fn();
	close = vi.fn(() => {
		this.readyState = "closed";
		this.dispatchEvent(new Event("close"));
	});
	receive(raw: string) {
		this.dispatchEvent(new MessageEvent("message", { data: raw }));
	}
}

class FakePeer extends EventTarget {
	connectionState = "connected";
	iceGatheringState = "complete";
	localDescription = { sdp: "fake-offer" };
	channel = new FakeChannel();
	video = { currentDirection: "sendonly", sender: { replaceTrack: vi.fn(async (_track: unknown) => {}) }, setCodecPreferences: vi.fn() };
	addTrack = vi.fn();
	addTransceiver = vi.fn(() => this.video);
	createDataChannel = vi.fn(() => this.channel);
	createOffer = vi.fn(async () => ({ type: "offer", sdp: "fake-offer" }));
	setLocalDescription = vi.fn(async () => {});
	setRemoteDescription = vi.fn(async () => {});
	close = vi.fn();
}

let peer: FakePeer;
let mic: FakeTrack;
let camera: FakeTrack;
let getUserMedia: ReturnType<typeof vi.fn>;
let http: ReturnType<typeof vi.fn>;
let session: LiveSession | undefined;

beforeEach(() => {
	peer = new FakePeer();
	mic = new FakeTrack("audio");
	camera = new FakeTrack("video");
	getUserMedia = vi.fn(async (constraints: MediaStreamConstraints) => new FakeStream(constraints.audio ? [mic] : [camera]));
	http = vi.fn(
		async () =>
			new Response(JSON.stringify({ session: { id: "live_test" }, transport: { type: "webrtc", sdp: "fake-answer" } }), { status: 201 }),
	);
	vi.stubGlobal("window", { isSecureContext: true, __BIFROST_BASE_PATH__: "/gateway" });
	vi.stubGlobal("navigator", { mediaDevices: { getUserMedia } });
	vi.stubGlobal(
		"RTCPeerConnection",
		class {
			constructor() {
				return peer;
			}
		},
	);
	vi.stubGlobal("RTCRtpSender", { getCapabilities: () => ({ codecs: [{ mimeType: "video/H264" }, { mimeType: "video/VP8" }] }) });
	vi.stubGlobal("fetch", http);
});

afterEach(() => {
	session?.dispose();
	session = undefined;
	vi.unstubAllGlobals();
	vi.useRealTimers();
});

function setup() {
	let state: LiveState | undefined;
	const events: LiveEvent[] = [];
	session = new LiveSession(
		(next) => {
			state = next;
		},
		(event) => events.push(event),
	);
	return { controller: session, state: () => state, events };
}

describe("Live WebRTC playground", () => {
	it("creates a same-origin session, with no provider key or redirects", async () => {
		const result = await createLiveSession(
			{ ...config, backendModel: "gpt-6-luna", webSearch: true },
			"fake-offer",
			new AbortController().signal,
		);
		expect(result).toEqual({ id: "live_test", sdp: "fake-answer" });
		expect(http).toHaveBeenCalledWith(
			"/gateway/openai/v1/live/sessions",
			expect.objectContaining({
				method: "POST",
				credentials: "omit",
				redirect: "error",
				headers: { "Content-Type": "application/json", "x-bf-vk": "sk-bf-test" },
			}),
		);
		const body = JSON.parse(http.mock.calls[0][1].body);
		expect(body.transport).toEqual({ type: "webrtc", sdp: "fake-offer" });
		expect(body.session.delegation).toEqual({
			type: "responses",
			responses: { model: "gpt-6-luna", tools: [{ type: "web_search" }], tool_choice: "auto" },
		});
	});

	it("waits for session.started, shares H264 on the existing peer, and waits for final usage", async () => {
		const view = setup();
		await view.controller.start(config);
		expect(view.state()?.status).toBe("connecting");
		expect(getUserMedia).toHaveBeenCalledTimes(1);
		expect(peer.createDataChannel).toHaveBeenCalledWith("oai-events");
		expect(peer.addTransceiver).toHaveBeenCalledWith("video", { direction: "sendonly" });
		expect(peer.video.setCodecPreferences).toHaveBeenCalledWith([{ mimeType: "video/H264" }]);
		expect(peer.channel.send).not.toHaveBeenCalled();
		peer.channel.receive('{"type":"session.started","session":{"id":"live_test"}}');
		expect(view.state()?.status).toBe("connected");
		expect(view.state()?.canShare).toBe(true);
		await view.controller.setCamera(true);
		expect(peer.video.sender.replaceTrack).toHaveBeenCalledWith(camera);
		expect(getUserMedia).toHaveBeenCalledTimes(2);
		expect(view.state()?.camera).not.toBeNull();
		await view.controller.setCamera(false);
		expect(peer.video.sender.replaceTrack).toHaveBeenLastCalledWith(null);
		expect(camera.readyState).toBe("ended");
		expect(http).toHaveBeenCalledTimes(1);
		view.controller.setMuted(true);
		expect(mic.enabled).toBe(false);
		const raw = '{ "type": "error", "error": {"extra": "unchanged"} }';
		peer.channel.receive(raw);
		expect(view.events.at(-1)?.raw).toBe(raw);
		expect(view.state()?.status).toBe("connected");
		view.controller.end();
		expect(view.state()?.status).toBe("closing");
		expect(peer.channel.send).toHaveBeenLastCalledWith('{"type":"session.close"}');
		expect(peer.close).not.toHaveBeenCalled();
		peer.channel.receive('{"type":"session.closed","usage":{"seconds":7}}');
		expect(view.state()).toMatchObject({ status: "closed", finalized: true, usage: { seconds: 7 } });
		expect(peer.close).toHaveBeenCalled();
		expect(mic.readyState).toBe("ended");
	});

	it.each(["gpt-live-1", "gpt-live-1.1"])("keeps %s audio only", async (model) => {
		const view = setup();
		await view.controller.start({ ...config, model, video: false });
		peer.channel.receive('{"type":"session.started"}');
		expect(peer.addTransceiver).not.toHaveBeenCalled();
		expect(view.state()?.canShare).toBe(false);
		await view.controller.setCamera(true);
		expect(getUserMedia).toHaveBeenCalledTimes(1);
	});

	it("lets the gateway validate credentials and custom model names", async () => {
		const custom = { ...config, virtualKey: "", model: "custom-live-model", video: false };
		await createLiveSession(custom, "offer", new AbortController().signal);
		expect(http.mock.calls[0][1].headers).toEqual({ "Content-Type": "application/json" });
		expect(JSON.parse(http.mock.calls[0][1].body).session.model).toBe(custom.model);
		await createLiveSession({ ...custom, virtualKey: "configured-credential" }, "offer", new AbortController().signal);
		expect(http.mock.calls[1][1].headers["x-bf-vk"]).toBe("configured-credential");
	});

	it.each([false, true])("allows custom model video negotiation: %s", async (video) => {
		expect(modelVideoCapability("custom-live-model")).toBeUndefined();
		expect(modelVideoCapability("gpt-live-1")).toBe(false);
		expect(modelVideoCapability("gpt-live-1.1")).toBe(false);
		expect(modelVideoCapability("gpt-live-1.2")).toBe(true);
		const view = setup();
		await view.controller.start({ ...config, model: "custom-live-model", video });
		peer.channel.receive('{"type":"session.started"}');
		expect(peer.addTransceiver).toHaveBeenCalledTimes(video ? 1 : 0);
		expect(view.state()?.canShare).toBe(video);
	});

	it.each(["close", "timeout"])("retains the raw upstream error after %s", async (failure) => {
		vi.useFakeTimers();
		const view = setup();
		await view.controller.start(config);
		if (failure === "close") peer.channel.receive('{"type":"session.started"}');
		const raw = '{ "type": "error", "error": {"message": "upstream failure", "extra": 42} }';
		peer.channel.receive(raw);
		if (failure === "close") peer.channel.close();
		else vi.advanceTimersByTime(45_000);
		expect(view.state()).toMatchObject({ status: "failed", issue: { code: "upstream", detail: raw } });
		expect(view.events.at(-1)?.raw).toBe(raw);
	});

	it("requests the configured Responses backend using the existing data channel", async () => {
		const view = setup();
		await view.controller.start({ ...config, backendModel: "gpt-6-luna" });
		view.controller.requestBackend();
		expect(peer.channel.send).not.toHaveBeenCalled();
		peer.channel.receive('{"type":"session.started"}');
		view.controller.requestBackend();
		const raw = peer.channel.send.mock.calls[0][0];
		expect(JSON.parse(raw)).toEqual({ type: "response.create", event_id: expect.any(String) });
		expect(view.events.at(-1)).toMatchObject({ direction: "out", type: "response.create", raw });
		expect(http).toHaveBeenCalledTimes(1);
		expect(view.state()?.status).toBe("connected");
	});

	it("does not request a backend if Responses delegation is not configured", async () => {
		const view = setup();
		await view.controller.start(config);
		peer.channel.receive('{"type":"session.started"}');
		view.controller.requestBackend();
		expect(peer.channel.send).not.toHaveBeenCalled();
	});

	it("shows a permission error name before opening the gateway connection", async () => {
		const view = setup();
		getUserMedia.mockRejectedValueOnce(new DOMException("Permission denied", "NotAllowedError"));
		await view.controller.start(config);
		expect(view.state()).toMatchObject({
			status: "failed",
			issue: { code: "connection", detail: "NotAllowedError: Permission denied" },
		});
		expect(http).not.toHaveBeenCalled();
	});

	it("clears a camera error after a successful retry", async () => {
		const view = setup();
		await view.controller.start(config);
		peer.channel.receive('{"type":"session.started"}');
		getUserMedia.mockRejectedValueOnce(new Error("Camera unavailable"));
		await view.controller.setCamera(true);
		expect(view.state()?.issue?.code).toBe("camera");
		await view.controller.setCamera(true);
		expect(view.state()?.issue).toBeUndefined();
		expect(view.state()?.camera).not.toBeNull();
	});

	it("preserves a non-JSON HTTP error and releases the microphone", async () => {
		const raw = "gateway unavailable\nretry later";
		http.mockResolvedValueOnce(new Response(raw, { status: 502 }));
		const view = setup();
		await view.controller.start(config);
		expect(view.state()).toMatchObject({ status: "failed", issue: { code: "upstream", detail: "HTTP 502\n" + raw } });
		expect(view.events.at(-1)).toMatchObject({ direction: "in", raw, type: "HTTP 502" });
		expect(mic.readyState).toBe("ended");
		http.mockResolvedValueOnce(new Response(raw, { status: 429 }));
		await expect(createLiveSession(config, "offer", new AbortController().signal)).rejects.toEqual(new LiveHTTPError(429, raw));
	});

	it("releases permission results that arrive after cancellation", async () => {
		let resolve!: (stream: FakeStream) => void;
		getUserMedia.mockImplementationOnce(
			() =>
				new Promise<FakeStream>((done) => {
					resolve = done;
				}),
		);
		const view = setup();
		const starting = view.controller.start(config);
		view.controller.end();
		resolve(new FakeStream([mic]));
		await starting;
		expect(mic.readyState).toBe("ended");
		expect(http).not.toHaveBeenCalled();
		expect(view.state()?.status).toBe("closed");
	});

	it("preserves transcript whitespace and timing", () => {
		expect(transcriptFragment({ type: "session.output_transcript.delta", delta: " hi  hi", start_ms: 1, end_ms: 2 })).toEqual({
			role: "assistant",
			text: " hi  hi",
			startMs: 1,
			endMs: 2,
		});
	});
});