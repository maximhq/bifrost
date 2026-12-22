import { afterEach, describe, expect, it, vi } from "vitest";
import { fetchLatestRelease } from "./configApi";

afterEach(() => {
	vi.useRealTimers();
	vi.unstubAllGlobals();
	vi.restoreAllMocks();
});

describe("fetchLatestRelease", () => {
	it("normalizes release fields from a successful response", async () => {
		const fetchMock = vi.fn().mockResolvedValue(
			new Response(JSON.stringify({ tag: "v2.1.0", changelog_url: "https://getbifrost.ai/changelog/v2.1.0" }), {
				status: 200,
				headers: { "Content-Type": "application/json" },
			}),
		);
		vi.stubGlobal("fetch", fetchMock);

		const result = await fetchLatestRelease();
		expect(result).toEqual({
			data: { name: "v2.1.0", changelogUrl: "https://getbifrost.ai/changelog/v2.1.0" },
		});
		expect(fetchMock).toHaveBeenCalledWith(
			"https://getbifrost.ai/latest-release",
			expect.objectContaining({ headers: { Accept: "application/json" } }),
		);
	});

	it("returns TIMEOUT_ERROR and aborts the fetch when the request exceeds the timeout", async () => {
		vi.useFakeTimers();
		vi.spyOn(console, "warn").mockImplementation(() => {});

		vi.stubGlobal(
			"fetch",
			vi.fn((_url: string, init?: RequestInit) => {
				return new Promise((_resolve, reject) => {
					init?.signal?.addEventListener("abort", () => {
						reject(new DOMException("Aborted", "AbortError"));
					});
				});
			}),
		);

		const pending = fetchLatestRelease(undefined, 3000);
		await vi.advanceTimersByTimeAsync(3000);
		const result = await pending;

		expect(result).toMatchObject({
			error: {
				status: "TIMEOUT_ERROR",
				error: "Request timeout",
			},
		});
	});

	it("returns FETCH_ERROR (not TIMEOUT_ERROR) when aborted by the caller signal", async () => {
		vi.spyOn(console, "error").mockImplementation(() => {});
		const caller = new AbortController();

		vi.stubGlobal(
			"fetch",
			vi.fn((_url: string, init?: RequestInit) => {
				return new Promise((_resolve, reject) => {
					const onAbort = () => reject(new DOMException("Aborted", "AbortError"));
					if (init?.signal?.aborted) onAbort();
					else init?.signal?.addEventListener("abort", onAbort);
				});
			}),
		);

		const pending = fetchLatestRelease(caller.signal, 3000);
		caller.abort();
		const result = await pending;

		expect(result).toMatchObject({
			error: {
				status: "FETCH_ERROR",
			},
		});
	});

	it("returns FETCH_ERROR for non-2xx HTTP status codes", async () => {
		vi.spyOn(console, "error").mockImplementation(() => {});
		vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("server error", { status: 503 })));

		const result = await fetchLatestRelease();
		expect(result).toMatchObject({
			error: {
				status: "FETCH_ERROR",
			},
		});
	});
});