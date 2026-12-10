/**
 * Port and URL utility - single source of truth for Bifrost backend connectivity
 *
 * This utility handles:
 * - Development vs Production environment detection
 * - Dynamic port resolution
 * - URL generation for API calls and WebSocket connections (always the page's own origin;
 *   the Vite dev server proxies them in development)
 * - Automatic protocol detection (http/https, ws/wss)
 * - The server.base_path prefix (see ./basePath)
 */

import { getBasePath } from "./basePath";

interface PortConfig {
	port: string;
	isDevelopment: boolean;
	baseUrl: string;
	wsUrl: string;
	host: string;
}

/**
 * Gets the current port configuration based on environment
 */
function getPortConfig(): PortConfig {
	const isDevelopment = process.env.NODE_ENV === "development";

	if (isDevelopment) {
		// Development mode: the Vite dev server runs on a different port than the Go server.
		// These values describe the Go server for example snippets only; API and WebSocket
		// calls go through the Vite proxy on the page's own origin.
		const port = process.env.BIFROST_PORT || "8080";
		return {
			port,
			isDevelopment: true,
			baseUrl: `http://localhost:${port}`,
			wsUrl: `ws://localhost:${port}`,
			host: `localhost:${port}`,
		};
	} else {
		// Production mode: UI is served by the same Go server
		// Use current window location for automatic port detection
		if (typeof window !== "undefined") {
			const protocol = window.location.protocol === "https:" ? "https:" : "http:";
			const wsProtocol = window.location.protocol === "https:" ? "wss:" : "ws:";

			return {
				port: window.location.port || (window.location.protocol === "https:" ? "443" : "80"),
				isDevelopment: false,
				baseUrl: `${protocol}//${window.location.host}`,
				wsUrl: `${wsProtocol}//${window.location.host}`,
				host: window.location.host,
			};
		} else {
			// Server-side rendering fallback - use relative URLs
			return {
				port: "unknown",
				isDevelopment: false,
				baseUrl: "",
				wsUrl: "",
				host: "",
			};
		}
	}
}

/**
 * Get the current port number as a string
 */
export function getPort(): string {
	return getPortConfig().port;
}

/**
 * Get the base URL for API calls: always relative to the page, under the base path. In
 * development the Vite dev server proxies /api to the Go server, so the browser sends the
 * call to the page's own origin. The gateway refuses cookie-authenticated writes from any
 * other origin, including another localhost port.
 */
export function getApiBaseUrl(): string {
	return `${getBasePath()}/api`;
}

/**
 * Get the WebSocket URL for real-time connections, on the page's own origin (the Vite dev
 * server proxies /ws in development).
 */
export function getWebSocketUrl(path: string = ""): string {
	const cleanPath = path.startsWith("/") ? path : `/${path}`;
	if (typeof window === "undefined") {
		return `${getPortConfig().wsUrl}${getBasePath()}${cleanPath}`;
	}
	const wsProtocol = window.location.protocol === "https:" ? "wss:" : "ws:";
	return `${wsProtocol}//${window.location.host}${getBasePath()}${cleanPath}`;
}

/**
 * Get the full base URL (for example code snippets)
 */
export function getExampleBaseUrl(): string {
	return `${getPortConfig().baseUrl}${getBasePath()}`;
}

/**
 * Get the host (hostname:port) for example code
 */
export function getExampleHost(): string {
	return getPortConfig().host;
}

/**
 * Check if we're in development mode
 */
export function isDevelopmentMode(): boolean {
	return getPortConfig().isDevelopment;
}

/**
 * Generate a URL for a specific endpoint, relative to the page and under the base path. In
 * development the Vite dev server proxies these paths (/api, /oauth2, /ws) to the Go server.
 */
export function getEndpointUrl(endpoint: string): string {
	const cleanEndpoint = endpoint.startsWith("/") ? endpoint : `/${endpoint}`;
	return `${getBasePath()}${cleanEndpoint}`;
}