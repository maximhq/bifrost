import type { RefObject } from "react";

const nextFrame = () => new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));

/**
 * Resolves once every ref is attached. A lazy tab that suspended on its first render attaches
 * only after React's retry delay, so a fixed number of frames is not enough. Rejects naming the
 * refs still missing after `timeoutMs`, so an export never silently leaves a tab out.
 */
export async function waitForAttachedRefs(
	refs: Record<string, RefObject<unknown>>,
	{ timeoutMs = 5000, wait = nextFrame }: { timeoutMs?: number; wait?: () => Promise<void> } = {},
): Promise<void> {
	const deadline = Date.now() + timeoutMs;
	for (;;) {
		const missing = Object.entries(refs)
			.filter(([, ref]) => ref.current === null)
			.map(([name]) => name);
		if (missing.length === 0) return;
		if (Date.now() >= deadline) throw new Error(`dashboard tabs did not load: ${missing.join(", ")}`);
		await wait();
	}
}