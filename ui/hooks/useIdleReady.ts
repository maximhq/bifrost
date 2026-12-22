import { useEffect, useState } from "react";

/**
 * Returns true once the browser reaches an idle callback after initial paint
 * (falling back to a short timeout when `requestIdleCallback` is unavailable).
 * Keeps non-critical shell queries off the initial HTTP/1.1 connection pool.
 */
export function useIdleReady(timeoutMs = 1500): boolean {
	const [ready, setReady] = useState(false);

	useEffect(() => {
		if (typeof window === "undefined") return;
		if (typeof window.requestIdleCallback === "function") {
			const id = window.requestIdleCallback(() => setReady(true), { timeout: timeoutMs });
			return () => window.cancelIdleCallback(id);
		}
		const id = window.setTimeout(() => setReady(true), 200);
		return () => window.clearTimeout(id);
	}, [timeoutMs]);

	return ready;
}