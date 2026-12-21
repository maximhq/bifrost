import type { ListModelsResponse } from "@/lib/store/apis/providersApi";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, describe, expect, test, vi } from "vitest";
import { useDecisionModelListing } from "./useDecisionModelListing";

const mocks = vi.hoisted(() => ({
	// Stands in for the models read: called with the query argument and options, answers with the query's state.
	models: vi.fn(),
}));

vi.mock("@/lib/store/apis/providersApi", async (importOriginal) => ({
	...(await importOriginal<typeof import("@/lib/store/apis/providersApi")>()),
	useGetModelsQuery: (arg: unknown, options: unknown) => mocks.models(arg, options),
}));

// readHook runs the hook through one render and returns what it gave.
function readHook() {
	let value: ReturnType<typeof useDecisionModelListing> | undefined;
	const Probe = () => {
		value = useDecisionModelListing();
		return null;
	};
	renderToStaticMarkup(createElement(Probe));
	if (!value) throw new Error("the hook did not run");
	return value;
}

const listed: ListModelsResponse = {
	models: [
		{ name: "gemini-decision-2", provider: "vertex" },
		{ name: "gpt-6-luna", provider: "openai" },
	],
	total: 2,
};

describe("useDecisionModelListing", () => {
	beforeEach(() => mocks.models.mockReset());

	test("asks for every decision model, again on each mount", () => {
		mocks.models.mockReturnValue({ data: listed, isError: false });
		readHook();
		expect(mocks.models).toHaveBeenCalledWith({ decisions: true, limit: 0 }, { refetchOnMountOrArgChange: true });
	});

	test("is ready with the listing grouped by provider once it arrives", () => {
		mocks.models.mockReturnValue({ data: listed, isError: false });
		const { listing, ready } = readHook();
		expect(ready).toBe(true);
		expect(listing.get("vertex")).toEqual(["gemini-decision-2"]);
		expect(listing.get("openai")).toEqual(["gpt-6-luna"]);
	});

	test("is not ready before the first listing arrives", () => {
		mocks.models.mockReturnValue({ data: undefined, isError: false });
		const { listing, ready } = readHook();
		expect(ready).toBe(false);
		expect(listing.size).toBe(0);
	});

	test("is not ready when the latest request failed, even with an earlier listing kept", () => {
		// RTK Query keeps the last good data when a refetch fails.
		mocks.models.mockReturnValue({ data: listed, isError: true });
		expect(readHook().ready).toBe(false);
	});

	test("is not ready while a refetch is in flight, even with an earlier listing kept", () => {
		// RTK Query keeps the last good data while it refetches, as it does on every mount here.
		mocks.models.mockReturnValue({ data: listed, isError: false, isFetching: true });
		const { listing, ready } = readHook();
		expect(ready).toBe(false);
		// The earlier listing still decides which providers the picker offers meanwhile.
		expect(listing.get("vertex")).toEqual(["gemini-decision-2"]);
	});
});