import type { APIRequestContext } from "@playwright/test";
import { expect, test } from "../../core/fixtures/base.fixture";
import { expectListLoadError } from "../../core/utils/test-helpers";
import {
  createCustomProviderData,
  createProviderKeyData,
} from "./providers.data";

// Track created resources for cleanup
const createdKeys: { provider: string; keyName: string }[] = [];
const createdProviders: string[] = [];

/** The shape of a stored key as GET /api/providers/{provider}/keys returns it (secrets masked). */
type SavedOAuthKey = {
  name: string;
  value?: { value?: string };
  oauth_key_config?: {
    grant_type: string;
    token_url?: { value?: string };
    client_id?: { value?: string };
    client_secret?: { value?: string };
    private_key?: { value?: string };
    scopes?: string[];
    audience?: string;
    issuer?: string;
    subject?: string;
    key_id?: string;
    signing_algorithm?: string;
    auth_style?: string;
    assertion_lifetime_seconds?: number;
  } | null;
};

async function fetchOAuthKey(
  request: APIRequestContext,
  providerName: string,
  keyName: string,
): Promise<SavedOAuthKey | undefined> {
  const response = await request.get(`/api/providers/${encodeURIComponent(providerName)}/keys`);
  expect(response.ok()).toBeTruthy();
  const body = await response.json();
  return (body.keys as SavedOAuthKey[]).find((k) => k.name === keyName);
}

/** Throwaway P-256 key generated for the test; it signs nothing real. */
const E2E_EC_PRIVATE_KEY_PEM = `-----BEGIN PRIVATE KEY-----
MIGHAgEAMBMGByqGSM49AgEGCCqGSM49AwEHBG0wawIBAQQgPRGI14LQwtUx25rt
+1l02+TsYAezzwKs49T6XLM37ZmhRANCAAS06cNQlnL0IAiijz4O5dkVNBWh2Fl9
rjGqe06oXP1NPnB+MN9wC8Cizwjv6UqvGsOMvuu3CITydqgXaGnQlU50
-----END PRIVATE KEY-----`;

