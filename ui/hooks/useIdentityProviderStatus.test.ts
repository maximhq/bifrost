import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, describe, expect, test, vi } from "vitest";
import { useIdentityProviderStatus } from "./useIdentityProviderStatus";

const mocks = vi.hoisted(() => ({
	enterprise: true,
	canViewProvisioning: true,
	providers: undefined as { name?: string; enabled?: boolean }[] | undefined,
	failed: false,
	// Records the skip option each lookup was made with.
	skips: [] as boolean[],
}));

vi.mock("@/lib/constants/config", async (importOriginal) => ({
	...(await importOriginal<typeof import("@/lib/constants/config")>()),
	get IS_ENTERPRISE() {
		return mocks.enterprise;
	},
}));

vi.mock("@enterprise/lib", async (importOriginal) => ({
	...(await importOriginal<typeof import("@enterprise/lib")>()),
	useRbac: () => mocks.canViewProvisioning,
}));

vi.mock("@enterprise/lib/store/apis/scimApi", async (importOriginal) => ({
	...(await importOriginal<typeof import("@enterprise/lib/store/apis/scimApi")>()),
	useGetSCIMProvidersQuery: (_arg: unknown, options: { skip: boolean }) => {
		mocks.skips.push(options.skip);
		// RTK Query keeps the last answer when a lookup is later skipped.
		return { data: mocks.providers, isError: mocks.failed };
	},
}));

function readStatus(options?: { skip?: boolean }) {
	let value: ReturnType<typeof useIdentityProviderStatus> | undefined;
	const Probe = () => {
		value = useIdentityProviderStatus(options);
		return null;
	};
	renderToStaticMarkup(createElement(Probe));
	if (!value) throw new Error("the hook did not run");
	return value;
}

const none = { idpConfigured: false, isEntraIdp: false, idpStatusPending: false, idpStatusFailed: false };

describe("useIdentityProviderStatus", () => {
	beforeEach(() => {
		mocks.enterprise = true;
		mocks.canViewProvisioning = true;
		mocks.providers = [{ name: "okta", enabled: true }];
		mocks.skips = [];
		mocks.failed = false;
	});

	test("reports an enabled provider", () => {
		expect(readStatus()).toEqual({ idpConfigured: true, isEntraIdp: false, idpStatusPending: false, idpStatusFailed: false });
		expect(mocks.skips).toEqual([false]);
	});

	test("recognises Entra by any of its provider names", () => {
		for (const name of ["entra", "Azure", "AZUREAD"]) {
			mocks.providers = [{ name, enabled: true }];
			expect(readStatus().isEntraIdp).toBe(true);
		}
	});

	test("ignores disabled providers", () => {
		mocks.providers = [{ name: "entra", enabled: false }];
		expect(readStatus()).toEqual(none);
	});

	test("is pending while a lookup that runs has not answered", () => {
		mocks.providers = undefined;
		expect(readStatus()).toEqual({ ...none, idpStatusPending: true });
	});

	test("reports a failed lookup apart from an answer with no provider", () => {
		mocks.providers = undefined;
		mocks.failed = true;
		expect(readStatus()).toEqual({ ...none, idpStatusFailed: true });
	});

	test("skips the lookup and reports none when skipped, on OSS, or without UserProvisioning:View", () => {
		const cases: [string, () => void, { skip?: boolean }?][] = [
			["skip", () => {}, { skip: true }],
			["oss", () => (mocks.enterprise = false)],
			["no access", () => (mocks.canViewProvisioning = false)],
		];
		for (const [name, arrange, options] of cases) {
			mocks.skips = [];
			arrange();
			expect(readStatus(options), name).toEqual(none);
			expect(mocks.skips, name).toEqual([true]);
			mocks.enterprise = true;
			mocks.canViewProvisioning = true;
		}
	});
});