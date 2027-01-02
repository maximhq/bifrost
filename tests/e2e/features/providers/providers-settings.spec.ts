import { expect, test } from "../../core/fixtures/base.fixture";
import type { Locator, Page } from "@playwright/test";
import { createHTTPClientData } from "../mcp-registry/mcp-registry.data";

// All describes below mutate config fields on the same shared singleton
// "openai" provider row (concurrency, buffer size, timeouts, proxy/network
// settings, governance budgets, debugging toggles). They must stay serialized
// relative to each other regardless of which Playwright project/worker runs
// this file, hence the explicit serial mode here instead of relying on
// file placement.
test.describe("Provider Settings", () => {
  test.describe.configure({ mode: "serial" });

  test.describe("Provider Configuration", () => {
    test.beforeEach(async ({ providersPage }) => {
      await providersPage.goto();
    });

    test("should view provider configuration", async ({ providersPage }) => {
      // Select OpenAI provider
      await providersPage.selectProvider("openai");

      // Should see the provider's key table
      await expect(providersPage.keysTable).toBeVisible();

      // Should see the add key button
      await expect(providersPage.addKeyBtn).toBeVisible();
    });

    test("should show provider models list", async ({ providersPage }) => {
      // Select OpenAI provider
      await providersPage.selectProvider("openai");

      // Models section should be visible for selected provider
      const modelsSection = providersPage.page.getByText(/Models/i).first();
      await expect(modelsSection).toBeVisible();
    });
  });

  test.describe("Performance Tuning", () => {
    test.beforeEach(async ({ providersPage }) => {
      await providersPage.goto();
      await providersPage.selectProvider("openai");
    });

    test("should display performance tuning tab", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("performance");

      // Should see concurrency and buffer size inputs
      await expect(providerSettingsPage.getConcurrencyInput()).toBeVisible();
      await expect(providerSettingsPage.getBufferSizeInput()).toBeVisible();
    });

    test("should display raw request/response toggles", async ({
      providerSettingsPage,
    }) => {
      await providerSettingsPage.selectConfigTab("debugging");

      // Should see raw request and response toggles (Debugging tab labels)
      const rawRequestLabel = providerSettingsPage.page.getByText(
        "Send Back Raw Request",
      );
      const rawResponseLabel = providerSettingsPage.page.getByText(
        "Send Back Raw Response",
      );

      await expect(rawRequestLabel).toBeVisible();
      await expect(rawResponseLabel).toBeVisible();
    });

    test("should update concurrency value", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("performance");

      const concurrencyInput = providerSettingsPage.getConcurrencyInput();
      const originalValue = await concurrencyInput.inputValue();

      // Use a small value that is always <= buffer size
      const newValue = "5";

      await providerSettingsPage.fillNumberInput(concurrencyInput, newValue);

      // Verify value changed
      const currentValue = await concurrencyInput.inputValue();
      expect(currentValue).toBe(newValue);
      // Blur the input
      await concurrencyInput.blur();
      // No validation error should appear
      await expect(
        providerSettingsPage.page.getByText("Concurrency must be a number"),
      ).not.toBeVisible();
      await expect(
        providerSettingsPage.page.getByText("Concurrency must be greater than 0"),
      ).not.toBeVisible();
      await expect(
        providerSettingsPage.page.getByText(
          "Concurrency must be less than or equal to buffer size",
        ),
      ).not.toBeVisible();

      // Save and verify success
      const saveBtn = providerSettingsPage.getConfigSaveBtn("performance");
      await expect(saveBtn).toBeEnabled();
      await providerSettingsPage.savePerformanceConfig();

      // Verify value persisted after save (reload would be ideal but we restore instead)
      const afterSaveValue = await concurrencyInput.inputValue();
      expect(afterSaveValue).toBe(newValue);

      // Restore original value
      await providerSettingsPage.fillNumberInput(concurrencyInput, originalValue);
      // Blur the input
      await concurrencyInput.blur();
      await providerSettingsPage.savePerformanceConfig();
    });

    test("should update buffer size value", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("performance");

      const bufferSizeInput = providerSettingsPage.getBufferSizeInput();
      const originalValue = await bufferSizeInput.inputValue();

      // Use a large value that is always >= concurrency
      const newValue = "6000";

      await providerSettingsPage.fillNumberInput(bufferSizeInput, newValue);

      // Verify value changed
      const currentValue = await bufferSizeInput.inputValue();
      expect(currentValue).toBe(newValue);

      // Blur the input
      await bufferSizeInput.blur();

      // No validation error should appear
      await expect(
        providerSettingsPage.page.getByText("Buffer size must be a number"),
      ).not.toBeVisible();
      await expect(
        providerSettingsPage.page.getByText("Buffer size must be greater than 0"),
      ).not.toBeVisible();
      await expect(
        providerSettingsPage.page.getByText(
          "Concurrency must be less than or equal to buffer size",
        ),
      ).not.toBeVisible();

      // Save and verify success
      const saveBtn = providerSettingsPage.getConfigSaveBtn("performance");
      await expect(saveBtn).toBeEnabled();
      await providerSettingsPage.savePerformanceConfig();

      // Restore original value
      await providerSettingsPage.fillNumberInput(bufferSizeInput, originalValue);
      // Blur the input
      await bufferSizeInput.blur();
      await providerSettingsPage.savePerformanceConfig();
    });

    test("should toggle and save raw request/response", async ({
      providerSettingsPage,
    }) => {
      await providerSettingsPage.selectConfigTab("debugging");

      const rawRequestSwitch = providerSettingsPage.getRawRequestSwitch();
      const rawResponseSwitch = providerSettingsPage.getRawResponseSwitch();

      // Capture original states
      const originalRawRequest =
        (await rawRequestSwitch.getAttribute("data-state")) === "checked";
      const originalRawResponse =
        (await rawResponseSwitch.getAttribute("data-state")) === "checked";

      // Toggle both switches
      await rawRequestSwitch.click();
      await rawResponseSwitch.click();

      // Save and verify success
      const saveBtn = providerSettingsPage.getConfigSaveBtn("debugging");
      await expect(saveBtn).toBeEnabled();
      await providerSettingsPage.saveDebuggingConfig();

      // Restore original states
      const currentRawRequest =
        (await rawRequestSwitch.getAttribute("data-state")) === "checked";
      const currentRawResponse =
        (await rawResponseSwitch.getAttribute("data-state")) === "checked";

      if (currentRawRequest !== originalRawRequest) {
        await rawRequestSwitch.click();
      }
      if (currentRawResponse !== originalRawResponse) {
        await rawResponseSwitch.click();
      }

      await providerSettingsPage.saveDebuggingConfig();
    });
  });

  test.describe("Proxy Configuration", () => {
    test.beforeEach(async ({ providersPage }) => {
      await providersPage.goto();
      await providersPage.selectProvider("openai");
    });

    test("should display proxy config tab", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("proxy");

      // Should see proxy type selector
      const proxyTypeLabel = providerSettingsPage.page.getByText("Proxy Type");
      await expect(proxyTypeLabel).toBeVisible();
    });

    test("should show proxy type options", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("proxy");

      // Open the proxy type dropdown
      const proxySelect = providerSettingsPage.getProxyTypeSelect();
      await proxySelect.click();

      // Should see HTTP, SOCKS5, Environment options
      await expect(
        providerSettingsPage.page.getByRole("option", { name: /HTTP/i }),
      ).toBeVisible();
      await expect(
        providerSettingsPage.page.getByRole("option", { name: /SOCKS5/i }),
      ).toBeVisible();
      await expect(
        providerSettingsPage.page.getByRole("option", { name: /Environment/i }),
      ).toBeVisible();

      // Close dropdown
      await providerSettingsPage.page.keyboard.press("Escape");
    });

    test("should show URL fields when HTTP proxy selected", async ({
      providerSettingsPage,
    }) => {
      await providerSettingsPage.selectConfigTab("proxy");

      // Select HTTP proxy type
      const proxySelect = providerSettingsPage.getProxyTypeSelect();
      await proxySelect.click();
      await providerSettingsPage.page.getByRole("option", { name: /HTTP/i }).click();

      // Should show URL, username, password fields
      await expect(providerSettingsPage.page.getByLabel("Proxy URL")).toBeVisible();
      await expect(providerSettingsPage.page.getByLabel("Username")).toBeVisible();
      await expect(providerSettingsPage.page.getByLabel("Password")).toBeVisible();
    });
  });

  // A pool's strategy and exits are edited through config.json or the API. The proxy tab
  // saves a pool by type alone and the gateway keeps the stored exits, so a save from the
  // form must never change or roll back what the API stored.
  test.describe("Pool Proxy Configuration", () => {
    const providerName = "openai";
    const poolA = {
      type: "pool",
      strategy: "session_sticky",
      exits: [
        { type: "http", url: "http://127.0.0.1:18901" },
        { type: "http", url: "http://127.0.0.1:18902" },
      ],
    };
    const poolB = {
      type: "pool",
      strategy: "round_robin",
      exits: [
        { type: "http", url: "http://127.0.0.1:18911" },
        { type: "socks5", url: "socks5://127.0.0.1:18912" },
        { type: "none" },
      ],
    };
    let originalProxy: unknown;

    const getProxy = async (page: Page) => {
      const res = await page.request.get(`/api/providers/${providerName}`);
      expect(res.ok()).toBe(true);
      const body = await res.json();
      return body.proxy_config ?? null;
    };

    const putProxy = async (page: Page, proxyConfig: unknown) => {
      const current = await (await page.request.get(`/api/providers/${providerName}`)).json();
      const res = await page.request.put(`/api/providers/${providerName}`, {
        data: {
          network_config: current.network_config,
          concurrency_and_buffer_size: current.concurrency_and_buffer_size,
          proxy_config: proxyConfig,
        },
      });
      expect(res.ok(), await res.text()).toBe(true);
    };

    // Leaves the form dirty with type "pool" again: a round trip with no edit would leave
    // the form clean and the save button disabled.
    const switchToHttpAndBackToPool = async (page: Page, proxySelect: Locator) => {
      await proxySelect.click();
      await page.getByRole("option", { name: "HTTP", exact: true }).click();
      await page.getByLabel("Proxy URL").fill("http://127.0.0.1:18999");
      await proxySelect.click();
      await page.getByRole("option", { name: "Pool", exact: true }).click();
      await expect(proxySelect).toHaveText("Pool");
      await expect(page.getByLabel("Proxy URL")).toBeHidden();
    };

    // Mirrors SecretVar.IsRedacted: GET returns each secret as {value, ...} with the value masked
    // this way (a bare string is accepted too).
    const isMasked = (secret: unknown) => {
      const value = secret && typeof secret === "object" && "value" in secret ? secret.value : secret;
      if (typeof value !== "string" || value === "") return false;
      if (value.length <= 8) return /^\*+$/.test(value);
      if (value.length === 32 && value.slice(4, 28) === "*".repeat(24)) return true;
      return ["<redacted>", "[redacted]"].includes(value.toLowerCase());
    };
    const hasMaskedSecret = (proxy: unknown): boolean => {
      if (!proxy || typeof proxy !== "object") return false;
      const fields = proxy as Record<string, unknown>;
      return (
        ["url", "username", "password", "ca_cert_pem"].some((field) => isMasked(fields[field])) ||
        (Array.isArray(fields.exits) && fields.exits.some(hasMaskedSecret))
      );
    };

    test.beforeEach(async ({ page }) => {
      // undefined until the stored proxy is read: afterEach then writes nothing back.
      originalProxy = undefined;
      const stored = await getProxy(page);
      // Once a test replaced the proxy, afterEach could only send the masked values back, which
      // would store the mask or drop the secret: leave such a proxy alone.
      const masked = hasMaskedSecret(stored);
      test.skip(masked, "the stored proxy carries values GET masks, so afterEach could not restore them");
      originalProxy = stored;
    });

    // "No proxy" is restored as type none, which is what the proxy tab's remove button sends.
    test.afterEach(async ({ page }) => {
      if (originalProxy === undefined) return;
      await putProxy(page, originalProxy ?? { type: "none" });
    });

    test("should keep the stored strategy and exits when saving a pool", async ({
      page,
      providersPage,
      providerSettingsPage,
    }) => {
      await putProxy(page, poolA);
      const stored = await getProxy(page);
      expect(stored.strategy).toBe("session_sticky");
      expect(stored.exits).toHaveLength(2);

      await providersPage.goto();
      await providersPage.selectProvider(providerName);
      await providerSettingsPage.selectConfigTab("proxy");
      const proxySelect = providerSettingsPage.getProxyTypeSelect();
      await expect(proxySelect).toHaveText("Pool");

      await switchToHttpAndBackToPool(page, proxySelect);
      const saveBtn = providerSettingsPage.getConfigSaveBtn("proxy");
      await expect(saveBtn).toBeEnabled();
      await saveBtn.click();
      await providerSettingsPage.waitForSuccessToast();

      expect(await getProxy(page)).toEqual(stored);
    });

    test("should not overwrite exits changed through the API while the form was open", async ({
      page,
      providersPage,
      providerSettingsPage,
    }) => {
      await putProxy(page, poolA);
      await providersPage.goto();
      await providersPage.selectProvider(providerName);
      await providerSettingsPage.selectConfigTab("proxy");
      const proxySelect = providerSettingsPage.getProxyTypeSelect();
      await expect(proxySelect).toHaveText("Pool");

      // Another client replaces the pool while this form still shows the old one.
      await putProxy(page, poolB);
      const changed = await getProxy(page);
      expect(changed.strategy).toBe("round_robin");
      expect(changed.exits).toHaveLength(3);

      await switchToHttpAndBackToPool(page, proxySelect);
      await providerSettingsPage.getConfigSaveBtn("proxy").click();
      await providerSettingsPage.waitForSuccessToast();

      expect(await getProxy(page)).toEqual(changed);
    });
  });

  test.describe("Network Configuration", () => {
    test.beforeEach(async ({ providersPage }) => {
      await providersPage.goto();
      await providersPage.selectProvider("openai");
    });

    test("should display network config tab", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("network");

      // Should see timeout and retry settings
      await expect(
        providerSettingsPage.page.getByLabel("Timeout (seconds)", { exact: true }),
      ).toBeVisible();
      await expect(providerSettingsPage.page.getByLabel(/Max Retries/i)).toBeVisible();
    });

    test("should display backoff settings", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("network");

      // Should see backoff configuration
      await expect(
        providerSettingsPage.page.getByLabel(/Initial Backoff/i),
      ).toBeVisible();
      await expect(providerSettingsPage.page.getByLabel(/Max Backoff/i)).toBeVisible();
    });

    test("should update timeout value", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("network");

      // Ensure backoff fields are valid (minimum 100ms) so form validation passes
      const initialBackoff = providerSettingsPage.page.getByLabel(/Initial Backoff/i);
      const maxBackoff = providerSettingsPage.page.getByLabel(/Max Backoff/i);
      const ibVal = await initialBackoff.inputValue();
      const mbVal = await maxBackoff.inputValue();
      if (Number(ibVal) < 100) {
        await providerSettingsPage.fillNumberInput(initialBackoff, "500");
      }
      if (Number(mbVal) < 100) {
        await providerSettingsPage.fillNumberInput(maxBackoff, "10000");
      }

      const timeoutInput = providerSettingsPage.page.getByLabel("Timeout (seconds)", {
        exact: true,
      });
      const originalValue = await timeoutInput.inputValue();
      const newValue = originalValue === "30" ? "60" : "30";

      await providerSettingsPage.fillNumberInput(timeoutInput, newValue);

      // Verify value changed
      const currentValue = await timeoutInput.inputValue();
      expect(currentValue).toBe(newValue);

      // Save button should be enabled
      const saveBtn = providerSettingsPage.getConfigSaveBtn("network");
      await expect(saveBtn).toBeEnabled();
      await providerSettingsPage.saveNetworkConfig();

      // Restore original value to avoid leaving form dirty
      await providerSettingsPage.fillNumberInput(timeoutInput, originalValue);
      await providerSettingsPage.saveNetworkConfig();
    });

    test("should update max retries value", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("network");

      // Ensure backoff fields are valid (minimum 100ms) so form validation passes
      const initialBackoff = providerSettingsPage.page.getByLabel(/Initial Backoff/i);
      const maxBackoff = providerSettingsPage.page.getByLabel(/Max Backoff/i);
      const ibVal = await initialBackoff.inputValue();
      const mbVal = await maxBackoff.inputValue();
      if (Number(ibVal) < 100) {
        await providerSettingsPage.fillNumberInput(initialBackoff, "500");
      }
      if (Number(mbVal) < 100) {
        await providerSettingsPage.fillNumberInput(maxBackoff, "10000");
      }

      const retriesInput = providerSettingsPage.page.getByLabel(/Max Retries/i);
      const originalValue = await retriesInput.inputValue();
      const newValue = originalValue === "0" ? "3" : "0";

      await providerSettingsPage.fillNumberInput(retriesInput, newValue);

      // Verify value changed
      const currentValue = await retriesInput.inputValue();
      expect(currentValue).toBe(newValue);

      // Save button should be enabled
      const saveBtn = providerSettingsPage.getConfigSaveBtn("network");
      await expect(saveBtn).toBeEnabled();
      await providerSettingsPage.saveNetworkConfig();

      // Restore original value to avoid leaving form dirty
      await providerSettingsPage.fillNumberInput(retriesInput, originalValue);
      await providerSettingsPage.saveNetworkConfig();
    });
  });

  test.describe("Governance (Budget & Rate Limits)", () => {
    test.beforeEach(async ({ providersPage }) => {
      await providersPage.goto();
      await providersPage.selectProvider("openai");
    });

    test("should display governance tab", async ({ providerSettingsPage }) => {
      const isVisible = await providerSettingsPage.isGovernanceTabVisible();

      if (isVisible) {
        await providerSettingsPage.selectConfigTab("governance");

        // Should see budget configuration section
        await expect(
          providerSettingsPage.page.getByText("Budget Configuration"),
        ).toBeVisible();
      }
    });

    test("should display budget configuration", async ({ providerSettingsPage }) => {
      const isVisible = await providerSettingsPage.isGovernanceTabVisible();

      if (isVisible) {
        await providerSettingsPage.setGovernanceConfig({
          budgets: [{ amount: 100, resetPeriod: "1h" }],
        });

        // Should see budget limit input
        const budgetInput = providerSettingsPage.page.getByTestId(
          "provider-governance-budgets-amount-0",
        );
        await expect(budgetInput).toBeVisible();
      }
    });

    test("should display rate limiting configuration", async ({
      providerSettingsPage,
    }) => {
      const isVisible = await providerSettingsPage.isGovernanceTabVisible();

      if (isVisible) {
        await providerSettingsPage.selectConfigTab("governance");

        // Should see rate limiting section
        await expect(
          providerSettingsPage.page.getByText("Rate Limiting Configuration"),
        ).toBeVisible();

        // Should see token and request limit inputs
        const tokenInput = providerSettingsPage.page.locator("#providerTokenMaxLimit");
        const requestInput = providerSettingsPage.page.locator(
          "#providerRequestMaxLimit",
        );

        await expect(tokenInput).toBeVisible();
        await expect(requestInput).toBeVisible();
      }
    });

    test("should set budget limit", async ({ providerSettingsPage }) => {
      const isVisible = await providerSettingsPage.isGovernanceTabVisible();

      if (isVisible) {
        await providerSettingsPage.setGovernanceConfig({
          budgets: [{ amount: 100, resetPeriod: "1h" }],
        });

        const budgetInput = providerSettingsPage.page.getByTestId(
          "provider-governance-budgets-amount-0",
        );

        // Verify value
        const value = await budgetInput.inputValue();
        expect(value).toBe("100");

        // Form should now be dirty - save button should be enabled
        const saveBtn = providerSettingsPage.getConfigSaveBtn("governance");
        // Give React time to update the form state
        await providerSettingsPage.page.waitForTimeout(500);
        await expect(saveBtn).toBeEnabled({ timeout: 5000 });
      }
    });

    test("should set rate limits", async ({ providerSettingsPage }) => {
      const isVisible = await providerSettingsPage.isGovernanceTabVisible();

      if (isVisible) {
        await providerSettingsPage.selectConfigTab("governance");

        // Set token limit - use pressSequentially for proper React onChange
        const tokenInput = providerSettingsPage.page.locator("#providerTokenMaxLimit");
        await tokenInput.click();
        await tokenInput.fill("");
        await tokenInput.pressSequentially("100000");

        // Set request limit
        const requestInput = providerSettingsPage.page.locator(
          "#providerRequestMaxLimit",
        );
        await requestInput.click();
        await requestInput.fill("");
        await requestInput.pressSequentially("1000");

        // Verify values
        expect(await tokenInput.inputValue()).toBe("100000");
        expect(await requestInput.inputValue()).toBe("1000");
      }
    });
  });

  test.describe("Debugging Tab", () => {
    test.beforeEach(async ({ providersPage }) => {
      await providersPage.goto();
      await providersPage.selectProvider("openai");
    });

    test("should display debugging tab", async ({ providerSettingsPage }) => {
      await providerSettingsPage.openConfigSheet();
      const page = providerSettingsPage.page;
      const debuggingTab = page.getByTestId("provider-tab-debugging");
      const overflow = page.getByTestId("tabs-overflow-trigger");
      await expect(debuggingTab.or(overflow).first()).toBeVisible();
      // On narrow sheets the tab collapses into the overflow menu.
      if (!(await debuggingTab.isVisible())) {
        await overflow.click();
        await expect(page.getByRole("menuitem", { name: /Debugging/i })).toBeVisible();
      }
    });

    test("should navigate to debugging tab", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("debugging");

      const debuggingTab = providerSettingsPage.page.getByTestId(
        "provider-tab-debugging",
      );
      await expect(debuggingTab).toHaveAttribute("data-state", "active");
      const debuggingContent = providerSettingsPage.page.getByTestId(
        "provider-config-debugging-content",
      );
      await expect(debuggingContent).toBeVisible();
    });

    test("should save the raw mode and hide it when every raw toggle is off", async ({
      providersPage,
      providerSettingsPage,
    }) => {
      const openTab = async () => {
        await providersPage.goto();
        await providersPage.selectProvider("openai");
        await providerSettingsPage.selectConfigTab("debugging");
      };
      await providerSettingsPage.selectConfigTab("debugging");
      const page = providerSettingsPage.page;
      const rawRequestSwitch = providerSettingsPage.getRawRequestSwitch();
      const rawResponseSwitch = providerSettingsPage.getRawResponseSwitch();
      const storeRawSwitch = page.getByTestId(
        "provider-debugging-store-raw-request-response-switch",
      );
      const rawModeSelect = providerSettingsPage.getRawModeSelect();
      const switches = [rawRequestSwitch, rawResponseSwitch, storeRawSwitch];
      const original: boolean[] = [];
      for (const switchEl of switches) {
        original.push((await switchEl.getAttribute("data-state")) === "checked");
      }
      // Unset until the test has changed nothing worth restoring.
      let originalMode: "all" | "errors_only" | undefined;

      try {
        // With every toggle off there is nothing for the mode to apply to.
        for (const switchEl of switches) {
          if ((await switchEl.getAttribute("data-state")) === "checked") {
            await switchEl.click();
          }
        }
        await expect(rawModeSelect).toBeHidden();

        await storeRawSwitch.click();
        await expect(rawModeSelect).toBeVisible();
        // The form still holds the saved mode, even when the selector started hidden.
        originalMode = ((await rawModeSelect.textContent()) ?? "").includes("Failed requests only")
          ? "errors_only"
          : "all";
        await rawModeSelect.click();
        await page.getByTestId("provider-debugging-raw-mode-option-errors_only").click();
        // Leave the raw request toggle opposite to its saved value, so the form always differs
        // from the saved config and Save is enabled whatever the provider started with.
        if (!original[0]) {
          await rawRequestSwitch.click();
        }
        await providerSettingsPage.saveDebuggingConfig();

        // The saved mode comes back from the server after a reload.
        await page.reload();
        await openTab();
        await expect(rawRequestSwitch).toHaveAttribute(
          "data-state",
          original[0] ? "unchecked" : "checked",
        );
        await expect(storeRawSwitch).toHaveAttribute("data-state", "checked");
        await expect(rawModeSelect).toContainText("Failed requests only");
      } finally {
        // Restore the provider, also when an assertion above failed.
        await openTab();
        // What the server has now. Save only when restoring changes it: Save is disabled on an
        // unchanged form, and waiting on it here would hide the failure that led to this cleanup.
        const loaded: boolean[] = [];
        for (const switchEl of switches) {
          loaded.push((await switchEl.getAttribute("data-state")) === "checked");
        }
        let dirty = loaded.some((checked, index) => checked !== original[index]);
        // The mode first: restoring the toggles can hide the selector.
        if (originalMode) {
          if (!(await rawModeSelect.isVisible())) {
            await storeRawSwitch.click();
          }
          const current = ((await rawModeSelect.textContent()) ?? "").includes(
            "Failed requests only",
          )
            ? "errors_only"
            : "all";
          if (current !== originalMode) {
            await rawModeSelect.click();
            await page.getByTestId(`provider-debugging-raw-mode-option-${originalMode}`).click();
            dirty = true;
          }
        }
        for (const [index, switchEl] of switches.entries()) {
          const checked = (await switchEl.getAttribute("data-state")) === "checked";
          if (checked !== original[index]) {
            await switchEl.click();
          }
        }
        if (dirty) {
          await providerSettingsPage.saveDebuggingConfig();
        }
      }
    });
  });

  test.describe("Tools Tab", () => {
    test.beforeEach(async ({ providersPage }) => {
      await providersPage.goto();
      await providersPage.selectProvider("openai");
    });

    test("should navigate to the tools tab", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("tools");

      const page = providerSettingsPage.page;
      await expect(page.getByTestId("provider-tab-tools")).toHaveAttribute("data-state", "active");
      await expect(page.getByTestId("provider-config-tools-content")).toBeVisible();
      await expect(page.getByTestId("provider-tools-add-btn")).toBeVisible();
    });

    test("should require an MCP server before a row's tool can be picked", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("tools");

      const page = providerSettingsPage.page;
      const rows = page.getByTestId("provider-tools-table").locator("tbody tr");
      const before = await rows.count();
      await page.getByTestId("provider-tools-add-btn").click();
      await expect(rows).toHaveCount(before + 1);

      const row = `provider-tools-row-${before}`;
      await expect(page.getByTestId(`${row}-client-select`)).toBeVisible();
      await expect(page.getByTestId(`${row}-tool-select`)).toBeDisabled();
      await expect(page.getByTestId("provider-tools-save-btn")).toBeDisabled();
    });

    test("should mark a row named web_search as replacing native web search", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("tools");

      const page = providerSettingsPage.page;
      const before = await page.getByTestId("provider-tools-table").locator("tbody tr").count();
      await page.getByTestId("provider-tools-add-btn").click();
      const row = `provider-tools-row-${before}`;

      await page.getByTestId(`${row}-name`).fill("lookup");
      await expect(page.getByTestId(`${row}-replaces-web-search`)).toHaveCount(0);
      await page.getByTestId(`${row}-name`).fill("web_search");
      await expect(page.getByTestId(`${row}-replaces-web-search`)).toBeVisible();
    });

    test("should flag an invalid or repeated tool name inline", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("tools");

      const page = providerSettingsPage.page;
      const before = await page.getByTestId("provider-tools-table").locator("tbody tr").count();
      await page.getByTestId("provider-tools-add-btn").click();
      await page.getByTestId("provider-tools-add-btn").click();
      const first = `provider-tools-row-${before}`;
      const second = `provider-tools-row-${before + 1}`;

      await page.getByTestId(`${first}-name`).fill("web search");
      await expect(page.getByTestId(first)).toContainText("Use 1-64 letters, digits, _ or -");

      await page.getByTestId(`${first}-name`).fill("lookup");
      await page.getByTestId(`${second}-name`).fill("lookup");
      await expect(page.getByTestId(second)).toContainText("Another tool already uses this name");
      await expect(page.getByTestId("provider-tools-save-btn")).toBeDisabled();
    });

    test("should save two named tools and show them after a reload", async ({
      providersPage,
      providerSettingsPage,
      mcpRegistryPage,
    }) => {
      // Creating an MCP client waits for the backend to connect to the fixture server.
      test.setTimeout(180000);
      const page = providerSettingsPage.page;
      // http-no-ping-server (examples/mcps, started by global setup on :3001) exposes echo, add and greet.
      const clientData = createHTTPClientData({ name: `tools_tab_${Date.now()}` });
      await mcpRegistryPage.goto();
      expect(await mcpRegistryPage.createClient(clientData)).toBe(true);

      const openToolsTab = async () => {
        await providersPage.goto();
        await providersPage.selectProvider("openai");
        await providerSettingsPage.selectConfigTab("tools");
      };
      const rows = page.getByTestId("provider-tools-table").locator("tbody tr");
      // Rows that existed before this test; null until counted, so cleanup never removes them.
      let before: number | null = null;
      try {
        await openToolsTab();
        const initial = await rows.count();
        before = initial;
        await addToolRow(page, `provider-tools-row-${initial}`, clientData.name, "echo", "say_back");
        await addToolRow(
          page,
          `provider-tools-row-${initial + 1}`,
          clientData.name,
          "greet",
          "web_search",
        );

        const saved = page.waitForResponse(
          (response) =>
            response.url().includes("/api/providers/openai") &&
            response.request().method() === "PUT",
        );
        await page.getByTestId("provider-tools-save-btn").click();
        const response = await saved;
        expect(response.status(), await response.text()).toBe(200);

        await page.reload();
        await openToolsTab();
        await expect(rows).toHaveCount(initial + 2);
        for (const [offset, name, tool] of [
          [0, "say_back", "echo"],
          [1, "web_search", "greet"],
        ] as const) {
          const row = `provider-tools-row-${initial + offset}`;
          await expect(page.getByTestId(`${row}-name`)).toHaveValue(name);
          // The saved server is resolved by name, so its label coming back proves the stored client name.
          await expect(page.getByTestId(`${row}-client-select`)).toContainText(clientData.name);
          await expect(page.getByTestId(`${row}-tool-select`)).toContainText(tool);
        }
        await expect(
          page.getByTestId(`provider-tools-row-${initial + 1}-replaces-web-search`),
        ).toBeVisible();
      } finally {
        // Put the provider's tools back the way they were, then drop the client. Without an
        // initial count there is no telling which rows are ours, so the rows are left alone.
        if (before !== null) {
          await openToolsTab();
          const count = await rows.count();
          for (let index = count - 1; index >= before; index--) {
            await page.getByTestId(`provider-tools-row-${index}-remove-btn`).click();
          }
          const saveBtn = page.getByTestId("provider-tools-save-btn");
          if (count > before && (await saveBtn.isEnabled())) {
            // The button is also disabled while the PUT is in flight, so wait for the response:
            // leaving early could cut the save off and strand the provider on the deleted client.
            const restored = page.waitForResponse(
              (response) => response.url().includes("/api/providers/openai") && response.request().method() === "PUT",
            );
            await saveBtn.click();
            const response = await restored;
            expect(response.status(), await response.text()).toBe(200);
          }
        }
        await mcpRegistryPage.goto();
        await mcpRegistryPage.cleanupMCPClients([clientData.name]);
      }
    });

    test("should remove a row that was added", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("tools");

      const page = providerSettingsPage.page;
      const rows = page.getByTestId("provider-tools-table").locator("tbody tr");
      const before = await rows.count();
      await page.getByTestId("provider-tools-add-btn").click();
      await expect(rows).toHaveCount(before + 1);

      await page.getByTestId(`provider-tools-row-${before}-remove-btn`).click();
      if (before === 0) {
        await expect(page.getByTestId("provider-tools-empty")).toBeVisible();
      } else {
        await expect(rows).toHaveCount(before);
      }
    });
  });

  // The shared e2e config ships openai with no passthrough policy, so every test that saves
  // starts from and returns to that default.
  test.describe("Passthrough Tab", () => {
    test.beforeEach(async ({ providersPage }) => {
      await providersPage.goto();
      await providersPage.selectProvider("openai");
    });

    test("should show the openai passthrough route", async ({ providerSettingsPage }) => {
      await providerSettingsPage.selectConfigTab("passthrough");

      const page = providerSettingsPage.page;
      await expect(page.getByTestId("provider-tab-passthrough")).toHaveAttribute("data-state", "active");
      await expect(page.getByTestId("provider-config-passthrough-content")).toBeVisible();
      const hint = page.getByTestId("provider-passthrough-endpoint-hint");
      await expect(hint).toContainText("/openai_passthrough/");
      await expect(hint).not.toContainText("x-model-provider");
    });

    test("should save a custom path rule and keep it after a reload", async ({ providersPage, providerSettingsPage }) => {
      const page = providerSettingsPage.page;
      const openTab = async () => {
        await providersPage.goto();
        await providersPage.selectProvider("openai");
        await providerSettingsPage.selectConfigTab("passthrough");
      };
      const first = "provider-passthrough-row-0";
      const row = "provider-passthrough-row-1";
      try {
        await providerSettingsPage.resetPassthroughToDefault("openai");
        await providerSettingsPage.selectPassthroughMode("custom");
        // Custom starts with one empty rule, which blocks saving until it has a path.
        await expect(page.getByTestId(`${first}-path-input`)).toHaveValue("");
        await expect(providerSettingsPage.getPassthroughSaveBtn()).toBeDisabled();
        await page.getByTestId(`${first}-path-input`).fill("/v1/chat/completions");
        await page.getByTestId(`${first}-methods-select`).click();
        await page.getByRole("option", { name: /^POST,/ }).click();
        await page.keyboard.press("Escape");

        await page.getByTestId("provider-passthrough-add-btn").click();
        await page.getByTestId(`${row}-path-input`).fill("v1/files");
        await expect(page.getByTestId(row)).toContainText("Path must start with /");
        await expect(providerSettingsPage.getPassthroughSaveBtn()).toBeDisabled();
        await page.getByTestId(`${row}-path-input`).fill("/v1/files/**");
        await expect(page.getByTestId(row)).not.toContainText("Path must start with /");
        await page.getByTestId(`${row}-methods-select`).click();
        await page.getByRole("option", { name: /^GET,/ }).last().click();
        await page.keyboard.press("Escape");

        const body = await providerSettingsPage.savePassthrough("openai");
        expect(body.passthrough).toEqual({
          allowed_routes: [
            { methods: ["POST"], path: "/v1/chat/completions" },
            { methods: ["GET"], path: "/v1/files/**" },
          ],
        });

        await page.reload();
        await openTab();
        await expect(providerSettingsPage.getPassthroughModeSelect()).toContainText("Custom");
        await expect(page.getByTestId(`${first}-path-input`)).toHaveValue("/v1/chat/completions");
        await expect(page.getByTestId(`${first}-methods-select`)).toContainText("POST");
        await expect(page.getByTestId(`${row}-path-input`)).toHaveValue("/v1/files/**");
        await expect(page.getByTestId(`${row}-methods-select`)).toContainText("GET");
      } finally {
        await openTab();
        await providerSettingsPage.resetPassthroughToDefault("openai");
      }
    });

    test("should keep an explicit every-route rule as Custom and reset it to the default", async ({
      providersPage,
      providerSettingsPage,
    }) => {
      const page = providerSettingsPage.page;
      const openTab = async () => {
        await providersPage.goto();
        await providersPage.selectProvider("openai");
        await providerSettingsPage.selectConfigTab("passthrough");
      };
      const first = "provider-passthrough-row-0";
      const description = page.getByTestId("provider-passthrough-mode-description");
      try {
        await providerSettingsPage.resetPassthroughToDefault("openai");
        await providerSettingsPage.selectPassthroughMode("custom");
        // A custom list governs every caller, virtual key or not.
        await expect(description).toContainText("The list applies to every caller, with or without a virtual key");
        await page.getByTestId(`${first}-path-input`).fill("/**");
        const body = await providerSettingsPage.savePassthrough("openai");
        expect(body.passthrough).toEqual({ allowed_routes: [{ path: "/**" }] });

        // The explicit rule forwards every route to virtual keys too, so it reopens as Custom with
        // the rule intact, not as the inference-only default.
        await page.reload();
        await openTab();
        await expect(providerSettingsPage.getPassthroughModeSelect()).toContainText("Custom");
        await expect(page.getByTestId(`${first}-path-input`)).toHaveValue("/**");
        await expect(page.getByTestId("provider-passthrough-all-routes-warning")).toHaveCount(0);
        // The rule opens every route to virtual keys too, so Custom warns about it.
        await expect(page.getByTestId("provider-passthrough-every-route-rule-warning")).toContainText(
          "including virtual keys",
        );
        await page.getByTestId(`${first}-path-input`).fill("/v1/**");
        await expect(page.getByTestId("provider-passthrough-every-route-rule-warning")).toHaveCount(0);

        await providerSettingsPage.selectPassthroughMode("all");
        const reset = await providerSettingsPage.savePassthrough("openai");
        expect(reset).toHaveProperty("passthrough", null);
        await page.reload();
        await openTab();
        await expect(providerSettingsPage.getPassthroughModeSelect()).toContainText("All routes");
      } finally {
        await openTab();
        await providerSettingsPage.resetPassthroughToDefault("openai");
      }
    });

    test("should reset to the default by sending null", async ({ providersPage, providerSettingsPage }) => {
      const page = providerSettingsPage.page;
      const openTab = async () => {
        await providersPage.goto();
        await providersPage.selectProvider("openai");
        await providerSettingsPage.selectConfigTab("passthrough");
      };
      const warning = page.getByTestId("provider-passthrough-all-routes-warning");
      try {
        await providerSettingsPage.resetPassthroughToDefault("openai");
        await providerSettingsPage.selectPassthroughMode("off");
        await expect(warning).toHaveCount(0);
        const offBody = await providerSettingsPage.savePassthrough("openai");
        expect(offBody.passthrough).toEqual({ allowed_routes: [] });

        await providerSettingsPage.selectPassthroughMode("all");
        await expect(warning).toBeVisible();
        // The default is every route, except that virtual keys reach only inference routes.
        await expect(warning).toContainText("Virtual keys reach only inference routes");
        await expect(warning).toContainText("Only the Codex routes sent on a caller's own ChatGPT sign-in token");
        await expect(page.getByTestId("provider-passthrough-mode-description")).toContainText(
          "Virtual keys reach only inference routes unless you list routes under Custom.",
        );
        // Only the Codex sign-in routes are exempt; every other caller credential gets the default.
        await expect(page.getByTestId("provider-passthrough-mode-description")).toContainText(
          "Only the Codex routes sent on a caller's own ChatGPT sign-in token are not restricted.",
        );
        const body = await providerSettingsPage.savePassthrough("openai");
        expect(body).toHaveProperty("passthrough", null);

        await page.reload();
        await openTab();
        await expect(providerSettingsPage.getPassthroughModeSelect()).toContainText("All routes");
        await expect(warning).toBeVisible();
      } finally {
        await openTab();
        await providerSettingsPage.resetPassthroughToDefault("openai");
      }
    });
  });

  // disable_store is honoured by openai, fireworks, bedrock, bedrock_mantle and vertex. The shared e2e
  // config ships only openai, so the bedrock and vertex cases add the provider and delete it afterwards.
  test.describe("OpenAI Config Tab", () => {
    for (const provider of ["openai", "bedrock", "vertex"]) {
      test(`should enable disable_store on ${provider} and keep it after a reload`, async ({
        providersPage,
        providerSettingsPage,
      }) => {
        const page = providerSettingsPage.page;
        const storeSwitch = providerSettingsPage.getDisableStoreSwitch();
        const openTab = async () => {
          await providersPage.goto();
          await providersPage.selectProvider(provider);
          await providerSettingsPage.selectConfigTab("openai-config");
        };
        await providersPage.goto();
        let created = false;
        if (!(await providersPage.providerExists(provider))) {
          await providersPage.addKnownProviderFromDropdown(provider);
          created = true;
        }
        await openTab();
        await expect(page.getByTestId("provider-config-openai-content")).toBeVisible();
        const original = (await storeSwitch.getAttribute("data-state")) === "checked";

        try {
          // Start from off so the test always exercises turning it on.
          if (original) {
            await storeSwitch.click();
            await providerSettingsPage.saveOpenAIConfig(provider);
          }
          await expect(storeSwitch).toHaveAttribute("data-state", "unchecked");
          await storeSwitch.click();
          const body = await providerSettingsPage.saveOpenAIConfig(provider);
          expect(body.openai_config).toEqual({ disable_store: true });

          await page.reload();
          await openTab();
          await expect(storeSwitch).toHaveAttribute("data-state", "checked");
          if (provider !== "openai") {
            await expect(providerSettingsPage.getExcludeChatGPTPassthroughSwitch()).toBeHidden();
          }
        } finally {
          if (created) {
            await providersPage.goto();
            await providersPage.deleteProvider(provider, { skipToastWait: true });
          } else {
            // Restore the seeded provider, also when an assertion above failed.
            await openTab();
            const checked = (await storeSwitch.getAttribute("data-state")) === "checked";
            if (checked !== original) {
              await storeSwitch.click();
              await providerSettingsPage.saveOpenAIConfig(provider);
            }
          }
        }
      });
    }

    test("should enable exclude_chatgpt_passthrough_from_limits on openai and keep it after a reload", async ({
      providersPage,
      providerSettingsPage,
    }) => {
      const page = providerSettingsPage.page;
      const excludeSwitch = providerSettingsPage.getExcludeChatGPTPassthroughSwitch();
      const openTab = async () => {
        await providersPage.goto();
        await providersPage.selectProvider("openai");
        await providerSettingsPage.selectConfigTab("openai-config");
      };

      await openTab();
      await expect(page.getByTestId("provider-config-openai-content")).toBeVisible();
      await expect(excludeSwitch).toBeVisible();
      const original = (await excludeSwitch.getAttribute("data-state")) === "checked";

      try {
        // Start from off so the test always exercises turning it on.
        if (original) {
          await excludeSwitch.click();
          await providerSettingsPage.saveOpenAIConfig("openai");
        }
        await expect(excludeSwitch).toHaveAttribute("data-state", "unchecked");
        await excludeSwitch.click();
        const body = await providerSettingsPage.saveOpenAIConfig("openai");
        expect(body.openai_config?.exclude_chatgpt_passthrough_from_limits).toBe(true);

        await page.reload();
        await openTab();
        await expect(excludeSwitch).toHaveAttribute("data-state", "checked");
      } finally {
        // A failed restore is logged, not thrown, so it never hides the test's own failure.
        try {
          await openTab();
          const checked = (await excludeSwitch.getAttribute("data-state")) === "checked";
          if (checked !== original) {
            await excludeSwitch.click();
            await providerSettingsPage.saveOpenAIConfig("openai");
          }
        } catch (error) {
          console.error("[CLEANUP] failed to restore exclude_chatgpt_passthrough_from_limits on openai:", error);
        }
      }
    });
  });
});

// addToolRow appends a Tools row and fills it: the MCP server by name through its
// search picker, then the tool, then the name the model will see.
async function addToolRow(page: Page, row: string, clientName: string, tool: string, name: string) {
  await page.getByTestId("provider-tools-add-btn").click();
  await page.getByTestId(`${row}-client-select`).getByRole("combobox").click();
  await page.locator("[cmdk-input]").fill(clientName);
  await page.getByRole("option", { name: clientName }).click();
  await page.getByTestId(`${row}-tool-select`).click();
  await page.getByTestId(`${row}-tool-option-${tool}`).click();
  await page.getByTestId(`${row}-name`).fill(name);
}