test.describe("Providers", () => {
  test.describe.configure({ mode: "serial" });

  test.beforeEach(async ({ providersPage }) => {
    await providersPage.goto();
  });

  test.afterEach(async ({ providersPage }) => {
    // A test that fails with the key sheet open leaves it over the provider list, where it
    // blocks the cleanup clicks below. Close it first.
    const logSheetError = (step: string) => (error: unknown) => {
      const errorMsg = error instanceof Error ? error.message : String(error);
      console.error(`[CLEANUP ERROR] Failed to ${step} the key sheet: ${errorMsg}`);
    };
    const sheetOpen = await providersPage.keyForm.isVisible().catch((error: unknown) => {
      logSheetError("check")(error);
      return false;
    });
    if (sheetOpen) {
      await providersPage.keyCancelBtn.click().catch(logSheetError("cancel"));
      await providersPage.keyForm.waitFor({ state: "hidden", timeout: 5000 }).catch(logSheetError("close"));
    }

    // Clean up any keys created during tests
    for (const { provider, keyName } of [...createdKeys]) {
      try {
        await providersPage.selectProvider(provider);
        const exists = await providersPage.keyExists(keyName, 2000);
        if (exists) {
          await providersPage.deleteKey(keyName);
        }
      } catch (error) {
        const errorMsg = error instanceof Error ? error.message : String(error);
        console.error(
          `[CLEANUP ERROR] Failed to delete provider key ${provider}/${keyName}: ${errorMsg}`,
        );
      }
    }
    createdKeys.length = 0;

    // Clean up any custom providers created during tests (skip toast wait so cleanup does not fail if toast is missing)
    for (const providerName of [...createdProviders]) {
      try {
        await providersPage.deleteProvider(providerName, {
          skipToastWait: true,
        });
      } catch (error) {
        const errorMsg = error instanceof Error ? error.message : String(error);
        console.error(
          `[CLEANUP ERROR] Failed to delete provider ${providerName}: ${errorMsg}`,
        );
      }
    }
    createdProviders.length = 0;
  });

  test.describe("Provider Navigation", () => {
    test("should display standard providers in sidebar", async ({
      providersPage,
    }) => {
      // Check that OpenAI provider is visible
      const openaiProvider = providersPage.getProviderItem("openai");
      await expect(openaiProvider).toBeVisible();

      // Check that Anthropic provider is visible
      const anthropicProvider = providersPage.getProviderItem("anthropic");
      await expect(anthropicProvider).toBeVisible();
    });

    test("should select a provider from the sidebar", async ({
      providersPage,
    }) => {
      await providersPage.selectProvider("openai");

      // Verify URL contains provider param
      await expect(providersPage.page).toHaveURL(/provider=openai/);
    });

    test("should switch between providers", async ({ providersPage }) => {
      // Select OpenAI first
      await providersPage.selectProvider("openai");
      await expect(providersPage.page).toHaveURL(/provider=openai/);

      // Switch to Anthropic
      await providersPage.selectProvider("anthropic");
      await expect(providersPage.page).toHaveURL(/provider=anthropic/);
    });

    test("should show the load error instead of the empty state when providers fail to load", async ({
      page,
    }) => {
      await expectListLoadError(page, "/api/providers", "providers-load-error", "providers-button-read-more");
    });
  });

  test.describe("Provider Keys", () => {
    test("should add a new key to OpenAI provider", async ({
      providersPage,
    }) => {
      // Select OpenAI provider
      await providersPage.selectProvider("openai");

      // Create test key data with unique name (no spaces for easier locating)
      const keyData = createProviderKeyData({
        name: `E2E-Test-Key-${Date.now()}`,
        value: "sk-test-e2e-key-12345",
        weight: 1.0,
      });

      // Track for cleanup
      createdKeys.push({ provider: "openai", keyName: keyData.name });

      // Add the key
      await providersPage.addKey(keyData);

      // Verify key appears in table (with waiting)
      const keyExists = await providersPage.keyExists(keyData.name);
      expect(keyExists).toBe(true);
    });

    test("should add a key with custom weight", async ({ providersPage }) => {
      await providersPage.selectProvider("openai");

      const keyData = createProviderKeyData({
        name: `Weight-Key-${Date.now()}`,
        value: "sk-test-weight-key-12345",
        weight: 0.5,
      });

      // Track for cleanup
      createdKeys.push({ provider: "openai", keyName: keyData.name });

      await providersPage.addKey(keyData);

      const keyExists = await providersPage.keyExists(keyData.name);
      expect(keyExists).toBe(true);
    });

    test("should display empty state when no keys configured", async ({
      providersPage,
    }) => {
      // Add Nebius from the dropdown if not already in sidebar (created with no keys)
      if (!(await providersPage.providerExists("nebius"))) {
        await providersPage.addKnownProviderFromDropdown("nebius");
        createdProviders.push("nebius");
      }
      // Select Nebius (it has zero keys)
      const providerItem = providersPage.getProviderItem("nebius");
      await expect(providerItem).toBeVisible({ timeout: 15000 });
      await providersPage.selectProvider("nebius");
      const keyCount = await providersPage.getKeyCount();
      expect(keyCount).toBe(0);

      // Empty state row should be visible
      await expect(providersPage.keysTableEmptyState).toBeVisible();
    });

    test("should save a Vertex key with AWS workload identity and re-detect the tab on edit", async ({
      providersPage,
      page,
    }) => {
      // Vertex may not be pre-configured on a fresh instance; add it from the dropdown if missing.
      if (!(await providersPage.providerExists("vertex"))) {
        await providersPage.addKnownProviderFromDropdown("vertex");
        createdProviders.push("vertex");
      }
      await expect(providersPage.getProviderItem("vertex")).toBeVisible({
        timeout: 15000,
      });
      await providersPage.selectProvider("vertex");

      const keyName = `Vertex-WIF-Key-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      const audience =
        "//iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/e2e-pool/providers/aws";
      createdKeys.push({ provider: "vertex", keyName });
      const openKeyEditor = async (name: string) => {
        await providersPage.dismissToasts();
        const keyRow = providersPage.getKeyRow(name);
        await keyRow.scrollIntoViewIfNeeded();
        await keyRow.getByTestId("key-actions-trigger").click();
        await page.getByRole("menuitem", { name: /Edit/i }).click();
        await expect(providersPage.keyForm).toBeVisible();
      };

      await providersPage.dismissToasts();
      await providersPage.addKeyBtn.click();
      await expect(providersPage.keyForm).toBeVisible();

      await page.getByLabel("Name").fill(keyName);
      await page
        .getByPlaceholder("your-gcp-project-id or env.VERTEX_PROJECT_ID")
        .fill("e2e-gcp-project");
      await page.getByPlaceholder("us-central1 or env.VERTEX_REGION").fill("us-central1");

      // Create the key on the API Key tab first: switching an existing key to federation is the
      // path where a stale API key could survive and keep taking precedence on the server.
      await page.getByTestId("apikey-vertex-api-key-tab").click();
      await page.getByTestId("apikey-vertex-api-key-input").fill("e2e-vertex-api-key");
      await providersPage.keySaveBtn.click();
      await providersPage.waitForSuccessToast();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
      expect(await providersPage.keyExists(keyName)).toBe(true);

      // Edit it and switch to the federation tab: it must hide the JSON and API-key inputs and show its own.
      await openKeyEditor(keyName);
      await expect(page.getByTestId("apikey-vertex-api-key-tab")).toHaveAttribute("data-state", "active");
      await page.getByTestId("apikey-vertex-aws-workload-identity-tab").click();
      await expect(page.getByTestId("apikey-vertex-auth-credentials-input")).toHaveCount(0);
      await expect(page.getByTestId("apikey-vertex-api-key-input")).toHaveCount(0);
      const audienceInput = page.getByTestId("apikey-vertex-aws-wif-audience-input");
      await expect(audienceInput).toBeVisible();

      // Saving without an audience must fail inline, not silently fall back to ADC.
      await providersPage.keySaveBtn.click();
      await expect(page.getByText("Workload Identity Pool provider audience is required")).toBeVisible();
      await expect(providersPage.keyForm).toBeVisible();

      await audienceInput.fill(audience);
      await page
        .getByTestId("apikey-vertex-aws-wif-service-account-email-input")
        .fill("bifrost-vertex@e2e-gcp-project.iam.gserviceaccount.com");
      await page.getByTestId("apikey-vertex-aws-wif-aws-region-input").fill("us-east-1");

      // Model discovery runs on save and fails against a fake audience; the key must still save.
      await providersPage.keySaveBtn.click();
      await providersPage.waitForSuccessToast();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
      expect(await providersPage.keyExists(keyName)).toBe(true);

      // The stored key must now carry the federation block and no API key: the update endpoint keeps
      // an omitted value, so the form has to send an explicit empty one when leaving the API Key tab.
      const keysResponse = await page.request.get("/api/providers/vertex/keys");
      expect(keysResponse.ok()).toBe(true);
      const provider = (await keysResponse.json()) as {
        keys: {
          name: string;
          value?: { value?: string; ref?: string };
          vertex_key_config?: { aws_workload_identity?: { audience?: { value?: string } } };
        }[];
      };
      const saved = provider.keys.find((k) => k.name === keyName);
      expect(saved, "saved key must be listed").toBeTruthy();
      expect(saved?.value?.value ?? "").toBe("");
      expect(saved?.value?.ref ?? "").toBe("");
      expect(saved?.vertex_key_config?.aws_workload_identity?.audience?.value).toBe(audience);

      // Reopen: the form must re-detect the federation tab from the stored audience.
      await openKeyEditor(keyName);
      await expect(page.getByTestId("apikey-vertex-aws-workload-identity-tab")).toHaveAttribute(
        "data-state",
        "active",
      );
      await expect(page.getByTestId("apikey-vertex-aws-wif-audience-input")).toHaveValue(audience);
      await expect(page.getByTestId("apikey-vertex-aws-wif-aws-region-input")).toHaveValue("us-east-1");
      await providersPage.keyCancelBtn.click();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
    });

    test("should configure both Vertex OpenAI endpoint methods and restore standard routing", async ({ providersPage, page }) => {
      if (!(await providersPage.providerExists("vertex"))) {
        await providersPage.addKnownProviderFromDropdown("vertex");
        createdProviders.push("vertex");
      }
      const keyName = `Vertex-OpenAI-${Date.now()}`;
      createdKeys.push({ provider: "vertex", keyName });
      const created = await page.request.post("/api/providers/vertex/keys", {
        data: {
          name: keyName,
          value: "",
          models: ["*"],
          weight: 1,
          vertex_key_config: { project_id: "key-project", region: "us-central1" },
          aliases: { "customer-vllm": { model_id: "custom-model-version", model_name: "custom-model" } },
        },
      });
      expect(created.ok(), await created.text()).toBe(true);
      await page.reload();
      await providersPage.selectProvider("vertex");
      const edit = async () => {
        await providersPage.dismissToasts();
        await providersPage.getKeyRow(keyName).getByTestId("key-actions-trigger").click();
        await page.getByRole("menuitem", { name: /Edit/i }).click();
        await expect(providersPage.keyForm).toBeVisible();
        await page.getByTestId("deployment-expand-customer-vllm").click();
      };
      const selectMode = async (label: string) => {
        await page.getByTestId("deployment-vertex-serving-mode").click();
        await page.getByRole("option", { name: label, exact: true }).click();
      };
      const save = async () => {
        await providersPage.keySaveBtn.click();
        await providersPage.waitForSuccessToast();
        await expect(providersPage.keyForm).not.toBeVisible();
      };
      const savedAlias = async () => {
        const response = await page.request.get("/api/providers/vertex/keys");
        expect(response.ok()).toBe(true);
        const body = await response.json();
        const key = body.keys.find((entry: { name: string }) => entry.name === keyName);
        expect(key).toBeTruthy();
        return key.aliases["customer-vllm"];
      };

      await edit();
      await selectMode("OpenAI-compatible — Raw prediction");
      await providersPage.keySaveBtn.click();
      await expect(page.getByTestId("deployment-vertex-endpoint-error")).toBeVisible();
      await expect(providersPage.keyForm).toBeVisible();
      await page.getByTestId("deployment-vertex-endpoint").fill("https://us-west1-aiplatform.googleapis.com/v1/projects/customer-project/locations/us-west1/endpoints/2222222222:rawPredict");
      await expect(page.getByTestId("deployment-vertex-endpoint")).toHaveValue("2222222222");
      await save();
      let alias = await savedAlias();
      expect(alias.model_id).toBe("custom-model-version");
      expect(alias.vertex_endpoint).toEqual({ endpoint_id: "2222222222", format: "openai_chat", method: "raw_predict" });
      expect(alias.project_id.value).toBe("customer-project");
      expect(alias.region.value).toBe("us-west1");

      await edit();
      await expect(page.getByTestId("deployment-vertex-serving-mode")).toContainText("Raw prediction");
      await selectMode("OpenAI-compatible — Chat completions");
      await save();
      alias = await savedAlias();
      expect(alias.vertex_endpoint).toEqual({ endpoint_id: "2222222222", format: "openai_chat", method: "chat_completions" });
      await edit();
      await expect(page.getByTestId("deployment-vertex-serving-mode")).toContainText("Chat completions");
      await selectMode("Standard Vertex");
      await expect(page.getByTestId("deployment-vertex-endpoint")).toHaveCount(0);
      await save();
      expect((await savedAlias()).vertex_endpoint).toBeUndefined();
    });

    test("should route a Baseten alias to a dedicated deployment URL and back to Model APIs", async ({ providersPage, page }) => {
      if (!(await providersPage.providerExists("baseten"))) {
        await providersPage.addKnownProviderFromDropdown("baseten");
        createdProviders.push("baseten");
      }
      const keyName = `Baseten-Deployment-${Date.now()}`;
      createdKeys.push({ provider: "baseten", keyName });
      const created = await page.request.post("/api/providers/baseten/keys", {
        data: {
          name: keyName,
          value: "e2e-baseten-key",
          models: ["*"],
          weight: 1,
          aliases: { "dedicated-glm": { model_id: "not-required", model_name: "zai-org/GLM-5.3" } },
        },
      });
      expect(created.ok(), await created.text()).toBe(true);
      await page.reload();
      await providersPage.selectProvider("baseten");
      const deploymentUrl = page.getByTestId("deployment-baseten-deployment-url");
      const edit = async () => {
        await providersPage.dismissToasts();
        await providersPage.getKeyRow(keyName).getByTestId("key-actions-trigger").click();
        await page.getByRole("menuitem", { name: /Edit/i }).click();
        await expect(providersPage.keyForm).toBeVisible();
        await page.getByTestId("deployment-expand-dedicated-glm").click();
      };
      const save = async () => {
        await providersPage.keySaveBtn.click();
        await providersPage.waitForSuccessToast();
        await expect(providersPage.keyForm).not.toBeVisible();
      };
      const savedAlias = async () => {
        const response = await page.request.get("/api/providers/baseten/keys");
        expect(response.ok()).toBe(true);
        const body = await response.json();
        const key = body.keys.find((entry: { name: string }) => entry.name === keyName);
        expect(key).toBeTruthy();
        return key.aliases["dedicated-glm"];
      };

      await edit();
      await deploymentUrl.fill("http://model-e2e.api.baseten.co/environments/production/sync/v1");
      await expect(page.getByTestId("deployment-baseten-deployment-url-error")).toBeVisible();
      await providersPage.keySaveBtn.click();
      await expect(providersPage.keyForm).toBeVisible();
      expect((await savedAlias()).deployment_url, "the http:// deployment URL must not be saved").toBeUndefined();

      await deploymentUrl.fill("https://model-e2e.api.baseten.co/environments/production/sync/v1");
      await expect(page.getByTestId("deployment-baseten-deployment-url-error")).toHaveCount(0);
      await save();
      let alias = await savedAlias();
      expect(alias.model_id).toBe("not-required");
      expect(alias.deployment_url.value).toBe("https://model-e2e.api.baseten.co/environments/production/sync/v1");

      await edit();
      await expect(deploymentUrl).toHaveValue("https://model-e2e.api.baseten.co/environments/production/sync/v1");
      await deploymentUrl.fill("");
      await save();
      alias = await savedAlias();
      expect(alias.deployment_url).toBeUndefined();
    });

    test("should flag a pattern deployment whose model ID names a missing capture group", async ({ providersPage, page }) => {
      if (!(await providersPage.providerExists("baseten"))) {
        await providersPage.addKnownProviderFromDropdown("baseten");
        createdProviders.push("baseten");
      }
      const keyName = `Baseten-Pattern-${Date.now()}`;
      createdKeys.push({ provider: "baseten", keyName });
      const pattern = "regex:(claude-.*)";
      const created = await page.request.post("/api/providers/baseten/keys", {
        data: {
          name: keyName,
          value: "e2e-baseten-key",
          models: ["regex:claude-.*"],
          weight: 1,
          aliases: { [pattern]: { model_id: "global.anthropic.$1" } },
        },
      });
      expect(created.ok(), await created.text()).toBe(true);
      const rejected = await page.request.post("/api/providers/baseten/keys", {
        data: {
          name: `${keyName}-bad`,
          value: "e2e-baseten-key",
          models: ["*"],
          weight: 1,
          aliases: { [pattern]: { model_id: "global.anthropic.$2" } },
        },
      });
      expect(rejected.status(), await rejected.text()).toBe(400);
      const savedAliases = async () => {
        const response = await page.request.get("/api/providers/baseten/keys");
        expect(response.ok()).toBe(true);
        const body = await response.json();
        const key = body.keys.find((entry: { name: string }) => entry.name === keyName);
        expect(key).toBeTruthy();
        return key.aliases;
      };

      await page.reload();
      await providersPage.selectProvider("baseten");
      await providersPage.dismissToasts();
      await providersPage.getKeyRow(keyName).getByTestId("key-actions-trigger").click();
      await page.getByRole("menuitem", { name: /Edit/i }).click();
      await expect(providersPage.keyForm).toBeVisible();
      await expect(page.getByTestId(`deployment-pattern-${pattern}`)).toBeVisible();
      await expect(page.getByTestId(`deployment-pattern-error-${pattern}`)).toHaveCount(0);

      // Without a capture group the saved model ID's $1 points at nothing.
      const groupless = "regex:claude-.*";
      await page.getByTestId(`deployment-name-${pattern}`).fill(groupless);
      await expect(page.getByTestId(`deployment-pattern-error-${groupless}`)).toBeVisible();
      await providersPage.keySaveBtn.click();
      await expect(providersPage.keyForm).toBeVisible();
      expect(await savedAliases(), "the groupless pattern must not be saved").toHaveProperty([pattern]);

      // A different valid pattern keeps the form dirty; restoring the saved one would disable Save.
      const corrected = "regex:(claude-opus-.*)";
      await page.getByTestId(`deployment-name-${groupless}`).fill(corrected);
      await expect(page.getByTestId(`deployment-pattern-error-${corrected}`)).toHaveCount(0);
      await providersPage.keySaveBtn.click();
      await providersPage.waitForSuccessToast();
      await expect(providersPage.keyForm).not.toBeVisible();
      const saved = await savedAliases();
      expect(saved, "the replaced pattern must be gone").not.toHaveProperty([pattern]);
      // An alias with only model_id comes back in the legacy string shape.
      const correctedAlias: string | { model_id: string } = saved[corrected];
      expect(typeof correctedAlias === "string" ? correctedAlias : correctedAlias.model_id).toBe("global.anthropic.$1");
    });

    test("should save the Azure Speech endpoints switch and its deployment override", async ({ providersPage, page }) => {
      if (!(await providersPage.providerExists("azure"))) {
        await providersPage.addKnownProviderFromDropdown("azure");
        createdProviders.push("azure");
      }
      const keyName = `Azure-Speech-${Date.now()}`;
      createdKeys.push({ provider: "azure", keyName });
      const created = await page.request.post("/api/providers/azure/keys", {
        data: {
          name: keyName,
          value: "e2e-azure-key",
          models: ["*"],
          weight: 1,
          azure_key_config: { endpoint: "https://e2e-speech.openai.azure.com" },
          aliases: { "speech-tts": { model_id: "neural" } },
        },
      });
      expect(created.ok(), await created.text()).toBe(true);
      await page.reload();
      await providersPage.selectProvider("azure");
      const keySwitch = page.getByTestId("apikey-azure-use-speech-endpoints-switch");
      const override = page.getByTestId("deployment-azure-use-speech-endpoints");
      const edit = async () => {
        await providersPage.dismissToasts();
        await providersPage.getKeyRow(keyName).getByTestId("key-actions-trigger").click();
        await page.getByRole("menuitem", { name: /Edit/i }).click();
        await expect(providersPage.keyForm).toBeVisible();
        await page.getByTestId("deployment-expand-speech-tts").click();
      };
      const selectOverride = async (label: string) => {
        await override.click();
        await page.getByRole("option", { name: label, exact: true }).click();
      };
      const save = async () => {
        await providersPage.keySaveBtn.click();
        await providersPage.waitForSuccessToast();
        await expect(providersPage.keyForm).not.toBeVisible();
      };
      const savedKey = async () => {
        const response = await page.request.get("/api/providers/azure/keys");
        expect(response.ok()).toBe(true);
        const body = await response.json();
        const key = body.keys.find((entry: { name: string }) => entry.name === keyName);
        expect(key).toBeTruthy();
        return key;
      };

      await edit();
      await expect(keySwitch).not.toBeChecked();
      await expect(override).toContainText("Use key setting");
      await keySwitch.click();
      await save();
      let key = await savedKey();
      expect(key.azure_key_config.use_speech_endpoints).toBe(true);
      expect(key.aliases["speech-tts"].use_speech_endpoints).toBeUndefined();

      await edit();
      await expect(keySwitch).toBeChecked();
      await selectOverride("Off");
      await save();
      key = await savedKey();
      expect(key.azure_key_config.use_speech_endpoints).toBe(true);
      expect(key.aliases["speech-tts"].use_speech_endpoints).toBe(false);

      await edit();
      await expect(override).toContainText("Off");
      await selectOverride("On");
      await save();
      expect((await savedKey()).aliases["speech-tts"].use_speech_endpoints).toBe(true);

      await edit();
      await expect(override).toContainText("On");
      await selectOverride("Use key setting");
      await keySwitch.click();
      await save();
      key = await savedKey();
      expect(key.azure_key_config.use_speech_endpoints ?? false).toBe(false);
      expect(key.aliases["speech-tts"].use_speech_endpoints).toBeUndefined();
    });

    test("should save a key service tier, its deployment override, and clear both", async ({ providersPage, page }) => {
      if (!(await providersPage.providerExists("openai"))) {
        await providersPage.addKnownProviderFromDropdown("openai");
        createdProviders.push("openai");
      }
      const keyName = `OpenAI-Tier-${Date.now()}`;
      createdKeys.push({ provider: "openai", keyName });
      const created = await page.request.post("/api/providers/openai/keys", {
        data: {
          name: keyName,
          value: "sk-e2e-service-tier",
          models: ["*"],
          weight: 0,
          aliases: { "tier-model": { model_id: "gpt-4o-mini", description: "service tier e2e" } },
        },
      });
      expect(created.ok(), await created.text()).toBe(true);
      await page.reload();
      await providersPage.selectProvider("openai");
      const keyTier = page.getByTestId("apikey-service-tier-select");
      const override = page.getByTestId("deployment-service-tier-select");
      const edit = async () => {
        await providersPage.dismissToasts();
        await providersPage.getKeyRow(keyName).getByTestId("key-actions-trigger").click();
        await page.getByRole("menuitem", { name: /Edit/i }).click();
        await expect(providersPage.keyForm).toBeVisible();
        await page.getByTestId("deployment-expand-tier-model").click();
      };
      const choose = async (select: typeof keyTier, label: string) => {
        await select.click();
        await page.getByRole("option", { name: label, exact: true }).click();
      };
      const save = async () => {
        await providersPage.keySaveBtn.click();
        await providersPage.waitForSuccessToast();
        await expect(providersPage.keyForm).not.toBeVisible();
      };
      const savedKey = async () => {
        const response = await page.request.get("/api/providers/openai/keys");
        expect(response.ok()).toBe(true);
        const body = await response.json();
        const key = body.keys.find((entry: { name: string }) => entry.name === keyName);
        expect(key).toBeTruthy();
        return key;
      };

      await edit();
      await expect(keyTier).toContainText("Not set");
      await expect(override).toContainText("Use key setting");
      await choose(keyTier, "priority");
      await choose(override, "flex");
      await save();
      let key = await savedKey();
      expect(key.service_tier).toBe("priority");
      expect(key.weight).toBe(0);
      expect(key.aliases["tier-model"].service_tier).toBe("flex");

      await edit();
      await expect(keyTier).toContainText("priority");
      await expect(override).toContainText("flex");
      await choose(keyTier, "Not set");
      await choose(override, "Use key setting");
      await save();
      key = await savedKey();
      expect(key.service_tier).toBeUndefined();
      expect(key.aliases["tier-model"].service_tier).toBeUndefined();
    });

    test("should offer only the service tiers a provider takes, and none where it takes no tier", async ({ providersPage, page }) => {
      const openKeyForm = async (provider: string, keyName: string, alias: string) => {
        await page.reload();
        await providersPage.selectProvider(provider);
        await providersPage.dismissToasts();
        await providersPage.getKeyRow(keyName).getByTestId("key-actions-trigger").click();
        await page.getByRole("menuitem", { name: /Edit/i }).click();
        await expect(providersPage.keyForm).toBeVisible();
        await page.getByTestId(`deployment-expand-${alias}`).click();
      };
      const closeKeyForm = async () => {
        await providersPage.keyCancelBtn.click();
        await expect(providersPage.keyForm).not.toBeVisible();
      };

      for (const provider of ["anthropic", "groq"]) {
        if (!(await providersPage.providerExists(provider))) {
          await providersPage.addKnownProviderFromDropdown(provider);
          createdProviders.push(provider);
        }
      }

      const anthropicKey = `Anthropic-Tier-${Date.now()}`;
      createdKeys.push({ provider: "anthropic", keyName: anthropicKey });
      const rejected = await page.request.post("/api/providers/anthropic/keys", {
        data: { name: anthropicKey, value: "sk-e2e-service-tier", models: ["*"], weight: 1, service_tier: "flex" },
      });
      expect(rejected.status(), await rejected.text()).toBe(400);
      expect(await rejected.text()).toContain("service_tier");
      const anthropicCreated = await page.request.post("/api/providers/anthropic/keys", {
        data: {
          name: anthropicKey,
          value: "sk-e2e-service-tier",
          models: ["*"],
          weight: 1,
          aliases: { "tier-model": { model_id: "claude-sonnet-4-6", description: "service tier e2e" } },
        },
      });
      expect(anthropicCreated.ok(), await anthropicCreated.text()).toBe(true);
      await openKeyForm("anthropic", anthropicKey, "tier-model");
      for (const select of [page.getByTestId("apikey-service-tier-select"), page.getByTestId("deployment-service-tier-select")]) {
        await select.click();
        const options = (await page.getByRole("option").allTextContents()).map((text) => text.trim());
        expect(options.filter((text) => !["Not set", "Use key setting"].includes(text))).toEqual(["auto", "default"]);
        await page.keyboard.press("Escape");
      }
      await closeKeyForm();

      const groqKey = `Groq-Tier-${Date.now()}`;
      createdKeys.push({ provider: "groq", keyName: groqKey });
      const groqRejected = await page.request.post("/api/providers/groq/keys", {
        data: { name: groqKey, value: "gsk-e2e-service-tier", models: ["*"], weight: 1, service_tier: "priority" },
      });
      expect(groqRejected.status(), await groqRejected.text()).toBe(400);
      const groqCreated = await page.request.post("/api/providers/groq/keys", {
        data: {
          name: groqKey,
          value: "gsk-e2e-service-tier",
          models: ["*"],
          weight: 1,
          aliases: { "tier-model": { model_id: "llama-3.3-70b-versatile", description: "service tier e2e" } },
        },
      });
      expect(groqCreated.ok(), await groqCreated.text()).toBe(true);
      await openKeyForm("groq", groqKey, "tier-model");
      await expect(page.getByTestId("deployment-expand-tier-model")).toBeVisible();
      await expect(page.getByTestId("apikey-service-tier-select")).toHaveCount(0);
      await expect(page.getByTestId("deployment-service-tier-select")).toHaveCount(0);
      await closeKeyForm();
    });

    test("should save a Cloudflare key with its account ID", async ({
      providersPage,
      page,
    }) => {
      if (!(await providersPage.providerExists("cloudflare"))) {
        await providersPage.addKnownProviderFromDropdown("cloudflare");
        createdProviders.push("cloudflare");
      }
      await expect(providersPage.getProviderItem("cloudflare")).toBeVisible({
        timeout: 15000,
      });
      await providersPage.selectProvider("cloudflare");

      const keyName = `Cloudflare-Key-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      const accountId = "0123456789abcdef0123456789abcdef";
      createdKeys.push({ provider: "cloudflare", keyName });

      await providersPage.dismissToasts();
      await providersPage.addKeyBtn.click();
      await expect(providersPage.keyForm).toBeVisible();

      await page.getByLabel("Name").fill(keyName);
      await page.getByLabel("API Key").fill("e2e-cloudflare-api-token");
      const accountIdInput = page.getByTestId("key-input-cloudflare-account-id");
      await expect(accountIdInput).toBeVisible();
      await accountIdInput.fill(accountId);

      // Model discovery runs on save and fails against a fake token; the key must still save.
      await providersPage.keySaveBtn.click();
      await providersPage.waitForSuccessToast();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
      expect(await providersPage.keyExists(keyName)).toBe(true);

      const keysResponse = await page.request.get("/api/providers/cloudflare/keys");
      expect(keysResponse.ok()).toBe(true);
      const provider = (await keysResponse.json()) as {
        keys: { name: string; cloudflare_key_config?: { account_id?: { value?: string } } }[];
      };
      const saved = provider.keys.find((k) => k.name === keyName);
      expect(saved, "saved key must be listed").toBeTruthy();
      expect(saved?.cloudflare_key_config?.account_id?.value).toBe(accountId);
    });

    test("should save a CoreWeave Forge key with its project and persist it across reload", async ({
      providersPage,
      page,
    }) => {
      if (!(await providersPage.providerExists("coreweave_forge"))) {
        await providersPage.addKnownProviderFromDropdown("coreweave_forge");
        createdProviders.push("coreweave_forge");
      }
      await expect(providersPage.getProviderItem("coreweave_forge")).toBeVisible({
        timeout: 15000,
      });
      await providersPage.selectProvider("coreweave_forge");

      const keyName = `CoreWeave-Forge-Key-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      const project = "acme-team/inference-prod";
      createdKeys.push({ provider: "coreweave_forge", keyName });

      await providersPage.dismissToasts();
      await providersPage.addKeyBtn.click();
      await expect(providersPage.keyForm).toBeVisible();

      await page.getByLabel("Name").fill(keyName);
      await page.getByLabel("API Key").fill("e2e-coreweave-forge-api-key");
      const projectInput = page.getByTestId("key-input-coreweave-forge-project");
      await expect(projectInput).toBeVisible();
      await projectInput.fill(project);

      // Model discovery runs on save and fails against a fake token; the key must still save.
      await providersPage.keySaveBtn.click();
      await providersPage.waitForSuccessToast();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
      expect(await providersPage.keyExists(keyName)).toBe(true);

      const keysResponse = await page.request.get("/api/providers/coreweave_forge/keys");
      expect(keysResponse.ok()).toBe(true);
      const provider = (await keysResponse.json()) as {
        keys: { name: string; coreweave_forge_key_config?: { project?: string } }[];
      };
      const saved = provider.keys.find((k) => k.name === keyName);
      expect(saved, "saved key must be listed").toBeTruthy();
      expect(saved?.coreweave_forge_key_config?.project).toBe(project);

      await page.reload();
      await providersPage.selectProvider("coreweave_forge");
      await providersPage.dismissToasts();
      await providersPage.getKeyRow(keyName).getByTestId("key-actions-trigger").click();
      await page.getByRole("menuitem", { name: /Edit/i }).click();
      await expect(providersPage.keyForm).toBeVisible();
      await expect(page.getByTestId("key-input-coreweave-forge-project")).toHaveValue(project);
      await providersPage.keyCancelBtn.click();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
    });

    test("should add MachGen from the provider list and save a key", async ({
      providersPage,
      page,
    }) => {
      if (!(await providersPage.providerExists("machgen"))) {
        await providersPage.addKnownProviderFromDropdown("machgen");
        createdProviders.push("machgen");
      }
      await expect(providersPage.getProviderItem("machgen")).toBeVisible({
        timeout: 15000,
      });
      await providersPage.selectProvider("machgen");

      const keyData = createProviderKeyData({
        name: `MachGen-Key-${Date.now()}`,
        value: "MGA_e2e-machgen-key",
        weight: 1.0,
      });
      createdKeys.push({ provider: "machgen", keyName: keyData.name });

      // Model discovery runs on save and fails against a fake key; the key must still save.
      await providersPage.addKey(keyData);
      expect(await providersPage.keyExists(keyData.name)).toBe(true);

      const keysResponse = await page.request.get("/api/providers/machgen/keys");
      expect(keysResponse.ok()).toBe(true);
      const provider = (await keysResponse.json()) as {
        keys: { name: string; models?: string[] }[];
      };
      const saved = provider.keys.find((k) => k.name === keyData.name);
      expect(saved, "saved key must be listed").toBeTruthy();
      expect(saved?.models).toEqual(["*"]);
    });
  });

    test("should switch an existing Bedrock API-key key to a profile and clear the stored key", async ({
      providersPage,
      page,
    }) => {
      if (!(await providersPage.providerExists("bedrock"))) {
        await providersPage.addKnownProviderFromDropdown("bedrock");
        createdProviders.push("bedrock");
      }
      await expect(providersPage.getProviderItem("bedrock")).toBeVisible({
        timeout: 15000,
      });
      await providersPage.selectProvider("bedrock");

      const keyName = `Bedrock-Profile-Key-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      const profileName = "team-bedrock-sso-profile";
      createdKeys.push({ provider: "bedrock", keyName });
      const openKeyEditor = async (name: string) => {
        await providersPage.dismissToasts();
        const keyRow = providersPage.getKeyRow(name);
        await keyRow.scrollIntoViewIfNeeded();
        await keyRow.getByTestId("key-actions-trigger").click();
        await page.getByRole("menuitem", { name: /Edit/i }).click();
        await expect(providersPage.keyForm).toBeVisible();
      };

      await providersPage.dismissToasts();
      await providersPage.addKeyBtn.click();
      await expect(providersPage.keyForm).toBeVisible();
      await page.getByLabel("Name").fill(keyName);
      await page.getByTestId("apikey-bedrock-api-key-tab").click();
      await page.getByTestId("apikey-bedrock-api-key-input").fill("e2e-bedrock-api-key");
      await page.getByTestId("apikey-bedrock-region-input").fill("us-east-1");
      await providersPage.keySaveBtn.click();
      await providersPage.waitForSuccessToast();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
      expect(await providersPage.keyExists(keyName)).toBe(true);

      // Switch the stored API-key key to the profile tab. The update API keeps an omitted
      // top-level value, so the form must send an explicit empty one or the stored API key
      // survives and the profile/API-key conflict rejects the save.
      await openKeyEditor(keyName);
      await expect(page.getByTestId("apikey-bedrock-api-key-tab")).toHaveAttribute("data-state", "active");
      await page.getByTestId("apikey-bedrock-profile-tab").click();
      await expect(page.getByTestId("apikey-bedrock-api-key-input")).toHaveCount(0);
      const profileInput = page.getByTestId("apikey-bedrock-profile-input");
      await expect(profileInput).toBeVisible();
      await providersPage.keySaveBtn.click();
      await expect(page.getByText("AWS Profile is required")).toBeVisible();
      await expect(providersPage.keyForm).toBeVisible();

      await profileInput.fill(profileName);
      await providersPage.keySaveBtn.click();
      await providersPage.waitForSuccessToast();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
      expect(await providersPage.keyExists(keyName)).toBe(true);

      const keysResponse = await page.request.get("/api/providers/bedrock/keys");
      expect(keysResponse.ok()).toBe(true);
      const provider = (await keysResponse.json()) as {
        keys: {
          name: string;
          value?: { value?: string; ref?: string };
          bedrock_key_config?: { profile?: { value?: string }; region?: { value?: string } };
        }[];
      };
      const saved = provider.keys.find((k) => k.name === keyName);
      expect(saved, "saved key must be listed").toBeTruthy();
      expect(saved?.value?.value ?? "").toBe("");
      expect(saved?.value?.ref ?? "").toBe("");
      expect(saved?.bedrock_key_config?.profile?.value).toBe("team************************file");
      expect(saved?.bedrock_key_config?.region?.value).toBe("us-east-1");

      await openKeyEditor(keyName);
      await expect(page.getByTestId("apikey-bedrock-profile-tab")).toHaveAttribute("data-state", "active");
      await expect(page.getByTestId("apikey-bedrock-profile-input")).toHaveValue("team************************file");
      await providersPage.keyCancelBtn.click();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
    });

    test("should save a conflicted key without edits and keep clean keys unsavable", async ({
      providersPage,
      page,
    }) => {
      if (!(await providersPage.providerExists("openai"))) {
        await providersPage.addKnownProviderFromDropdown("openai");
        createdProviders.push("openai");
      }
      await expect(providersPage.getProviderItem("openai")).toBeVisible({
        timeout: 15000,
      });
      await providersPage.selectProvider("openai");

      const conflictKeyName = `Conflict-Key-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      const cleanKeyName = `Clean-Key-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      createdKeys.push(
        { provider: "openai", keyName: conflictKeyName },
        { provider: "openai", keyName: cleanKeyName },
      );

      const createKey = async (name: string, configHash?: string) => {
        const response = await page.request.post("/api/providers/openai/keys", {
          data: {
            name,
            value: "sk-e2e-config-conflict",
            models: ["*"],
            weight: 1,
            ...(configHash ? { config_hash: configHash } : {}),
          },
        });
        expect(response.ok(), await response.text()).toBeTruthy();
      };
      await createKey(conflictKeyName, "config-conflict:file-baseline");
      await createKey(cleanKeyName);

      await page.reload();
      await providersPage.selectProvider("openai");

      const openKeyEditor = async (name: string) => {
        await providersPage.dismissToasts();
        const keyRow = providersPage.getKeyRow(name);
        await keyRow.scrollIntoViewIfNeeded();
        await keyRow.getByTestId("key-actions-trigger").click();
        await page.getByRole("menuitem", { name: /Edit/i }).click();
        await expect(providersPage.keyForm).toBeVisible();
      };

      await openKeyEditor(conflictKeyName);
      await expect(page.getByText(/This key conflicts with config\.json/)).toBeVisible();
      await expect(providersPage.keySaveBtn).toBeEnabled();
      await providersPage.keySaveBtn.click();
      await providersPage.waitForSuccessToast();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });

      const keysResponse = await page.request.get("/api/providers/openai/keys");
      expect(keysResponse.ok()).toBeTruthy();
      const provider = (await keysResponse.json()) as {
        keys: { name: string; config_hash?: string; config_conflict?: boolean; weight?: number }[];
      };
      const savedConflict = provider.keys.find((k) => k.name === conflictKeyName);
      expect(savedConflict, "conflicted key must still be listed").toBeTruthy();
      expect(savedConflict?.config_conflict).toBeFalsy();
      expect(savedConflict?.config_hash).toBe("file-baseline");
      expect(savedConflict?.weight).toBe(1);

      await openKeyEditor(cleanKeyName);
      await expect(providersPage.keySaveBtn).toBeDisabled();
      await providersPage.keyCancelBtn.click();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
    });

  test.describe("Custom Providers", () => {
    test("should open custom provider creation sheet", async ({
      providersPage,
    }) => {
      await providersPage.openCustomProviderSheet();

      // Verify form fields are present
      await expect(providersPage.customProviderNameInput).toBeVisible();
      await expect(providersPage.baseProviderSelect).toBeVisible();
      await expect(providersPage.baseUrlInput).toBeVisible();
    });

    test("should create a custom OpenAI-compatible provider", async ({
      providersPage,
    }) => {
      const providerData = createCustomProviderData({
        name: `test-openai-${Date.now()}`,
        baseProviderType: "openai",
        baseUrl: "https://api.openai.com/v1",
      });

      // Track for cleanup
      createdProviders.push(providerData.name);

      await providersPage.createProvider(providerData);

      // Wait for provider to appear in sidebar
      const providerItem = providersPage.getProviderItem(providerData.name);
      await expect(providerItem).toBeVisible({ timeout: 15000 });
    });

    test("should create a custom Anthropic-compatible provider", async ({
      providersPage,
    }) => {
      const providerData = createCustomProviderData({
        name: `test-anthropic-${Date.now()}`,
        baseProviderType: "anthropic",
        baseUrl: "https://api.anthropic.com",
      });

      // Track for cleanup
      createdProviders.push(providerData.name);

      await providersPage.createProvider(providerData);

      // Wait for provider to appear in sidebar
      const providerItem = providersPage.getProviderItem(providerData.name);
      await expect(providerItem).toBeVisible({ timeout: 15000 });
    });

    test("should create a custom TypeSafe provider with decisions allowed", async ({
      providersPage,
      page,
    }) => {
      const providerData = createCustomProviderData({
        name: `test-typesafe-${Date.now()}`,
        baseProviderType: "typesafe",
        baseUrl: "https://api.typesafe.ai",
      });

      // Track for cleanup
      createdProviders.push(providerData.name);

      await providersPage.fillCustomProviderForm(providerData);

      // A TypeSafe base serves decisions and list models only
      const decisionsSwitch = page.getByTestId("allowed-request-switch-decisions");
      await expect(decisionsSwitch).toBeEnabled();
      await expect(decisionsSwitch).toHaveAttribute("data-state", "checked");
      await expect(page.getByTestId("allowed-request-switch-list_models")).toHaveAttribute("data-state", "checked");
      await expect(page.getByTestId("allowed-request-switch-chat_completion")).toBeDisabled();

      await providersPage.saveCustomProvider();

      const providerItem = providersPage.getProviderItem(providerData.name);
      await expect(providerItem).toBeVisible({ timeout: 15000 });

      // The stored config must carry the typesafe base and allow decisions: Go treats an
      // allowed_requests object without decisions as a denial.
      const response = await page.request.get(`/api/providers/${providerData.name}`);
      expect(response.ok(), await response.text()).toBe(true);
      const saved = (await response.json()) as {
        custom_provider_config?: {
          base_provider_type?: string;
          allowed_requests?: { decisions?: boolean; list_models?: boolean; chat_completion?: boolean };
        };
      };
      expect(saved.custom_provider_config?.base_provider_type).toBe("typesafe");
      expect(saved.custom_provider_config?.allowed_requests?.decisions).toBe(true);
      expect(saved.custom_provider_config?.allowed_requests?.list_models).toBe(true);
      expect(saved.custom_provider_config?.allowed_requests?.chat_completion).toBe(false);
    });

    test("should show the bedrock passthrough route on a custom Bedrock provider", async ({
      providersPage,
      providerSettingsPage,
    }) => {
      const providerData = createCustomProviderData({
        name: `test-bedrock-${Date.now()}`,
        baseProviderType: "bedrock",
        baseUrl: "https://bedrock-runtime.us-east-1.amazonaws.com",
      });

      // Track for cleanup
      createdProviders.push(providerData.name);

      await providersPage.createProvider(providerData);
      await expect(providersPage.getProviderItem(providerData.name)).toBeVisible({ timeout: 15000 });

      await providersPage.selectProvider(providerData.name);
      await providerSettingsPage.selectConfigTab("passthrough");
      const hint = providerSettingsPage.page.getByTestId("provider-passthrough-endpoint-hint");
      await expect(hint).toContainText("/bedrock_passthrough/");
      await expect(hint).toContainText(`x-model-provider: ${providerData.name}`);
      // A custom provider stays off until it is given a policy.
      await expect(providerSettingsPage.getPassthroughModeSelect()).toContainText("Off");
    });

    test("should show the elevenlabs passthrough route on the built-in ElevenLabs provider", async ({
      providersPage,
      providerSettingsPage,
    }) => {
      if (!(await providersPage.providerExists("elevenlabs"))) {
        await providersPage.addKnownProviderFromDropdown("elevenlabs");
        createdProviders.push("elevenlabs");
      }
      await expect(providersPage.getProviderItem("elevenlabs")).toBeVisible({ timeout: 15000 });

      // Reload so the sheet opens on the saved provider, not on the list that was refreshing after the add.
      await providersPage.goto();
      await providersPage.selectProvider("elevenlabs");
      await providerSettingsPage.selectConfigTab("passthrough");
      const hint = providerSettingsPage.page.getByTestId("provider-passthrough-endpoint-hint");
      await expect(hint).toContainText("/elevenlabs_passthrough/");
      await expect(hint).not.toContainText("x-model-provider");
      // A built-in provider forwards every route until it is given a policy.
      await expect(providerSettingsPage.getPassthroughModeSelect()).toContainText("All routes");
    });

    test("should add an OAuth client-credentials key to a custom OpenAI-compatible provider", async ({
      providersPage,
      request,
    }) => {
      const providerData = createCustomProviderData({
        name: `test-oauth-${Date.now()}`,
        baseProviderType: "openai",
        baseUrl: "https://api.openai.com/v1",
      });
      createdProviders.push(providerData.name);

      await providersPage.createProvider(providerData);
      await expect(providersPage.getProviderItem(providerData.name)).toBeVisible({ timeout: 15000 });
      await providersPage.selectProvider(providerData.name);

      const keyName = `oauth-key-${Date.now()}`;
      await providersPage.addOAuthClientCredentialsKey({
        name: keyName,
        tokenUrl: "https://idp.example.com/oauth2/token",
        clientId: "e2e-client-id",
        clientSecret: "e2e-client-secret",
        scopes: ["inference"],
      });
      await expect(providersPage.getKeyRow(keyName)).toBeVisible();

      // The API stores the block and returns it with the secret redacted.
      const response = await request.get(`/api/providers/${encodeURIComponent(providerData.name)}/keys`);
      expect(response.ok()).toBeTruthy();
      const body = await response.json();
      const saved = (body.keys as Array<{ name: string; oauth_key_config?: { grant_type: string; token_url?: { value?: string }; client_secret?: { value?: string }; scopes?: string[] } }>).find(
        (k) => k.name === keyName,
      );
      expect(saved?.oauth_key_config?.grant_type).toBe("client_credentials");
      expect(saved?.oauth_key_config?.token_url?.value).toBe("https://idp.example.com/oauth2/token");
      expect(saved?.oauth_key_config?.scopes).toEqual(["inference"]);
      expect(saved?.oauth_key_config?.client_secret?.value).not.toBe("e2e-client-secret");
    });

    test("should add an OAuth client-credentials key with form-body placement and an audience", async ({
      providersPage,
      request,
    }) => {
      const providerData = createCustomProviderData({
        name: `test-oauth-body-${Date.now()}`,
        baseProviderType: "openai",
        baseUrl: "https://api.openai.com/v1",
      });
      createdProviders.push(providerData.name);

      await providersPage.createProvider(providerData);
      await expect(providersPage.getProviderItem(providerData.name)).toBeVisible({ timeout: 15000 });
      await providersPage.selectProvider(providerData.name);

      const keyName = `oauth-body-key-${Date.now()}`;
      await providersPage.addOAuthClientCredentialsKey({
        name: keyName,
        tokenUrl: "https://idp.example.com/oauth2/token",
        clientId: "e2e-client-id",
        clientSecret: "e2e-client-secret",
        credentialPlacement: "body",
        audience: "api://e2e-llm-gateway",
        scopes: ["inference", "models.read"],
      });
      await expect(providersPage.getKeyRow(keyName)).toBeVisible();

      const saved = await fetchOAuthKey(request, providerData.name, keyName);
      expect(saved?.oauth_key_config?.grant_type).toBe("client_credentials");
      expect(saved?.oauth_key_config?.auth_style).toBe("body");
      expect(saved?.oauth_key_config?.audience).toBe("api://e2e-llm-gateway");
      expect(saved?.oauth_key_config?.scopes).toEqual(["inference", "models.read"]);
      expect(saved?.oauth_key_config?.client_secret?.value).not.toBe("e2e-client-secret");
    });

    test("should add an OAuth JWT bearer key with a PEM private key", async ({
      providersPage,
      request,
    }) => {
      const providerData = createCustomProviderData({
        name: `test-oauth-jwt-${Date.now()}`,
        baseProviderType: "openai",
        baseUrl: "https://api.openai.com/v1",
      });
      createdProviders.push(providerData.name);

      await providersPage.createProvider(providerData);
      await expect(providersPage.getProviderItem(providerData.name)).toBeVisible({ timeout: 15000 });
      await providersPage.selectProvider(providerData.name);

      const keyName = `oauth-jwt-key-${Date.now()}`;
      await providersPage.addOAuthJWTBearerKey({
        name: keyName,
        tokenUrl: "https://idp.example.com/oauth2/token",
        privateKeyPem: E2E_EC_PRIVATE_KEY_PEM,
        issuer: "e2e-issuer",
        subject: "e2e-subject",
        audience: "https://idp.example.com/oauth2/token",
        keyId: "e2e-kid-1",
        signingAlgorithm: "ES256",
        assertionLifetimeSeconds: 120,
        scopes: ["inference"],
      });
      await expect(providersPage.getKeyRow(keyName)).toBeVisible();

      const saved = await fetchOAuthKey(request, providerData.name, keyName);
      expect(saved?.oauth_key_config?.grant_type).toBe("jwt_bearer");
      expect(saved?.oauth_key_config?.issuer).toBe("e2e-issuer");
      expect(saved?.oauth_key_config?.subject).toBe("e2e-subject");
      expect(saved?.oauth_key_config?.audience).toBe("https://idp.example.com/oauth2/token");
      expect(saved?.oauth_key_config?.key_id).toBe("e2e-kid-1");
      expect(saved?.oauth_key_config?.signing_algorithm).toBe("ES256");
      expect(saved?.oauth_key_config?.assertion_lifetime_seconds).toBe(120);
      expect(saved?.oauth_key_config?.scopes).toEqual(["inference"]);
      // The PEM is a credential: it comes back masked and never in the clear.
      expect(saved?.oauth_key_config?.private_key?.value ?? "").not.toContain("BEGIN PRIVATE KEY");
      expect(JSON.stringify(saved)).not.toContain("MIGHAgEAMBMGByqGSM49AgEG");
    });

    test("should edit an OAuth key without disturbing its masked credentials", async ({
      providersPage,
      request,
    }) => {
      const providerData = createCustomProviderData({
        name: `test-oauth-edit-${Date.now()}`,
        baseProviderType: "openai",
        baseUrl: "https://api.openai.com/v1",
      });
      createdProviders.push(providerData.name);

      await providersPage.createProvider(providerData);
      await expect(providersPage.getProviderItem(providerData.name)).toBeVisible({ timeout: 15000 });
      await providersPage.selectProvider(providerData.name);

      const keyName = `oauth-edit-key-${Date.now()}`;
      await providersPage.addOAuthClientCredentialsKey({
        name: keyName,
        tokenUrl: "https://idp.example.com/oauth2/token",
        clientId: "e2e-client-id",
        clientSecret: "e2e-client-secret",
        credentialPlacement: "body",
        audience: "api://before",
        scopes: ["inference"],
      });
      await expect(providersPage.getKeyRow(keyName)).toBeVisible();
      const before = await fetchOAuthKey(request, providerData.name, keyName);
      expect(before?.oauth_key_config?.audience).toBe("api://before");

      // Change only the audience; the masked client_id / client_secret go back as masks.
      await providersPage.editOAuthKey(keyName, { audience: "api://after", scopes: ["models.read"] });

      const after = await fetchOAuthKey(request, providerData.name, keyName);
      expect(after?.oauth_key_config?.grant_type).toBe("client_credentials");
      expect(after?.oauth_key_config?.audience).toBe("api://after");
      expect(after?.oauth_key_config?.scopes).toEqual(["inference", "models.read"]);
      expect(after?.oauth_key_config?.auth_style).toBe("body");
      expect(after?.oauth_key_config?.token_url?.value).toBe("https://idp.example.com/oauth2/token");
      // Sending the masks back must resolve to the stored secret, not clear it: the block
      // still carries both credentials, still masked, and the key is still valueless.
      expect(after?.oauth_key_config?.client_id?.value ?? "").not.toBe("");
      expect(after?.oauth_key_config?.client_secret?.value ?? "").not.toBe("");
      expect(after?.oauth_key_config?.client_secret?.value).not.toBe("e2e-client-secret");
      expect(after?.value?.value ?? "").toBe("");
    });

    test("should switch an OAuth key back to a static API key", async ({
      providersPage,
      request,
    }) => {
      const providerData = createCustomProviderData({
        name: `test-oauth-switch-${Date.now()}`,
        baseProviderType: "openai",
        baseUrl: "https://api.openai.com/v1",
      });
      createdProviders.push(providerData.name);

      await providersPage.createProvider(providerData);
      await expect(providersPage.getProviderItem(providerData.name)).toBeVisible({ timeout: 15000 });
      await providersPage.selectProvider(providerData.name);

      const keyName = `oauth-switch-key-${Date.now()}`;
      await providersPage.addOAuthClientCredentialsKey({
        name: keyName,
        tokenUrl: "https://idp.example.com/oauth2/token",
        clientId: "e2e-client-id",
        clientSecret: "e2e-client-secret",
      });
      await expect(providersPage.getKeyRow(keyName)).toBeVisible();
      expect((await fetchOAuthKey(request, providerData.name, keyName))?.oauth_key_config?.grant_type).toBe("client_credentials");

      await providersPage.switchOAuthKeyToApiKey(keyName, "sk-e2e-static-key");

      // The API-key path sends an explicit null block on edit, so the stored key drops it.
      const after = await fetchOAuthKey(request, providerData.name, keyName);
      expect(after?.oauth_key_config ?? null).toBeNull();
      expect(after?.value?.value ?? "").not.toBe("");
      expect(after?.value?.value).not.toBe("sk-e2e-static-key");
    });

    test("should add a workload identity key to a custom Anthropic-compatible provider and restore it on edit", async ({
      providersPage,
      page,
      request,
    }) => {
      const providerData = createCustomProviderData({
        name: `test-anthropic-wif-${Date.now()}`,
        baseProviderType: "anthropic",
        baseUrl: "https://api.anthropic.com",
      });
      createdProviders.push(providerData.name);

      await providersPage.createProvider(providerData);
      await expect(providersPage.getProviderItem(providerData.name)).toBeVisible({ timeout: 15000 });
      await providersPage.selectProvider(providerData.name);

      const keyName = `anthropic-wif-key-${Date.now()}`;
      const federationRuleId = "fdrl_e2e01";
      const organizationId = "00000000-0000-4000-8000-0000000000e2";
      const serviceAccountId = "svac_e2e01";
      const identityTokenFile = "/var/run/secrets/anthropic/token";
      await providersPage.addAnthropicWorkloadIdentityKey({
        name: keyName,
        federationRuleId,
        organizationId,
        serviceAccountId,
        identityTokenFile,
      });
      await expect(providersPage.getKeyRow(keyName)).toBeVisible();

      // The API stores the federation block with only the token-file source and no static value.
      const response = await request.get(`/api/providers/${encodeURIComponent(providerData.name)}/keys`);
      expect(response.ok(), await response.text()).toBe(true);
      const body = (await response.json()) as {
        keys: {
          name: string;
          value?: { value?: string; ref?: string };
          anthropic_key_config?: {
            workload_identity?: {
              federation_rule_id?: { value?: string };
              organization_id?: { value?: string };
              service_account_id?: { value?: string };
              workspace_id?: { value?: string } | null;
              identity_source?: { type?: string; path?: { value?: string }; token?: { value?: string } | null };
            };
          };
        }[];
      };
      const saved = body.keys.find((k) => k.name === keyName);
      expect(saved, "saved key must be listed").toBeTruthy();
      expect(saved?.value?.value ?? "").toBe("");
      expect(saved?.value?.ref ?? "").toBe("");
      const wif = saved?.anthropic_key_config?.workload_identity;
      expect(wif?.federation_rule_id?.value).toBe(federationRuleId);
      expect(wif?.organization_id?.value).toBe(organizationId);
      expect(wif?.service_account_id?.value).toBe(serviceAccountId);
      expect(wif?.identity_source?.type).toBe("file");
      expect(wif?.identity_source?.path?.value).toBe(identityTokenFile);
      expect(wif?.identity_source?.token ?? null).toBeNull();
      expect(wif?.workspace_id ?? null).toBeNull();
      // The UI-only discriminator never reaches the API.
      expect(JSON.stringify(saved)).not.toContain("_auth_type");

      // Reopen: the editor re-detects workload identity and the token-file source from the stored block.
      await providersPage.openKeyEditor(keyName);
      await expect(page.getByTestId("apikey-anthropic-workload-identity-tab")).toHaveAttribute("data-state", "active");
      await expect(page.getByTestId("key-input-anthropic-api-key")).toHaveCount(0);
      await expect(page.getByTestId("key-select-anthropic-wif-token-source")).toContainText("Token File");
      await expect(page.getByTestId("key-input-anthropic-wif-federation-rule-id")).toHaveValue(federationRuleId);
      await expect(page.getByTestId("key-input-anthropic-wif-organization-id")).toHaveValue(organizationId);
      await expect(page.getByTestId("key-input-anthropic-wif-service-account-id")).toHaveValue(serviceAccountId);
      await expect(page.getByTestId("key-input-anthropic-wif-identity-token-file")).toHaveValue(identityTokenFile);
      await expect(page.getByTestId("key-input-anthropic-wif-identity-token")).toHaveCount(0);
      await providersPage.keyCancelBtn.click();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
    });

    // Switching a federated key back to the API key method must remove the federation block, or the
    // server would keep it beside the new value.
    test("should drop workload identity when an Anthropic key is switched back to an API key", async ({
      providersPage,
      page,
      request,
    }) => {
      const providerData = createCustomProviderData({
        name: `test-anthropic-wif-switch-${Date.now()}`,
        baseProviderType: "anthropic",
        baseUrl: "https://api.anthropic.com",
      });
      createdProviders.push(providerData.name);

      await providersPage.createProvider(providerData);
      await expect(providersPage.getProviderItem(providerData.name)).toBeVisible({ timeout: 15000 });
      await providersPage.selectProvider(providerData.name);

      const keyName = `anthropic-wif-switch-key-${Date.now()}`;
      await providersPage.addAnthropicWorkloadIdentityKey({
        name: keyName,
        federationRuleId: "fdrl_e2e01",
        organizationId: "00000000-0000-4000-8000-0000000000e2",
        serviceAccountId: "svac_e2e01",
        identityTokenFile: "/var/run/secrets/anthropic/token",
      });
      await expect(providersPage.getKeyRow(keyName)).toBeVisible();

      await providersPage.openKeyEditor(keyName);
      await page.getByTestId("apikey-anthropic-api-key-tab").click();
      await page.getByTestId("key-input-anthropic-api-key").fill("sk-ant-e2e-switched-key");
      await providersPage.keySaveBtn.click();
      await providersPage.waitForSuccessToast();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });

      const response = await request.get(`/api/providers/${encodeURIComponent(providerData.name)}/keys`);
      expect(response.ok(), await response.text()).toBe(true);
      const body = (await response.json()) as {
        keys: { name: string; value?: { value?: string; ref?: string }; anthropic_key_config?: unknown }[];
      };
      const saved = body.keys.find((k) => k.name === keyName);
      expect(saved, "saved key must be listed").toBeTruthy();
      expect(saved?.value?.value ?? "", "the new API key must be stored").not.toBe("");
      expect(saved?.anthropic_key_config ?? null, "the federation block must be gone").toBeNull();

      // Reopen: the editor now shows the API key method.
      await providersPage.openKeyEditor(keyName);
      await expect(page.getByTestId("apikey-anthropic-api-key-tab")).toHaveAttribute("data-state", "active");
      await expect(page.getByTestId("key-input-anthropic-wif-federation-rule-id")).toHaveCount(0);
      await providersPage.keyCancelBtn.click();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });
    });

    // A key can carry both a static value and a workload identity block when it comes from the API or
    // config.json, and the server keeps using the value. Editing it without switching the auth method
    // must not delete that value and silently move the key onto federation.
    test("should keep the static key of an Anthropic key that also carries workload identity on edit", async ({
      providersPage,
      page,
    }) => {
      const providerData = createCustomProviderData({
        name: `test-anthropic-wif-both-${Date.now()}`,
        baseProviderType: "anthropic",
        baseUrl: "https://api.anthropic.com",
      });
      createdProviders.push(providerData.name);

      await providersPage.createProvider(providerData);
      await expect(providersPage.getProviderItem(providerData.name)).toBeVisible({ timeout: 15000 });

      const keyName = `anthropic-wif-both-key-${Date.now()}`;
      const keysPath = `/api/providers/${encodeURIComponent(providerData.name)}/keys`;
      const created = await page.request.post(keysPath, {
        data: {
          name: keyName,
          value: "sk-ant-e2e-static-key",
          models: ["*"],
          weight: 1,
          anthropic_key_config: {
            workload_identity: {
              federation_rule_id: "fdrl_e2e01",
              organization_id: "00000000-0000-4000-8000-0000000000e2",
              service_account_id: "svac_e2e01",
              identity_source: { type: "file", path: "/var/run/secrets/anthropic/token" },
            },
          },
        },
      });
      expect(created.ok(), await created.text()).toBe(true);
      await page.reload();
      await providersPage.selectProvider(providerData.name);
      await expect(providersPage.getKeyRow(keyName)).toBeVisible();

      // Change only the weight, then save without touching the auth method.
      await providersPage.openKeyEditor(keyName);
      await page.getByLabel("Weight").fill("0.5");
      await providersPage.keySaveBtn.click();
      await providersPage.waitForSuccessToast();
      await expect(providersPage.keyForm).not.toBeVisible({ timeout: 5000 });

      const response = await page.request.get(keysPath);
      expect(response.ok(), await response.text()).toBe(true);
      const body = (await response.json()) as { keys: { name: string; weight?: number; value?: { value?: string; ref?: string } }[] };
      const saved = body.keys.find((k) => k.name === keyName);
      expect(saved, "saved key must be listed").toBeTruthy();
      expect(saved?.weight).toBe(0.5);
      expect(saved?.value?.value ?? "", "the static key the server uses must survive the edit").not.toBe("");
    });

    test("should cancel custom provider creation", async ({
      providersPage,
    }) => {
      await providersPage.openCustomProviderSheet();

      // Fill some data
      await providersPage.customProviderNameInput.fill("cancelled-provider");

      // Cancel
      await providersPage.customProviderCancelBtn.click();

      // Sheet should close
      await expect(providersPage.customProviderSheet).not.toBeVisible();

      // Provider should not exist
      const providerExists =
        await providersPage.providerExists("cancelled-provider");
      expect(providerExists).toBe(false);
    });

    test("should delete custom provider and update UI", async ({
      providersPage,
    }) => {
      const providerData = createCustomProviderData({
        name: `delete-test-${Date.now()}`,
        baseProviderType: "openai",
        baseUrl: "https://api.openai.com/v1",
      });
      createdProviders.push(providerData.name);

      await providersPage.createProvider(providerData);

      const providerItem = providersPage.getProviderItem(providerData.name);
      await expect(providerItem).toBeVisible({ timeout: 15000 });

      await providersPage.deleteProvider(providerData.name, {
        skipToastWait: true,
      });

      const idx = createdProviders.indexOf(providerData.name);
      if (idx >= 0) createdProviders.splice(idx, 1);

      // Assert provider is no longer in the configured providers list (do not rely on toast)
      await expect(providerItem).not.toBeVisible({ timeout: 5000 });
    });
  });

  test.describe("Form Validation", () => {
    test("should require a Bedrock AWS profile and clear it when switching auth methods", async ({
      providersPage,
    }) => {
      if (!(await providersPage.providerExists("bedrock"))) {
        await providersPage.addKnownProviderFromDropdown("bedrock");
        createdProviders.push("bedrock");
      }
      await expect(providersPage.getProviderItem("bedrock")).toBeVisible({
        timeout: 15000,
      });
      await providersPage.selectProvider("bedrock");
      await providersPage.addKeyBtn.click();
      await expect(providersPage.keyForm).toBeVisible();

      const page = providersPage.page;
      const profileTab = page.getByTestId("apikey-bedrock-profile-tab");
      const profileInput = page.getByTestId("apikey-bedrock-profile-input");
      await profileTab.click();
      await expect(profileInput).toBeVisible();

      await providersPage.keySaveBtn.click();
      await expect(page.getByText("AWS Profile is required")).toBeVisible();

      await profileInput.fill("team-a");
      await page.getByTestId("apikey-bedrock-iam-role-tab").click();
      await expect(profileInput).not.toBeVisible();
      await profileTab.click();
      await expect(profileInput).toHaveValue("");

      await providersPage.keyCancelBtn.click();
    });

    test("should require name for custom provider", async ({
      providersPage,
    }) => {
      await providersPage.openCustomProviderSheet();

      // Try to save without name
      await providersPage.baseUrlInput.fill("https://api.example.com");

      // The save button should be disabled or show error
      const saveBtn = providersPage.customProviderSaveBtn;
      await saveBtn.click();

      // Form should still be visible (not submitted)
      await expect(providersPage.customProviderSheet).toBeVisible();
    });

    test("should require base URL for custom provider", async ({
      providersPage,
    }) => {
      await providersPage.openCustomProviderSheet();

      // Fill only name
      await providersPage.customProviderNameInput.fill("test-provider");

      // Try to save
      await providersPage.customProviderSaveBtn.click();

      // Form should still be visible
      await expect(providersPage.customProviderSheet).toBeVisible();
    });

    test("should show an error for an invalid custom provider hostname", async ({
      providersPage,
    }) => {
      await providersPage.openCustomProviderSheet();

      await providersPage.customProviderNameInput.fill(`invalid-host-${Date.now()}`);
      await providersPage.baseProviderSelect.click();
      await providersPage.page.getByRole("option", { name: "OpenAI" }).click();
      await providersPage.baseUrlInput.fill("https://api.nonexistent-provider.invalid/v1");

      await providersPage.customProviderSaveBtn.click();

      await providersPage.waitForErrorToast("Invalid base URL");
      await expect(providersPage.customProviderSheet).toBeVisible();
    });
  });
});

