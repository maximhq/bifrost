export const BOOT_SKELETON_ID = "boot-skeleton";

/**
 * Keeps index.html's loading skeleton on screen until React renders something. React mounts before
 * the first route's code has arrived and renders nothing until then, so removing the skeleton at
 * mount would leave a blank page. The observer's callback runs before the browser paints, so the
 * skeleton and the page never show together.
 */
export function removeBootSkeletonOnFirstRender(root: HTMLElement): void {
	const skeleton = document.getElementById(BOOT_SKELETON_ID);
	if (!skeleton) return;
	if (root.childElementCount > 0) {
		skeleton.remove();
		return;
	}
	const observer = new MutationObserver(() => {
		if (root.childElementCount === 0) return;
		observer.disconnect();
		skeleton.remove();
	});
	observer.observe(root, { childList: true });
}