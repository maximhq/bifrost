declare global {
	interface Window {
		// Set by the script in index.html: GET requests it started, by URL path and query.
		__bifrostBootRequests?: Record<string, BootRequest>;
	}
}

interface BootRequest {
	response: Promise<Response>;
	controller: AbortController;
}

/**
 * fetchWithBootRequests is the API layer's fetch. index.html starts the first page's requests before
 * any script loads, because behind the page's scripts they would wait for a free connection. The first
 * matching GET takes that response, whatever its status, and every later call goes to the network.
 */
export async function fetchWithBootRequests(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
	const pending = typeof window === "undefined" ? undefined : window.__bifrostBootRequests;
	if (!pending) return fetch(input, init);

	const request = new Request(input, init);
	if (request.method !== "GET") {
		// A write can change what the started requests read.
		delete window.__bifrostBootRequests;
		return fetch(request);
	}
	const { pathname, search } = new URL(request.url);
	const started = pending[pathname + search];
	// index.html sends no X-Bifrost-* header, so a request that carries one (a temp token, view-as) reads as someone else.
	if (!started || [...request.headers.keys()].some((name) => name.startsWith("x-bifrost-"))) return fetch(request);

	delete pending[pathname + search];
	// Cancelling the caller's request cancels the started one, while it waits for the answer or reads its body.
	const abort = () => started.controller.abort(request.signal.reason);
	if (request.signal.aborted) {
		abort();
		// Aborting cannot take back an answer that has already arrived.
		throw request.signal.reason;
	}
	request.signal.addEventListener("abort", abort, { once: true });
	// After a cancellation this rejects at once, because the request's signal is already aborted.
	return started.response.catch(() => fetch(request));
}