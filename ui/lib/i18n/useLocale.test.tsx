// @vitest-environment jsdom
import { act, createElement } from "react";
import { createRoot } from "react-dom/client";
import { renderToStaticMarkup } from "react-dom/server";
import { I18nextProvider, useTranslation } from "react-i18next";
import { afterEach, describe, expect, it, vi } from "vitest";

import i18n, { changeLocale } from "./index";
import { loadCatalog } from "./resources";
import { useLocale } from "./useLocale";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function Probe() {
	return createElement("span", null, useLocale());
}

afterEach(() => {
	vi.doUnmock("./resources");
	vi.resetModules();
});

describe("useLocale", () => {
	it("returns the active language", async () => {
		i18n.addResourceBundle("ja", "common", await loadCatalog("ja", "common"));
		await changeLocale("ja");
		expect(renderToStaticMarkup(createElement(Probe))).toBe("<span>ja</span>");
		await changeLocale("en");
		expect(renderToStaticMarkup(createElement(Probe))).toBe("<span>en</span>");
	});

	it("re-renders mounted components when a second section chunk merges into a partly loaded namespace", async () => {
		vi.resetModules();
		const fetched: string[] = [];
		vi.doMock("./resources", async (importOriginal) => {
			const actual = await importOriginal<typeof import("./resources")>();
			return {
				...actual,
				loadCatalogChunk: (lang: string, ns: string, chunk: string) => {
					fetched.push(`${lang}/${ns}/${chunk}`);
					return actual.loadCatalogChunk(lang, ns, chunk);
				},
			};
		});

		const { default: freshI18n, ensureNamespaces, i18nReady } = await import("./index");
		await i18nReady;
		await ensureNamespaces(["models/modelCatalog"]);

		function ModelsProbe() {
			const { t } = useTranslation("models");
			return createElement("div", null, `${t("modelCatalog.title")}|${t("providers.title")}`);
		}

		const container = document.createElement("div");
		document.body.appendChild(container);
		const root = createRoot(container);
		try {
			await act(async () => {
				root.render(createElement(I18nextProvider, { i18n: freshI18n }, createElement(ModelsProbe)));
			});
			// Mounting with a partial namespace must not pull the rest of the namespace automatically.
			expect(fetched).toEqual(["en/models/core"]);
			expect(container.textContent).toContain("|providers.title");

			await act(async () => {
				await ensureNamespaces(["models/providers"]);
			});
			expect(fetched).toEqual(["en/models/core", "en/models/providers"]);
			expect(container.textContent).not.toContain("providers.title");
			expect(container.textContent).not.toContain("modelCatalog.title");
		} finally {
			await act(async () => {
				root.unmount();
			});
			container.remove();
		}
	});
});