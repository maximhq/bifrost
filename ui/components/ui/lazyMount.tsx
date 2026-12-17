import { Suspense, type ReactNode, useEffect, useRef, useState } from "react";

/**
 * Latches true on the first render where `open` is true and stays true
 * thereafter so a lazy Sheet or Dialog remains mounted for its Radix close
 * animation once opened.
 */
export function useHasOpened(open: boolean): boolean {
	const [hasOpened, setHasOpened] = useState(open);
	if (open && !hasOpened) {
		setHasOpened(true);
	}
	return hasOpened;
}

interface LazyMountProps {
	/** Whether the lazy overlay or panel is currently open. */
	open: boolean;
	/** Keep children mounted after first open so close animations finish cleanly. Defaults to true. */
	keepMounted?: boolean;
	fallback?: ReactNode;
	children: ReactNode;
}

/**
 * Defers mounting lazy children until `open` is first true, then wraps them in
 * a Suspense boundary. Keeps children mounted after first open by default so
 * Radix Sheet/Dialog close animations work without flicker.
 */
export function LazyMount({ open, keepMounted = true, fallback = null, children }: LazyMountProps) {
	const hasOpened = useHasOpened(open);
	if (keepMounted ? !hasOpened : !open) {
		return null;
	}
	return <Suspense fallback={fallback}>{children}</Suspense>;
}
/** How long after a page mounts its overlay chunks start loading, so the page's own requests go first. */
export const PREFETCH_WHEN_IDLE_DELAY_MS = 2000;

const prefetched = new WeakSet<() => Promise<unknown>>();

/**
 * Loads the given chunks once the page has been up a while and the browser is idle, so an
 * overlay opened by a tap (which fires no hover or focus prefetch) opens without waiting for its
 * code. Each loader runs at most once per session; a failed load is ignored, and the open that
 * needs the chunk retries it.
 */
export function usePrefetchWhenIdle(...loaders: Array<() => Promise<unknown>>): void {
	const loadersRef = useRef(loaders);
	loadersRef.current = loaders;
	useEffect(() => {
		let idleId: number | undefined;
		const run = () => {
			for (const load of loadersRef.current) {
				if (prefetched.has(load)) continue;
				prefetched.add(load);
				load().catch(() => prefetched.delete(load));
			}
		};
		const timer = window.setTimeout(() => {
			if (typeof window.requestIdleCallback === "function") {
				idleId = window.requestIdleCallback(run, { timeout: PREFETCH_WHEN_IDLE_DELAY_MS });
			} else {
				run();
			}
		}, PREFETCH_WHEN_IDLE_DELAY_MS);
		return () => {
			window.clearTimeout(timer);
			if (idleId !== undefined && typeof window.cancelIdleCallback === "function") window.cancelIdleCallback(idleId);
		};
	}, []);
}