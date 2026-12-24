// @vitest-environment jsdom
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { WebSocketProvider, useWebSocket } from "./useWebSocket";
import { stopWebSocket } from "./useWebSocket.utils";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

class FakeWebSocket {
	static instances: FakeWebSocket[] = [];
	readyState = 0;
	sent: string[] = [];
	onopen: (() => void) | null = null;
	onclose: (() => void) | null = null;
	onerror: (() => void) | null = null;
	onmessage: ((e: { data: string }) => void) | null = null;
	constructor(public url: string) {
		FakeWebSocket.instances.push(this);
	}
	send(data: string) {
		this.sent.push(data);
	}
	close() {}
	addEventListener() {}
	removeEventListener() {}
	open() {
		this.readyState = 1;
		this.onopen?.();
	}
	drop() {
		this.readyState = 3;
		this.onclose?.();
	}
}

type Ctx = ReturnType<typeof useWebSocket>;
const seen: Ctx[] = [];

function Probe() {
	seen.push(useWebSocket());
	return null;
}

let root: Root;
let renderTick = 0;

function App({ tick }: { tick: number }): ReactNode {
	renderTick = tick;
	return (
		<WebSocketProvider>
			<Probe />
		</WebSocketProvider>
	);
}

const flush = () => act(async () => {});

describe("WebSocketProvider", () => {
	beforeEach(async () => {
		vi.useFakeTimers();
		FakeWebSocket.instances = [];
		seen.length = 0;
		vi.stubGlobal("WebSocket", FakeWebSocket);
		vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new Error("no ticket")));
		root = createRoot(document.createElement("div"));
		act(() => root.render(<App tick={0} />));
		await flush();
	});
	afterEach(() => {
		act(() => root.unmount());
		stopWebSocket();
		vi.unstubAllGlobals();
		vi.restoreAllMocks();
		vi.useRealTimers();
	});

	const last = () => seen[seen.length - 1];

	it("keeps send and the context value identity across an unrelated parent re-render", async () => {
		const before = last();
		const count = seen.length;
		act(() => root.render(<App tick={1} />));
		expect(renderTick).toBe(1);
		expect(seen.length).toBeGreaterThan(count);
		expect(last().send).toBe(before.send);
		expect(last()).toBe(before);
	});

	it("changes the context value when connection state changes", async () => {
		const before = last();
		expect(before.isConnected).toBe(false);
		act(() => FakeWebSocket.instances[0].open());
		expect(last().isConnected).toBe(true);
		expect(last()).not.toBe(before);
		expect(last().send).toBe(before.send);
	});

	it("sends on the replacement socket after the provider replaces its socket", async () => {
		const first = FakeWebSocket.instances[0];
		act(() => first.open());
		const send = last().send;
		act(() => send({ a: 1 }));
		expect(first.sent).toEqual([JSON.stringify({ a: 1 })]);

		act(() => first.drop());
		await act(async () => {
			vi.advanceTimersByTime(60_000);
		});
		await flush();
		expect(FakeWebSocket.instances).toHaveLength(2);
		const second = FakeWebSocket.instances[1];
		act(() => second.open());

		act(() => send("hello"));
		expect(second.sent).toEqual(["hello"]);
		expect(first.sent).toEqual([JSON.stringify({ a: 1 })]);
	});
});