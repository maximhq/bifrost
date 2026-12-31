import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
	createLiveSession,
	LiveHTTPError,
	modelVideoCapability,
	transcriptFragment,
	type LiveConfig,
	type LiveHistoryMessage,
} from "./protocol";
import { historyInput, historySettings } from "./history";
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

function backendResponse(text: string) {
	return new Response(
		JSON.stringify({
			status: "completed",
			output: [
				{ type: "reasoning", summary: [{ type: "summary_text", text: "not public message output" }] },
				{ type: "message", role: "assistant", content: [{ type: "output_text", text }] },
			],
		}),
	);
}

const savedInput: LiveHistoryMessage[] = [
	{ type: "message", role: "user", content: [{ type: "input_text", text: "我叫小明 🐱" }] },
	{ type: "message", role: "assistant", content: [{ type: "output_text", text: "你好，小明。" }] },
];

describe("Live history", () => {
	it("keeps prior and new text in order and uses the official message schema", () => {
		const input = historyInput(savedInput, [
			{ role: "assistant", text: "你好", startMs: 1000, endMs: 1500 },
			{ role: "user", text: "继续", startMs: 0, endMs: 500 },
		]);
		expect(input).toEqual([
			...savedInput,
			{ type: "message", role: "user", content: [{ type: "input_text", text: "继续" }] },
			{ type: "message", role: "assistant", content: [{ type: "output_text", text: "你好" }] },
		]);
		expect(historySettings({ ...config, input, store: true })).not.toHaveProperty("virtualKey");
		expect(historySettings(config)).not.toHaveProperty("instructions");
	});

	it("bounds recent messages and UTF-8 bytes without splitting code points", () => {
		const messages: LiveHistoryMessage[] = Array.from({ length: 140 }, (_, i) => ({
			type: "message",
			role: "user",
			content: [{ type: "input_text", text: String(i) }],
		}));
		expect(historyInput(messages, [])).toEqual(messages.slice(-128));
		const input = historyInput([], [{ role: "user", text: "猫😺".repeat(2000), startMs: 0, endMs: 1 }]);
		expect(new TextEncoder().encode(input[0].content[0].text).length).toBeLessThanOrEqual(7000);
		expect(input[0].content[0].text).not.toContain("�");
		expect(input[0].content[0].text.endsWith("猫😺")).toBe(true);
	});

	it("creates a new session with exact startup text and an explicit storage setting", async () => {
		await createLiveSession({ ...config, input: savedInput, store: false }, "fake-offer", new AbortController().signal);
		expect(JSON.parse(http.mock.calls[0][1].body).session).toMatchObject({ model: config.model, input: savedInput, store: false });
	});

	it("forks using the native path, without model, input, voice or delegation overrides", async () => {
		const view = setup();
		await view.controller.start({
			...config,
			input: savedInput,
			store: true,
			forkSessionId: "live_old",
			speechEagerness: "high",
			gainDb: -3,
			pace: "Slowly",
			voice: { id: "voice_test" },
			voiceDescription: "Warm.",
		});
		expect(http.mock.calls[0][0]).toBe("/gateway/openai/v1/live/sessions/live_old/fork");
		expect(JSON.parse(http.mock.calls[0][1].body)).toEqual({ session: { store: true }, transport: { type: "webrtc", sdp: "fake-offer" } });
		expect(peer.setRemoteDescription).toHaveBeenCalledWith({ type: "answer", sdp: "fake-answer" });
		expect(peer.channel.send).not.toHaveBeenCalled();
		peer.channel.receive('{"type":"session.started","session":{"id":"live_child","store":true}}');
		expect(view.state()).toMatchObject({ id: "live_child", status: "connected", stored: true });
		peer.channel.receive('{"type":"session.closed","session":{"store":false}}');
		expect(view.state()).toMatchObject({ status: "closed", finalized: true, stored: false });
	});

	it("passes historical text to client delegation but not in the native fork body", async () => {
		http.mockImplementationOnce(
			async () =>
				new Response(JSON.stringify({ session: { id: "live_child" }, transport: { type: "webrtc", sdp: "fake-answer" } }), { status: 201 }),
		);
		http.mockImplementationOnce(async () => backendResponse("A result"));
		const view = setup();
		await view.controller.start({
			...config,
			forkSessionId: "live_old",
			input: savedInput,
			clientBackend: { provider: "gemini", model: "gemini-model" },
		});
		peer.channel.receive('{"type":"session.started","session":{"id":"live_child"}}');
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":"继续","start_ms":0,"end_ms":100}');
		view.controller.requestBackend();
		await vi.waitFor(() => expect(http).toHaveBeenCalledTimes(2));
		expect(JSON.parse(http.mock.calls[1][1].body).input).toEqual([
			{ role: "user", content: "我叫小明 🐱" },
			{ role: "assistant", content: "你好，小明。" },
			{ role: "user", content: "继续" },
		]);
		expect(JSON.parse(http.mock.calls[0][1].body).session).toEqual({ store: false });
	});
});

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

	it("pins a created custom voice to its upstream key, without changing the session body", async () => {
		await createLiveSession({ ...config, voice: { id: "voice_test" }, apiKeyID: "project-key" }, "offer", new AbortController().signal);
		expect(http.mock.calls[0][1].headers["x-bf-api-key-id"]).toBe("project-key");
		expect(JSON.parse(http.mock.calls[0][1].body).session.audio.output.voice).toEqual({ id: "voice_test" });
	});
	it("uses the provider's voice object, output gain and eagerness, with pace as instructions", async () => {
		const settings = {
			...config,
			voice: { id: "voice_test" },
			voiceDescription: "Warm, clear.",
			speechEagerness: "low" as const,
			gainDb: 0,
			pace: "A little slower",
		};
		await createLiveSession(settings, "offer", new AbortController().signal);
		expect(JSON.parse(http.mock.calls[0][1].body).session).toEqual({
			model: config.model,
			audio: { output: { voice: { id: "voice_test" }, gain_db: 0 } },
			speech_eagerness: "low",
			instructions: "Warm, clear.\n\nSpeaking pace: A little slower\n\nReply briefly.",
		});
		expect(historySettings(settings)).toMatchObject({ voice: { id: "voice_test" }, speechEagerness: "low", gainDb: 0 });
		expect(historySettings(settings)).not.toHaveProperty("voiceDescription");
		expect(historySettings(settings)).not.toHaveProperty("pace");
	});

	it("omits blank audio and instructions so the provider controls defaults", async () => {
		await createLiveSession(
			{ ...config, voice: "", instructions: " ", pace: " ", voiceDescription: "ignored" },
			"offer",
			new AbortController().signal,
		);
		expect(JSON.parse(http.mock.calls[0][1].body).session).toEqual({ model: config.model });
	});

	it("appends instructions as a session-wide event without restarting media", async () => {
		const view = setup();
		await view.controller.start(config);
		expect(view.controller.appendInstructions("Speak slower")).toBe(false);
		peer.channel.receive('{"type":"session.started","session":{"id":"live_test"}}');
		expect(view.controller.appendInstructions(" ")).toBe(false);
		expect(view.controller.appendInstructions("Speak slower")).toBe(true);
		expect(JSON.parse(peer.channel.send.mock.calls[0][0])).toEqual({
			type: "session.instructions.append",
			event_id: expect.any(String),
			delegation_id: null,
			content: "Speak slower",
		});
		expect(http).toHaveBeenCalledTimes(1);
		expect(getUserMedia).toHaveBeenCalledTimes(1);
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

	it("starts client mode without sending the selected backend model to OpenAI", async () => {
		await createLiveSession(
			{ ...config, backendModel: "gpt-6-luna", webSearch: true, clientBackend: { provider: "gemini", model: "gemini-test" } },
			"offer",
			new AbortController().signal,
		);
		const body = JSON.parse(http.mock.calls[0][1].body);
		expect(body.session.delegation).toEqual({ type: "client" });
		expect(body.session.instructions).toContain(config.instructions);
		expect(JSON.stringify(body)).not.toContain("gemini-test");
		expect(JSON.stringify(body)).not.toContain("web_search");
		expect(body.transport).toEqual({ type: "webrtc", sdp: "offer" });
	});

	it("delegates to the selected gateway provider with the transcript and matching session and delegation IDs", async () => {
		vi.useFakeTimers();
		const view = setup();
		await view.controller.start({ ...config, clientBackend: { provider: "custom-provider", model: "org/model" } });
		peer.channel.receive('{"type":"session.started","session":{"id":"provider_live_id"}}');
		// Network arrival order is not conversation order. The later turn is outside this task.
		// 网络抵达顺序不是对话顺序；后续发言不能进入此前委托的请求。
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":" question","start_ms":100,"end_ms":200}');
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":"My","start_ms":0,"end_ms":100}');
		const delegation = '{"type":"session.delegation.created","offset_ms":250,"delegation":{"id":"task_1","target":"client"}}';
		peer.channel.receive(delegation);
		peer.channel.receive(delegation);
		view.controller.requestBackend();
		peer.channel.receive('{"type":"session.delegation.created","delegation":{"id":"ignored","target":"responses"}}');
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":"later","start_ms":400,"end_ms":500}');
		http.mockResolvedValueOnce(backendResponse("A concise result."));
		expect(view.state()?.backendBusy).toBe(true);
		await vi.advanceTimersByTimeAsync(300);
		expect(http).toHaveBeenCalledTimes(2);
		const [url, request] = http.mock.calls[1];
		expect(url).toBe("/gateway/v1/responses");
		expect(request).toMatchObject({
			method: "POST",
			credentials: "omit",
			redirect: "error",
			headers: { "Content-Type": "application/json", "x-bf-vk": "sk-bf-test", "x-bf-session-id": "provider_live_id" },
		});
		expect(JSON.parse(request.body)).toMatchObject({
			model: "custom-provider/org/model",
			input: [{ role: "user", content: "My question" }],
		});
		expect(JSON.parse(peer.channel.send.mock.calls[0][0])).toEqual({
			type: "session.commentary.append",
			event_id: expect.any(String),
			delegation_id: "task_1",
			content: "A concise result.",
		});
		expect(view.state()).toMatchObject({ status: "connected", backendBusy: false, canShare: true });
		expect(peer.addTransceiver).toHaveBeenCalledTimes(1);
	});

	it("uses the manual client backend request without fabricating a Live delegation ID", async () => {
		const view = setup();
		await view.controller.start({ ...config, clientBackend: { provider: "anthropic", model: "claude-test" } });
		peer.channel.receive('{"type":"session.started"}');
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":"Explain this","start_ms":1,"end_ms":2}');
		http.mockResolvedValueOnce(backendResponse("明白了。"));
		view.controller.requestBackend();
		view.controller.requestBackend();
		await vi.waitFor(() => expect(view.state()?.backendBusy).toBe(false));
		expect(http).toHaveBeenCalledTimes(2);
		expect(JSON.parse(http.mock.calls[1][1].body).model).toBe("anthropic/claude-test");
		expect(JSON.parse(peer.channel.send.mock.calls[0][0])).toMatchObject({
			type: "session.commentary.append",
			delegation_id: null,
			content: "明白了。",
		});
	});

	it("reuses an in-flight manual backend request for an automatic delegation with the same transcript", async () => {
		vi.useFakeTimers();
		const view = setup();
		await view.controller.start({ ...config, clientBackend: { provider: "gemini", model: "gemini-test" } });
		peer.channel.receive('{"type":"session.started"}');
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":"Explain this","start_ms":1,"end_ms":2}');
		let resolve!: (response: Response) => void;
		http.mockImplementationOnce(
			() =>
				new Promise<Response>((done) => {
					resolve = done;
				}),
		);
		view.controller.requestBackend();
		const delegation = '{"type":"session.delegation.created","offset_ms":3,"delegation":{"id":"task_1","target":"client"}}';
		peer.channel.receive(delegation);
		peer.channel.receive(delegation);
		expect(view.state()?.backendBusy).toBe(true);
		expect(http).toHaveBeenCalledTimes(2);
		await vi.advanceTimersByTimeAsync(300);
		expect(http).toHaveBeenCalledTimes(2);
		resolve(backendResponse("The shared answer."));
		await vi.advanceTimersByTimeAsync(0);
		expect(view.state()?.backendBusy).toBe(false);
		expect(peer.channel.send).toHaveBeenCalledTimes(1);
		expect(JSON.parse(peer.channel.send.mock.calls[0][0])).toMatchObject({
			type: "session.commentary.append",
			delegation_id: "task_1",
			content: "The shared answer.",
		});
	});

	it("compares a manual request with the settled automatic transcript, not a partial question", async () => {
		vi.useFakeTimers();
		const view = setup();
		await view.controller.start({ ...config, clientBackend: { provider: "gemini", model: "gemini-test" } });
		peer.channel.receive('{"type":"session.started"}');
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":"What is","start_ms":0,"end_ms":100}');
		http.mockResolvedValueOnce(backendResponse("Partial answer")).mockResolvedValueOnce(backendResponse("4"));
		view.controller.requestBackend();
		peer.channel.receive('{"type":"session.delegation.created","offset_ms":500,"delegation":{"id":"task_full","target":"client"}}');
		await vi.advanceTimersByTimeAsync(100);
		expect(peer.channel.send).not.toHaveBeenCalled();
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":" 2+2?","start_ms":100,"end_ms":200}');
		await vi.advanceTimersByTimeAsync(200);
		expect(http).toHaveBeenCalledTimes(3);
		expect(JSON.parse(http.mock.calls[2][1].body).input).toEqual([{ role: "user", content: "What is 2+2?" }]);
		expect(peer.channel.send.mock.calls.map(([event]) => JSON.parse(event))).toEqual(
			expect.arrayContaining([
				expect.objectContaining({ delegation_id: null, content: "Partial answer" }),
				expect.objectContaining({ delegation_id: "task_full", content: "4" }),
			]),
		);
	});

	it("can delegate restored user history before any new speech", async () => {
		const view = setup();
		await view.controller.start({ ...config, input: savedInput, clientBackend: { provider: "gemini", model: "gemini-test" } });
		peer.channel.receive('{"type":"session.started"}');
		http.mockResolvedValueOnce(backendResponse("A result"));
		view.controller.requestBackend();
		await vi.waitFor(() => expect(http).toHaveBeenCalledTimes(2));
		expect(JSON.parse(http.mock.calls[1][1].body).input).toEqual([
			{ role: "user", content: "我叫小明 🐱" },
			{ role: "assistant", content: "你好，小明。" },
		]);
	});

	it.each([
		{ nextTranscript: false, secondId: "distinct_task" },
		{ nextTranscript: true, secondId: "new_question" },
	])("preserves separate automatic tasks ($secondId) while a manual request is pending", async ({ nextTranscript, secondId }) => {
		vi.useFakeTimers();
		const view = setup();
		await view.controller.start({ ...config, clientBackend: { provider: "gemini", model: "gemini-test" } });
		peer.channel.receive('{"type":"session.started"}');
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":"Explain this","start_ms":1,"end_ms":2}');
		let resolve!: (response: Response) => void;
		http.mockImplementationOnce(
			() =>
				new Promise<Response>((done) => {
					resolve = done;
				}),
		);
		view.controller.requestBackend();
		if (nextTranscript) {
			// The same words spoken again are a new input, not the old transcript snapshot.
			// 同一句话再次说出也属于新的输入，不能与旧字幕快照合并。
			peer.channel.receive('{"type":"session.input_transcript.delta","delta":"Explain this","start_ms":2000,"end_ms":2001}');
		} else {
			peer.channel.receive('{"type":"session.delegation.created","offset_ms":3,"delegation":{"id":"task_1","target":"client"}}');
		}
		peer.channel.receive(
			JSON.stringify({ type: "session.delegation.created", offset_ms: 2002, delegation: { id: secondId, target: "client" } }),
		);
		http.mockResolvedValueOnce(backendResponse("Separate answer."));
		await vi.advanceTimersByTimeAsync(300);
		expect(http).toHaveBeenCalledTimes(3);
		expect(view.state()?.backendBusy).toBe(true);
		expect(JSON.parse(peer.channel.send.mock.calls[0][0])).toMatchObject({ delegation_id: secondId, content: "Separate answer." });
		resolve(backendResponse("Original answer."));
		await vi.advanceTimersByTimeAsync(0);
		expect(view.state()?.backendBusy).toBe(false);
		expect(peer.channel.send).toHaveBeenCalledTimes(2);
		expect(JSON.parse(peer.channel.send.mock.calls[1][0])).toMatchObject({
			delegation_id: nextTranscript ? null : "task_1",
			content: "Original answer.",
		});
	});

	it("does not adopt a manual reply that has already been sent", async () => {
		vi.useFakeTimers();
		const view = setup();
		await view.controller.start({ ...config, clientBackend: { provider: "gemini", model: "gemini-test" } });
		peer.channel.receive('{"type":"session.started"}');
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":"Explain this","start_ms":1,"end_ms":2}');
		http.mockResolvedValueOnce(backendResponse("Manual answer")).mockResolvedValueOnce(backendResponse("Automatic answer"));
		view.controller.requestBackend();
		peer.channel.receive('{"type":"session.delegation.created","offset_ms":0,"delegation":{"id":"earlier","target":"client"}}');
		await vi.advanceTimersByTimeAsync(100);
		peer.channel.receive('{"type":"session.delegation.created","offset_ms":3,"delegation":{"id":"later","target":"client"}}');
		await vi.advanceTimersByTimeAsync(200);
		expect(peer.channel.send.mock.calls.map(([event]) => JSON.parse(event))).toContainEqual(
			expect.objectContaining({ delegation_id: null, content: "Manual answer" }),
		);
		await vi.advanceTimersByTimeAsync(100);
		expect(peer.channel.send.mock.calls.map(([event]) => JSON.parse(event))).toContainEqual(
			expect.objectContaining({ delegation_id: "later", content: "Automatic answer" }),
		);
		expect(http).toHaveBeenCalledTimes(3);
	});

	it("collects transcript deltas arriving shortly after delegation and skips a camera-only request without text", async () => {
		vi.useFakeTimers();
		const view = setup();
		await view.controller.start({ ...config, clientBackend: { provider: "gemini", model: "gemini-test" } });
		peer.channel.receive('{"type":"session.started"}');
		peer.channel.receive('{"type":"session.delegation.created","offset_ms":100,"delegation":{"id":"camera","target":"client"}}');
		await vi.advanceTimersByTimeAsync(300);
		expect(http).toHaveBeenCalledTimes(1);
		expect(JSON.parse(peer.channel.send.mock.calls[0][0])).toMatchObject({ delegation_id: "camera", type: "session.commentary.append" });
		peer.channel.receive('{"type":"session.delegation.created","offset_ms":1000,"delegation":{"id":"voice","target":"client"}}');
		await vi.advanceTimersByTimeAsync(100);
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":"Late words","start_ms":100,"end_ms":800}');
		http.mockResolvedValueOnce(backendResponse("answer"));
		await vi.advanceTimersByTimeAsync(200);
		expect(JSON.parse(http.mock.calls[1][1].body).input).toEqual([{ role: "user", content: "Late words" }]);
		expect(JSON.parse(peer.channel.send.mock.calls[1][0])).toMatchObject({ delegation_id: "voice", content: "answer" });
	});

	it("preserves the backend HTTP error while keeping the Live call connected", async () => {
		const view = setup();
		await view.controller.start({ ...config, clientBackend: { provider: "gemini", model: "gemini-test" } });
		peer.channel.receive('{"type":"session.started"}');
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":"Hello","start_ms":1,"end_ms":2}');
		const raw = '{ "error": { "message": "Forbidden", "future": 42 } }\n';
		http.mockResolvedValueOnce(new Response(raw, { status: 403 }));
		view.controller.requestBackend();
		peer.channel.receive('{"type":"session.delegation.created","delegation":{"id":"failed_task","target":"client"}}');
		await vi.waitFor(() => expect(view.state()?.backendBusy).toBe(false));
		expect(view.state()).toMatchObject({ status: "connected", issue: { code: "backend", detail: "HTTP 403\n" + raw } });
		expect(view.events).toContainEqual(expect.objectContaining({ direction: "in", raw, type: "Backend HTTP 403" }));
		expect(http).toHaveBeenCalledTimes(2);
		expect(peer.channel.send).toHaveBeenCalledTimes(1);
		expect(JSON.parse(peer.channel.send.mock.calls[0][0])).toMatchObject({ delegation_id: "failed_task" });
		expect(JSON.parse(peer.channel.send.mock.calls[0][0]).content).not.toContain("Forbidden");
	});

	it("returns long text without losing Unicode or exposing backend reasoning", async () => {
		const view = setup();
		await view.controller.start({ ...config, clientBackend: { provider: "openai", model: "gpt-test" } });
		peer.channel.receive('{"type":"session.started"}');
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":"Hello","start_ms":1,"end_ms":2}');
		const text = "测试😀 ".repeat(250);
		http.mockResolvedValueOnce(backendResponse(text));
		view.controller.requestBackend();
		await vi.waitFor(() => expect(view.state()?.backendBusy).toBe(false));
		const updates = peer.channel.send.mock.calls.map(([raw]) => JSON.parse(raw));
		expect(updates.length).toBeGreaterThan(1);
		expect(
			updates.every((update) => update.type === "session.commentary.append" && new TextEncoder().encode(update.content).length <= 480),
		).toBe(true);
		expect(updates.map((update) => update.content).join("")).toBe(text);
	});

	it("cancels a pending client backend when ending the Live session and never sends a late result", async () => {
		const view = setup();
		await view.controller.start({ ...config, clientBackend: { provider: "deepseek", model: "deepseek-test" } });
		peer.channel.receive('{"type":"session.started"}');
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":"Hello","start_ms":1,"end_ms":2}');
		let resolve!: (response: Response) => void;
		http.mockImplementationOnce(
			() =>
				new Promise<Response>((done) => {
					resolve = done;
				}),
		);
		view.controller.requestBackend();
		peer.channel.receive('{"type":"session.delegation.created","delegation":{"id":"cancelled_task","target":"client"}}');
		const signal = http.mock.calls[1][1].signal as AbortSignal;
		expect(signal.aborted).toBe(false);
		view.controller.end();
		expect(signal.aborted).toBe(true);
		expect(view.state()).toMatchObject({ status: "closing", backendBusy: false });
		resolve(backendResponse("late result"));
		await new Promise((done) => setTimeout(done, 0));
		expect(peer.channel.send.mock.calls.map(([raw]) => JSON.parse(raw))).toEqual([{ type: "session.close" }]);
		peer.channel.receive('{"type":"session.closed","usage":{"seconds":2}}');
		expect(view.state()).toMatchObject({ status: "closed", finalized: true });
	});

	it("does not send a paid backend request when the session closes during transcript settling", async () => {
		vi.useFakeTimers();
		const view = setup();
		await view.controller.start({ ...config, clientBackend: { provider: "gemini", model: "gemini-test" } });
		peer.channel.receive('{"type":"session.started"}');
		peer.channel.receive('{"type":"session.input_transcript.delta","delta":"Hello","start_ms":1,"end_ms":2}');
		peer.channel.receive('{"type":"session.delegation.created","delegation":{"id":"task_2","target":"client"}}');
		view.controller.end();
		await vi.advanceTimersByTimeAsync(300);
		expect(http).toHaveBeenCalledTimes(1);
		expect(peer.channel.send.mock.calls.map(([raw]) => JSON.parse(raw))).toEqual([{ type: "session.close" }]);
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