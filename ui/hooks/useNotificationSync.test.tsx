// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const dispatch = vi.fn();
const pruneExpiredNotifications = vi.fn(() => ({ type: "prune" }));

vi.mock("@/hooks/useWebSocket", () => ({ useWebSocket: () => ({ subscribe: () => () => {} }) }));
vi.mock("@/lib/store", () => ({
	addNotification: vi.fn(),
	hydrateNotificationPreferences: vi.fn(() => ({ type: "hydrate" })),
	pruneExpiredNotifications: () => pruneExpiredNotifications(),
	selectNotificationPreferences: vi.fn(),
	setNotifications: vi.fn(),
	useAppDispatch: () => dispatch,
	useAppSelector: () => ({ scope: "other" }),
	useGetNotificationsQuery: () => ({ data: undefined }),
}));
vi.mock("@/lib/notifications/preferences", () => ({
	readNotificationPreferences: () => ({}),
	writeNotificationPreferences: vi.fn(),
}));
vi.mock("@enterprise/lib/store/utils/tokenManager", () => ({ getUserInfo: () => ({}) }));

import { useNotificationSync } from "./useNotificationSync";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function Probe() {
	useNotificationSync();
	return null;
}

let hidden = false;
let root: Root;

function setHidden(value: boolean) {
	hidden = value;
	document.dispatchEvent(new Event("visibilitychange"));
}

function mount() {
	root = createRoot(document.createElement("div"));
	act(() => root.render(<Probe />));
}

describe("useNotificationSync expiry pruning", () => {
	beforeEach(() => {
		vi.useFakeTimers();
		hidden = false;
		Object.defineProperty(document, "hidden", { configurable: true, get: () => hidden });
		dispatch.mockClear();
		pruneExpiredNotifications.mockClear();
	});
	afterEach(() => {
		vi.restoreAllMocks();
		vi.useRealTimers();
	});

	it("prunes on an interval while visible", () => {
		mount();
		expect(pruneExpiredNotifications).not.toHaveBeenCalled();
		act(() => {
			vi.advanceTimersByTime(60_000);
		});
		expect(pruneExpiredNotifications).toHaveBeenCalledTimes(1);
		act(() => root.unmount());
	});

	it("creates no interval when mounted hidden", () => {
		hidden = true;
		const setIntervalSpy = vi.spyOn(globalThis, "setInterval");
		mount();
		expect(setIntervalSpy).not.toHaveBeenCalled();
		act(() => {
			vi.advanceTimersByTime(180_000);
		});
		expect(pruneExpiredNotifications).not.toHaveBeenCalled();
		act(() => root.unmount());
	});

	it("prunes immediately and restarts the interval when the document becomes visible", () => {
		hidden = true;
		mount();
		act(() => setHidden(false));
		expect(pruneExpiredNotifications).toHaveBeenCalledTimes(1);
		act(() => {
			vi.advanceTimersByTime(60_000);
		});
		expect(pruneExpiredNotifications).toHaveBeenCalledTimes(2);
		act(() => root.unmount());
	});

	it("stops the interval when the document becomes hidden", () => {
		mount();
		act(() => setHidden(true));
		pruneExpiredNotifications.mockClear();
		act(() => {
			vi.advanceTimersByTime(180_000);
		});
		expect(pruneExpiredNotifications).not.toHaveBeenCalled();
		act(() => root.unmount());
	});

	it("clears the interval and removes the listener on unmount", () => {
		const removeSpy = vi.spyOn(document, "removeEventListener");
		mount();
		act(() => root.unmount());
		expect(removeSpy).toHaveBeenCalledWith("visibilitychange", expect.any(Function));
		pruneExpiredNotifications.mockClear();
		act(() => {
			vi.advanceTimersByTime(180_000);
			setHidden(false);
		});
		expect(pruneExpiredNotifications).not.toHaveBeenCalled();
		expect(vi.getTimerCount()).toBe(0);
	});
});