import { useSyncExternalStore } from "react";

// How often relative times ("2 minutes ago") are recomputed.
export const RELATIVE_TIME_TICK_MS = 30_000;

let tick = 0;
let timer: ReturnType<typeof setInterval> | undefined;
const listeners = new Set<() => void>();

function subscribe(listener: () => void): () => void {
	listeners.add(listener);
	if (!timer) {
		timer = setInterval(() => {
			// A hidden tab shows nothing, so it skips the re-render; the next visible tick catches up.
			if (typeof document !== "undefined" && document.hidden) return;
			tick++;
			for (const l of listeners) l();
		}, RELATIVE_TIME_TICK_MS);
	}
	return () => {
		listeners.delete(listener);
		if (listeners.size === 0 && timer) {
			clearInterval(timer);
			timer = undefined;
		}
	};
}

const getTick = () => tick;

/**
 * Returns a counter that advances every RELATIVE_TIME_TICK_MS while the page is visible, from one
 * interval shared by every caller. Memoized cells that show relative times use it as a dependency
 * so the text stays current without re-rendering the whole table.
 */
export function useRelativeTimeTick(): number {
	return useSyncExternalStore(subscribe, getTick, getTick);
}