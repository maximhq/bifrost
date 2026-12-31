import { stripBasePath, withBasePath } from "@/lib/utils/basePath";

function isLiveDocument(pathname: string): boolean {
	const path = stripBasePath(pathname);
	return path === "/workspace/live" || path === "/workspace/live/";
}

// Permissions-Policy belongs to the HTML document, not a SPA route. Crossing
// the Live boundary requires a fresh document both on entry and on exit.
// 页面权限策略属于 HTML 文档而非 SPA 路由，因此进入和离开 Live 都必须重新加载文档。
// Skip speculative router preloads; a hover must never navigate the browser.
// 跳过路由预加载，鼠标悬停不能触发跳转。
export function liveDocumentNavigation(documentPath: string, destinationHref: string, preload: boolean): string | undefined {
	if (preload || typeof window === "undefined") return;
	const destination = new URL(destinationHref, window.location.origin);
	if (isLiveDocument(documentPath) === isLiveDocument(destination.pathname)) return;
	return withBasePath(stripBasePath(destination.pathname)) + destination.search + destination.hash;
}