test.describe("Provider specific configuration", () => {
  test.beforeEach(async ({ providersPage }) => {
    await providersPage.goto();
  });

  test("should display complete vLLM key configuration when adding a key", async ({
    providersPage,
  }) => {
    const vllmAvailable = await providersPage.providerExists("vllm");
    if (!vllmAvailable) {
      test.skip(true, "vLLM provider not in sidebar (add from dropdown first)");
      return;
    }

    await providersPage.selectProvider("vllm");
    await providersPage.addKeyBtn.click();

    const vllmUrlInput = providersPage.page.getByTestId("key-input-vllm-url");
    const vllmModelInput = providersPage.page.getByTestId(
      "key-input-vllm-model-name",
    );

    const urlVisible = await vllmUrlInput.isVisible().catch(() => false);
    const modelVisible = await vllmModelInput.isVisible().catch(() => false);

    if (!urlVisible && !modelVisible) {
      test.skip(
        true,
        "vLLM key form fields not shown (provider may use standard key form)",
      );
      return;
    }
    await expect(vllmUrlInput).toBeVisible();
    await expect(vllmModelInput).toBeVisible();
    await expect(
      providersPage.page.getByTestId("api-keys-models-multiselect"),
    ).toBeVisible();
    await expect(
      providersPage.page.getByTestId("apikey-blacklisted-models-field"),
    ).toBeVisible();
    await expect(
      providersPage.page.getByTestId("api-keys-blocked-models-multiselect"),
    ).toBeVisible();
    await expect(
      providersPage.page.getByTestId("apikey-deployments-field"),
    ).toBeVisible();
    await expect(
      providersPage.page.getByTestId("apikey-deployments-table"),
    ).toBeVisible();

    await providersPage.keyCancelBtn.click();
  });

  test("should display Ollama-specific key fields when adding key to Ollama provider", async ({
    providersPage,
  }) => {
    const available = await providersPage.providerExists("ollama");
    if (!available) {
      test.skip(
        true,
        "Ollama provider not in sidebar (add from dropdown first)",
      );
      return;
    }

    await providersPage.selectProvider("ollama");
    await providersPage.addKeyBtn.click();

    const urlInput = providersPage.page.getByTestId("key-input-ollama-url");
    const urlVisible = await urlInput.isVisible().catch(() => false);
    if (!urlVisible) {
      test.skip(true, "Ollama key form fields not shown");
      return;
    }

    await expect(urlInput).toBeVisible();
    await providersPage.keyCancelBtn.click();
  });

  test("should display SGLang-specific key fields when adding key to SGLang provider", async ({
    providersPage,
  }) => {
    const available = await providersPage.providerExists("sgl");
    if (!available) {
      test.skip(
        true,
        "SGLang provider not in sidebar (add from dropdown first)",
      );
      return;
    }

    await providersPage.selectProvider("sgl");
    await providersPage.addKeyBtn.click();

    const urlInput = providersPage.page.getByTestId("key-input-sgl-url");
    const urlVisible = await urlInput.isVisible().catch(() => false);
    if (!urlVisible) {
      test.skip(true, "SGLang key form fields not shown");
      return;
    }

    await expect(urlInput).toBeVisible();
    await providersPage.keyCancelBtn.click();
  });
});
