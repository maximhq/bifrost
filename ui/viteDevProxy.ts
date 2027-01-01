import type { IncomingMessage } from "node:http";
import type { ProxyOptions } from "vite";

/**
 * The Vite dev server's proxy table. The dashboard calls the Go server on its own origin through
 * it, and the gateway accepts a cookie-authenticated write or WebSocket upgrade only from its own
 * origin: Sec-Fetch-Site same-origin, or an Origin whose host matches the Host it receives.
 * Browsers send no Sec-Fetch-Site on WebSocket upgrades, so every entry keeps the page's Host
 * (changeOrigin: false) and Origin and Host agree. Go builds its same-origin check and URLs such as
 * OAuth callback addresses from the Host it receives, so in development those name this server
 * (localhost:3000); that works because this server proxies /api/ to the gateway.
 *
 * Each key matches only what the UI calls. In development Go sends any path it does not serve
 * back to this server, so a proxied path Go does not answer would bounce between the two.
 */
export function devServerProxy(port: string): Record<string, ProxyOptions> {
	return {
		"/api/": {
			target: `http://localhost:${port}`,
			changeOrigin: false,
		},
		// Live session signaling is same-origin in development too; media follows the negotiated ICE path.
		// 开发环境也使用同源会话信令，媒体则沿协商后的 ICE 路径传输。
		"^/openai/v1/live/sessions(?:/[^/]+/fork)?$": {
			target: `http://localhost:${port}`,
			changeOrigin: false,
			bypass: (req: IncomingMessage) => (req.method === "POST" ? undefined : req.url),
		},
		// The Bifrost directory and official create/delete routes are distinct.
		// 网关目录与官方创建/删除路由分别代理。
		"^/bifrost/live/voices$": {
			target: `http://localhost:${port}`,
			changeOrigin: false,
			bypass: (req: IncomingMessage) => (req.method === "GET" || req.method === "POST" ? undefined : req.url),
		},
		"^/openai/v1/audio/voices$": {
			target: `http://localhost:${port}`,
			changeOrigin: false,
			bypass: (req: IncomingMessage) => (req.method === "POST" ? undefined : req.url),
		},
		"^/openai/v1/audio/voices/[^/]+$": {
			target: `http://localhost:${port}`,
			changeOrigin: false,
			bypass: (req: IncomingMessage) => (req.method === "DELETE" ? undefined : req.url),
		},
		// Client Delegation invokes the same-origin gateway's normal inference route.
		// 客户端委托调用同源网关已有推理接口。
		"^/v1/responses$": {
			target: `http://localhost:${port}`,
			changeOrigin: false,
			bypass: (req: IncomingMessage) => (req.method === "POST" ? undefined : req.url),
		},
		// The device sign-in page posts the user code here (app/oauth/device/page.tsx); a GET is a
		// page navigation and stays on Vite.
		"^/oauth2/device/verify$": {
			target: `http://localhost:${port}`,
			changeOrigin: false,
			bypass: (req: IncomingMessage) => (req.method === "POST" ? undefined : req.url),
		},
		// The dashboard WebSocket (hooks/useWebSocket.tsx), with its one-time ticket or bare for the
		// cookie fallback. A ticket is hex, or base64url.base64url when the gateway signs it with an
		// encryption key (WSTicketStore.issueSigned); the gateway validates it.
		"^/ws(?:\\?ticket=[A-Za-z0-9_.-]+)?$": {
			target: `ws://localhost:${port}`,
			changeOrigin: false,
			ws: true,
		},
	};
}