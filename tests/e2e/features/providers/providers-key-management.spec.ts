import type { Page } from "@playwright/test";
import { expect, test } from "../../core/fixtures/base.fixture";
import type { ProvidersPage } from "./pages/providers.page";
import { createProviderKeyData } from "./providers.data";

test.describe("Provider Key Management", () => {
  test.describe.configure({ mode: "serial" });

  // Track keys for cleanup in this test suite
  const managementKeys: string[] = [];

  test.beforeEach(async ({ providersPage }) => {
    await providersPage.goto();
    await providersPage.selectProvider("openai");
  });

  test.afterEach(async ({ providersPage }) => {
    // Clean up any keys created during tests
    for (const keyName of [...managementKeys]) {
      try {
        const exists = await providersPage.keyExists(keyName, 2000);
        if (exists) {
          await providersPage.deleteKey(keyName);
        }
      } catch (error) {
        const errorMsg = error instanceof Error ? error.message : String(error);
        console.error(
          `[CLEANUP ERROR] Failed to delete provider key ${keyName}: ${errorMsg}`,
        );
      }
    }
    managementKeys.length = 0;
  });

  test("should edit an existing key", async ({ providersPage }) => {
    // First add a key
    const keyData = createProviderKeyData({
      name: `Edit-Test-Key-${Date.now()}`,
      value: "sk-test-edit-key",
    });

    // Track for cleanup
    managementKeys.push(keyData.name);

    await providersPage.addKey(keyData);

    // Now edit it - set weight to 0.7
    await providersPage.editKey(keyData.name, {
      weight: 0.7,
    });

    // Verify weight was saved and displayed (wait for table to refresh after save)
    const keyRow = providersPage.getKeyRow(keyData.name);
    await expect(keyRow.getByTestId("key-weight-value")).toContainText("0.7", {
      timeout: 10000,
    });
  });

  test("should set and clear content logging for a key", async ({ providersPage }) => {
    const keyData = createProviderKeyData({
      name: `Content-Logging-Key-${Date.now()}`,
      value: "sk-test-content-logging-key",
      contentLogging: "disabled",
    });
    managementKeys.push(keyData.name);
    await providersPage.addKey(keyData);

    // The choice made on create is what the editor shows when the key is reopened.
    expect(await providersPage.getKeyContentLogging(keyData.name)).toBe("disabled");

    // Back to inherit: the key is saved whole with null, which must not read back as "off".
    await providersPage.editKey(keyData.name, { contentLogging: "inherit" });
    expect(await providersPage.getKeyContentLogging(keyData.name)).toBe("inherit");

    // And the third state is a decision of its own, distinct from inherit.
    await providersPage.editKey(keyData.name, { contentLogging: "enabled" });
    expect(await providersPage.getKeyContentLogging(keyData.name)).toBe("enabled");
  });

  test("should delete a key", async ({ providersPage }) => {
    // First add a key
    const keyData = createProviderKeyData({
      name: `Delete-Test-Key-${Date.now()}`,
      value: "sk-test-delete-key",
    });

    // Don't track for cleanup - we're testing delete

    await providersPage.addKey(keyData);

    // Verify it exists
    let keyExists = await providersPage.keyExists(keyData.name);
    expect(keyExists).toBe(true);

    // Delete it
    await providersPage.deleteKey(keyData.name);

    // Verify it's gone (use short timeout since we expect it to be gone)
    keyExists = await providersPage.keyExists(keyData.name, 1000);
    expect(keyExists).toBe(false);
  });

  test("should toggle key enabled state", async ({ providersPage }) => {
    // First add a key
    const keyData = createProviderKeyData({
      name: `Toggle-Test-Key-${Date.now()}`,
      value: "sk-test-toggle-key",
    });

    // Track for cleanup
    managementKeys.push(keyData.name);

    await providersPage.addKey(keyData);

    // Key starts enabled
    let isEnabled = await providersPage.getKeyEnabledState(keyData.name);
    expect(isEnabled).toBe(true);

    // Toggle to disabled
    await providersPage.toggleKeyEnabled(keyData.name);
    await expect
        .poll(async () => providersPage.getKeyEnabledState(keyData.name), {
            timeout: 10000,
        })
      .toBe(false);
    isEnabled = await providersPage.getKeyEnabledState(keyData.name);
    expect(isEnabled).toBe(false);
  });

  test("should display Allowed Models field when adding a key", async ({
    providersPage,
  }) => {
    await providersPage.addKeyBtn.click();
    await expect(providersPage.keyForm).toBeVisible();

    const allowedModels = providersPage.page.getByTestId(
      "api-keys-models-multiselect",
    );
    await expect(allowedModels).toBeVisible();

    // "All Models" should be selected by default
    await expect(allowedModels.getByText("All Models")).toBeVisible();

    await providersPage.keyCancelBtn.click();
  });

  test("should display Blocked Models field when adding a key", async ({
    providersPage,
  }) => {
    await providersPage.addKeyBtn.click();
    await expect(providersPage.keyForm).toBeVisible();

    const blockedModelsField = providersPage.page.getByTestId(
      "apikey-blacklisted-models-field",
    );
    await expect(blockedModelsField).toBeVisible();

    const blockedModelsMultiselect = providersPage.page.getByTestId(
      "api-keys-blocked-models-multiselect",
    );
    await expect(blockedModelsMultiselect).toBeVisible();

    await providersPage.keyCancelBtn.click();
  });

  test.describe("AWS SageMaker keys", () => {
    test("should create, reopen and edit a key with explicit AWS credentials", async ({ providersPage, page }) => {
      const keyName = `SageMaker-Key-${Date.now()}`;
      const createdProvider = !(await providersPage.providerExists("sagemaker"));
      try {
        if (createdProvider) {
          await providersPage.addKnownProviderFromDropdown("sagemaker");
        } else {
          await providersPage.selectProvider("sagemaker");
        }

        await providersPage.addSageMakerKey({
          name: keyName,
          accessKey: "AKIAE2ESAGEMAKER0001",
          secretKey: "e2e-sagemaker-secret-key-0001",
          region: "us-east-1",
        });
        expect(await providersPage.keyExists(keyName)).toBe(true);

        // Reopening must detect the explicit-credentials tab from the stored config and show the
        // non-secret fields verbatim; the secret key comes back masked.
        await providersPage.openKeyEditor(keyName);
        await expect(page.getByTestId("apikey-sagemaker-explicit-credentials-tab")).toHaveAttribute("data-state", "active");
        await expect(page.getByTestId("apikey-sagemaker-region-input")).toHaveValue("us-east-1");
        await expect(page.getByTestId("apikey-sagemaker-secret-key-input")).toHaveValue(/.+/);
        await expect(page.getByTestId("apikey-sagemaker-secret-key-input")).not.toHaveValue("e2e-sagemaker-secret-key-0001");

        // Saving with the masked secrets untouched must keep the stored credentials.
        await page.getByTestId("apikey-sagemaker-region-input").fill("us-west-2");
        await providersPage.keySaveBtn.click();
        await providersPage.waitForSuccessToast();
        await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });

        await providersPage.openKeyEditor(keyName);
        await expect(page.getByTestId("apikey-sagemaker-region-input")).toHaveValue("us-west-2");
        // Both stored credentials must survive the save, still masked.
        await expect(page.getByTestId("apikey-sagemaker-access-key-input")).toHaveValue(/.+/);
        await expect(page.getByTestId("apikey-sagemaker-secret-key-input")).toHaveValue(/.+/);
        await expect(page.getByTestId("apikey-sagemaker-secret-key-input")).not.toHaveValue("e2e-sagemaker-secret-key-0001");
        await providersPage.keyCancelBtn.click();
        await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
      } finally {
        if (await providersPage.keyExists(keyName, 2000)) {
          await providersPage.deleteKey(keyName);
        }
        if (createdProvider && (await providersPage.providerExists("sagemaker"))) {
          await providersPage.deleteProvider("sagemaker", { skipToastWait: true });
          await expect(providersPage.getProviderItem("sagemaker")).toHaveCount(0, { timeout: 5000 });
        }
      }
    });
  });

  test.describe("Dagon keys", () => {
    // A step that fails while the key editor is open leaves the modal sheet over the providers
    // table, and cleanup's row-menu click would wait behind it until it times out. Close an open
    // option list and the editor first.
    const closeKeyEditor = async (page: Page, providersPage: ProvidersPage) => {
      if (await page.getByRole("listbox").isVisible()) {
        await page.keyboard.press("Escape");
      }
      if (await providersPage.keyForm.isVisible()) {
        await providersPage.keyCancelBtn.click();
        await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
      }
    };

    // The Dagon key form offers the Anthropic-endpoints switch; the choice must be saved on the
    // key and shown again when the editor is reopened after a reload, in both directions.
    test("should save and reload the key's use_anthropic_endpoints setting", async ({ providersPage, page, request }) => {
      const keyName = `Dagon-Key-${Date.now()}`;
      const createdProvider = !(await providersPage.providerExists("dagon"));
      const savedSetting = async () => {
        const response = await request.get("/api/providers/dagon/keys");
        expect(response.ok(), await response.text()).toBeTruthy();
        const body = await response.json();
        const saved = (body.keys as Array<{ name: string; use_anthropic_endpoints?: boolean }>).find((k) => k.name === keyName);
        expect(saved, `key ${keyName} was not saved`).toBeTruthy();
        return saved?.use_anthropic_endpoints ?? false;
      };
      const reopenAfterReload = async () => {
        await page.reload();
        await providersPage.selectProvider("dagon");
        await providersPage.openKeyEditor(keyName);
      };
      const anthropicSwitch = page.getByTestId("key-switch-use-anthropic-endpoints");

      try {
        if (createdProvider) {
          await providersPage.addKnownProviderFromDropdown("dagon");
        }
        await providersPage.selectProvider("dagon");

        await providersPage.dismissToasts();
        await providersPage.addKeyBtn.click();
        await expect(providersPage.keyForm).toBeVisible();
        await page.getByLabel("Name", { exact: true }).fill(keyName);
        await page.getByLabel("API Key").fill("dagon-e2e-test-key");
        await expect(anthropicSwitch).toHaveAttribute("data-state", "unchecked");
        await anthropicSwitch.click();
        await expect(anthropicSwitch).toHaveAttribute("data-state", "checked");
        await providersPage.keySaveBtn.click();
        await providersPage.waitForSuccessToast();
        await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
        expect(await savedSetting()).toBe(true);

        await reopenAfterReload();
        await expect(anthropicSwitch).toHaveAttribute("data-state", "checked");

        // Turning it off must persist too, not fall back to the stored "on".
        await anthropicSwitch.click();
        await expect(anthropicSwitch).toHaveAttribute("data-state", "unchecked");
        await providersPage.keySaveBtn.click();
        await providersPage.waitForSuccessToast();
        await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
        expect(await savedSetting()).toBe(false);

        await reopenAfterReload();
        await expect(anthropicSwitch).toHaveAttribute("data-state", "unchecked");
        await providersPage.keyCancelBtn.click();
        await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
      } finally {
        await closeKeyEditor(page, providersPage);
        if (await providersPage.keyExists(keyName, 2000)) {
          await providersPage.deleteKey(keyName);
        }
        if (createdProvider && (await providersPage.providerExists("dagon"))) {
          await providersPage.deleteProvider("dagon", { skipToastWait: true });
          await expect(providersPage.getProviderItem("dagon")).toHaveCount(0, { timeout: 5000 });
        }
      }
    });

    // A Dagon deployment can override the key's Anthropic-endpoints choice. Each override state
    // (on, off, back to the key setting) must be saved on the alias and shown again after a reload.
    test("should save and reload a deployment's use_anthropic_endpoints override", async ({ providersPage, page, request }) => {
      const keyName = `Dagon-Deployment-${Date.now()}`;
      const alias = "dagon-e2e-deployment";
      const createdProvider = !(await providersPage.providerExists("dagon"));
      const override = page.getByTestId("deployment-use-anthropic-endpoints");
      const savedKey = async () => {
        const response = await request.get("/api/providers/dagon/keys");
        expect(response.ok(), await response.text()).toBeTruthy();
        const body = await response.json();
        const saved = (
          body.keys as Array<{ name: string; use_anthropic_endpoints?: boolean; aliases?: Record<string, { use_anthropic_endpoints?: boolean }> }>
        ).find((k) => k.name === keyName);
        expect(saved, `key ${keyName} was not saved`).toBeTruthy();
        return saved!;
      };
      const editAfterReload = async () => {
        await page.reload();
        await providersPage.selectProvider("dagon");
        await providersPage.dismissToasts();
        await providersPage.openKeyEditor(keyName);
        await page.getByTestId(`deployment-expand-${alias}`).click();
      };
      const selectOverride = async (label: string) => {
        await override.click();
        await page.getByRole("option", { name: label, exact: true }).click();
      };
      const save = async () => {
        await providersPage.keySaveBtn.click();
        await providersPage.waitForSuccessToast();
        await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
      };

      try {
        if (createdProvider) {
          // The key is posted through the API next, so create the provider the same way: the
          // dropdown's create request can still be in flight when that key request is sent.
          const added = await request.post("/api/providers", { data: { provider: "dagon" } });
          expect(added.ok(), await added.text()).toBeTruthy();
        }
        const created = await request.post("/api/providers/dagon/keys", {
          data: {
            name: keyName,
            value: "dagon-e2e-test-key",
            models: ["*"],
            weight: 1,
            aliases: { [alias]: { model_id: "abliterated-model" } },
          },
        });
        expect(created.ok(), await created.text()).toBeTruthy();

        await editAfterReload();
        await expect(override).toContainText("Use key setting");
        await selectOverride("On");
        await save();
        let key = await savedKey();
        expect(key.aliases?.[alias]?.use_anthropic_endpoints).toBe(true);
        expect(key.use_anthropic_endpoints ?? false).toBe(false);

        await editAfterReload();
        await expect(override).toContainText("On");
        await selectOverride("Off");
        await save();
        key = await savedKey();
        expect(key.aliases?.[alias]?.use_anthropic_endpoints).toBe(false);

        await editAfterReload();
        await expect(override).toContainText("Off");
        await selectOverride("Use key setting");
        await save();
        key = await savedKey();
        expect(key.aliases?.[alias]).toBeTruthy();
        expect(key.aliases?.[alias]?.use_anthropic_endpoints).toBeUndefined();

        await editAfterReload();
        await expect(override).toContainText("Use key setting");
        await providersPage.keyCancelBtn.click();
        await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
      } finally {
        await closeKeyEditor(page, providersPage);
        if (await providersPage.keyExists(keyName, 2000)) {
          await providersPage.deleteKey(keyName);
        }
        if (createdProvider && (await providersPage.providerExists("dagon"))) {
          await providersPage.deleteProvider("dagon", { skipToastWait: true });
          await expect(providersPage.getProviderItem("dagon")).toHaveCount(0, { timeout: 5000 });
        }
      }
    });
  });

  test.describe("GitHub Copilot sign in with GitHub", () => {
    let addedCopilotProvider = false;

    test.beforeEach(async ({ providersPage }) => {
      if (!(await providersPage.providerExists("github-copilot"))) {
        await providersPage.addKnownProviderFromDropdown("github-copilot");
        addedCopilotProvider = true;
      }
      await providersPage.selectProvider("github-copilot");
    });

    test.afterAll(async ({ request }) => {
      if (addedCopilotProvider) {
        await request.delete("/api/providers/github-copilot");
      }
    });

    // GitHub is mocked at the gateway's sign-in endpoints: the device flow itself needs a person
    // to approve on github.com. This pins the form side: the code is shown, polling finishes, the
    // returned token lands in the key's value, and the key saves with it.
    test("should sign in with the device flow and save the returned token as the key's value", async ({
      providersPage,
      request,
    }) => {
      const page = providersPage.page;

      await page.route("**/api/providers/github-copilot/sign-in/poll", async (route) => {
        await route.fulfill({ json: { status: "complete", token: "ghu_e2e_signed_in", login: "octocat" } });
      });
      await page.route("**/api/providers/github-copilot/sign-in", async (route) => {
        await route.fulfill({
          json: {
            device_code: "dc_e2e",
            user_code: "WDJB-MJHT",
            verification_uri: "https://github.com/login/device",
            expires_in: 900,
            interval: 1,
          },
        });
      });

      const keyName = `Copilot-Sign-In-${Date.now()}`;
      managementKeys.push(keyName);
      await providersPage.startCopilotSignIn({ name: keyName });

      await expect(page.getByTestId("copilot-sign-in-user-code")).toHaveText("WDJB-MJHT");
      await expect(page.getByTestId("copilot-sign-in-verification-link")).toHaveAttribute(
        "href",
        "https://github.com/login/device",
      );
      await expect(page.getByTestId("copilot-sign-in-status")).toContainText("Signed in as @octocat", { timeout: 10000 });
      await expect(page.getByTestId("key-input-copilot-token")).toHaveValue("ghu_e2e_signed_in");

      await providersPage.keySaveBtn.click();
      await providersPage.waitForSuccessToast();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });

      const response = await request.get("/api/providers/github-copilot/keys");
      expect(response.ok(), await response.text()).toBeTruthy();
      const body = await response.json();
      const saved = (body.keys as Array<{ name: string; value?: { value?: string } }>).find((k) => k.name === keyName);
      expect(saved?.value?.value, "the signed-in token was not saved as the key's value").toBeTruthy();
    });
  });
});
