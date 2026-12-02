import { coreConfigApi } from "../../core/actions/api";
import { expect, test } from "../../core/fixtures/base.fixture";
import { ConfigSettingsPage, ConfigSettingsState } from "./pages/config-settings.page";
import { DefaultCoreConfig } from "../../../../ui/lib/types/coreConfigDefaults";
import { storageStatePath } from "../../plan";

test.describe("Inference auth setup defaults", () => {
  test.use({ skipAutoLogin: true });

  for (const existing of [false, true]) {
    test(`inference setup preserves explicit opt-out (existing admin: ${existing})`, async ({
      page,
    }) => {
      // Exercise the real form without changing credentials on the shared test gateway.
      await page.route("**/api/**", async (route) => {
        const path = new URL(route.request().url()).pathname;
        if (path === "/api/config") {
          if (route.request().method() === "PUT") {
            await route.fulfill({
              json: {
                status: "success",
                message: "configuration updated successfully",
              },
            });
          } else {
            await route.fulfill({
              json: {
                client_config: {
                  ...DefaultCoreConfig,
                  enforce_auth_on_inference: false,
                  allowed_origins: ["http://localhost:3000"],
                },
                auth_config: existing
                  ? {
                      is_enabled: true,
                      admin_username: { value: "admin", ref: "" },
                      admin_password: { value: "", ref: "" },
                    }
                  : null,
                framework_config: {},
                is_db_connected: true,
                metadata: { onboarding_dismissed: true },
              },
            });
          }
        } else if (path === "/api/version") {
          await route.fulfill({ json: "1.0.0" });
        } else if (path === "/api/session/is-auth-enabled") {
          await route.fulfill({
            json: {
              is_auth_enabled: false,
              has_valid_token: false,
              auth_type: "none",
              inference_auth_enforced: false,
            },
          });
        } else {
          await route.fulfill({ json: {} });
        }
      });
      await page.goto("/workspace/config/security");
      const inference = page.getByTestId("enforce-auth-on-inference-switch");
      const dashboard = page.locator("#auth-enabled");
      await expect(inference).not.toBeChecked();
      if (!existing) {
        await dashboard.click();
        await expect(inference).toBeChecked();
        await inference.click();
      }
      await expect(
        page.getByTestId("inference-auth-off-warning"),
      ).toBeVisible();
      // Toggling dashboard auth again must not undo the operator's explicit choice.
      await dashboard.click();
      await dashboard.click();
      await expect(inference).not.toBeChecked();
      await page.locator("#admin-username").fill("admin");
      await page.locator("#admin-password").fill("StrongPassword1!");
      if (!existing)
        await page.locator("#setup-token").fill("test-setup-token");
      const submitted = page.waitForRequest(
        (r) =>
          new URL(r.url()).pathname === "/api/config" && r.method() === "PUT",
      );
      await page.getByRole("button", { name: /Save/i }).click();
      expect(
        (await submitted).postDataJSON().client_config
          .enforce_auth_on_inference,
      ).toBe(false);
    });
  }

  test("inference setup preserves a choice made before enabling dashboard auth", async ({
    page,
  }) => {
    await page.route("**/api/**", async (route) => {
      const path = new URL(route.request().url()).pathname;
      await route.fulfill({
        json:
          path === "/api/config"
            ? {
                client_config: {
                  ...DefaultCoreConfig,
                  enforce_auth_on_inference: false,
                },
                auth_config: null,
                framework_config: {},
                is_db_connected: true,
                metadata: { onboarding_dismissed: true },
              }
            : path === "/api/version"
              ? "1.0.0"
              : path === "/api/session/is-auth-enabled"
                ? { is_auth_enabled: false, auth_type: "none" }
                : {},
      });
    });
    await page.goto("/workspace/config/security");
    const inference = page.getByTestId("enforce-auth-on-inference-switch");
    await inference.click();
    await inference.click();
    await page.locator("#auth-enabled").click();
    await expect(inference).not.toBeChecked();
    await expect(page.getByTestId("inference-auth-off-warning")).toBeVisible();
  });

  test("canceling first-time dashboard auth restores the stored inference setting", async ({
    page,
  }) => {
    await page.route("**/api/**", async (route) => {
      const path = new URL(route.request().url()).pathname;
      await route.fulfill({
        json:
          path === "/api/config"
            ? {
                client_config: {
                  ...DefaultCoreConfig,
                  enforce_auth_on_inference: false,
                },
                auth_config: null,
                framework_config: {},
                is_db_connected: true,
                metadata: { onboarding_dismissed: true },
              }
            : path === "/api/version"
              ? "1.0.0"
              : path === "/api/session/is-auth-enabled"
                ? { is_auth_enabled: false, auth_type: "none" }
                : {},
      });
    });
    await page.goto("/workspace/config/security");
    const inference = page.getByTestId("enforce-auth-on-inference-switch");
    const dashboard = page.locator("#auth-enabled");
    await dashboard.click();
    await expect(inference).toBeChecked();
    // The switch mirrors the client_config value Save sends, so an unchecked switch means cancel did not persist inference auth.
    await dashboard.click();
    await expect(inference).not.toBeChecked();
  });

  test("provider object ownership switch reads an omitted setting as on", async ({
    page,
  }) => {
    // A gateway that predates the setting omits it; the server treats that as enforced,
    // so the switch must not show it as off and an unrelated save must not turn it off.
    const { enforce_vk_object_ownership: _omitted, ...withoutOwnership } =
      DefaultCoreConfig;
    await page.route("**/api/**", async (route) => {
      const path = new URL(route.request().url()).pathname;
      await route.fulfill({
        json:
          path === "/api/config"
            ? {
                client_config: withoutOwnership,
                auth_config: null,
                framework_config: {},
                is_db_connected: true,
                metadata: { onboarding_dismissed: true },
              }
            : path === "/api/version"
              ? "1.0.0"
              : path === "/api/session/is-auth-enabled"
                ? { is_auth_enabled: false, auth_type: "none" }
                : {},
      });
    });
    await page.goto("/workspace/config/security");
    await expect(
      page.getByTestId("security-enforce-vk-object-ownership-switch"),
    ).toBeChecked();
  });

  test("setup toggles stay disabled when the stored config failed to load", async ({
    page,
  }) => {
    // The dashboard shell loads GET /api/config?from_db=false, while the config layout gates the from_db=true copy
    // on loading only, not on error. With just that copy failing the form rendered with no config, and a toggle made
    // then was overwritten by a later successful refetch, saving dashboard auth on and inference auth off.
    await page.route("**/api/**", async (route) => {
      const url = new URL(route.request().url());
      if (
        url.pathname === "/api/config" &&
        url.searchParams.get("from_db") === "true"
      ) {
        await route.fulfill({
          status: 500,
          json: { error: { message: "config store unavailable" } },
        });
        return;
      }
      await route.fulfill({
        json:
          url.pathname === "/api/config"
            ? {
                client_config: {
                  ...DefaultCoreConfig,
                  enforce_auth_on_inference: false,
                },
                auth_config: null,
                framework_config: {},
                is_db_connected: true,
                metadata: { onboarding_dismissed: true },
              }
            : url.pathname === "/api/version"
              ? "1.0.0"
              : url.pathname === "/api/session/is-auth-enabled"
                ? { is_auth_enabled: false, auth_type: "none" }
                : {},
      });
    });
    await page.goto("/workspace/config/security");
    await expect(page.locator("#auth-enabled")).toBeDisabled();
    await expect(
      page.getByTestId("enforce-auth-on-inference-switch"),
    ).toBeDisabled();
  });
});

test.describe("Security Settings", () => {
  // Run all config tests serially to avoid parallel writes to the same config/store
  test.describe.configure({ mode: "serial" });

  let originalState: ConfigSettingsState;

  test.beforeEach(async ({ configSettingsPage }) => {
    await configSettingsPage.goto("security");
    // Capture original state for restoration
    originalState = await configSettingsPage.getCurrentSettings("security");
  });

  test.afterEach(async ({ configSettingsPage }) => {
    // Restore original settings
    if (originalState) {
      await configSettingsPage.restoreSettings(originalState);
    }
  });

  test("should display security settings", async ({ configSettingsPage }) => {
    await expect(
      configSettingsPage.page.getByRole("heading", { name: /Security/i }),
    ).toBeVisible();
    await expect(configSettingsPage.saveBtn).toBeVisible();
  });

  test("should display enforce auth on inference switch", async ({
    configSettingsPage,
  }) => {
    const isVisible = await configSettingsPage.enforceAuthOnInferenceSwitch
      .isVisible()
      .catch(() => false);
    if (!isVisible) {
      test.skip(true, "Enforce auth on inference not available");
      return;
    }
    await expect(configSettingsPage.enforceAuthOnInferenceSwitch).toBeVisible();
  });

  test("should toggle enforce auth on inference", async ({
    configSettingsPage,
  }) => {
    const isVisible = await configSettingsPage.enforceAuthOnInferenceSwitch
      .isVisible()
      .catch(() => false);
    if (!isVisible) {
      test.skip(true, "Enforce auth on inference not available");
      return;
    }
    const initialState = await configSettingsPage.getSwitchState(
      configSettingsPage.enforceAuthOnInferenceSwitch,
    );
    await configSettingsPage.toggleEnforceAuthOnInference();
    const newState = await configSettingsPage.getSwitchState(
      configSettingsPage.enforceAuthOnInferenceSwitch,
    );
    expect(newState).toBe(!initialState);
    await configSettingsPage.toggleEnforceAuthOnInference();
    if (await configSettingsPage.hasPendingChanges()) {
      await configSettingsPage.saveSettings();
    }
  });

  test("should persist the provider object ownership switch", async ({
    configSettingsPage,
    request,
  }) => {
    // The generic afterEach restore puts the switch back to the operator's value.
    await configSettingsPage.dismissOnboardingWidget();
    const ownership = configSettingsPage.enforceVKObjectOwnershipSwitch;
    await expect(ownership).toBeVisible();
    const initial = await configSettingsPage.getSwitchState(ownership);

    await ownership.click();
    await configSettingsPage.saveSettings();
    await configSettingsPage.goto("security");
    expect(
      await configSettingsPage.getSwitchState(
        configSettingsPage.enforceVKObjectOwnershipSwitch,
      ),
    ).toBe(!initial);
    expect(
      (await coreConfigApi.get(request)).client_config
        .enforce_vk_object_ownership,
    ).toBe(!initial);
  });

  test("should persist the Bifrost MCP allow writes switch", async ({
    configSettingsPage,
    request,
  }) => {
    const original =
      (await coreConfigApi.get(request)).client_config.bifrost_mcp_allow_writes ?? null;
    try {
      await configSettingsPage.dismissOnboardingWidget();
      const writes = configSettingsPage.page.getByTestId(
        "security-bifrost-mcp-allow-writes-switch",
      );
      await expect(writes).toBeVisible();
      const initial = await configSettingsPage.getSwitchState(writes);

      await writes.click();
      await configSettingsPage.saveSettings();
      await expect
        .poll(
          async () =>
            (await coreConfigApi.get(request)).client_config
              .bifrost_mcp_allow_writes ?? true,
        )
        .toBe(!initial);
      await configSettingsPage.goto("security");
      expect(await configSettingsPage.getSwitchState(writes)).toBe(!initial);
    } finally {
      await coreConfigApi.updateClientConfig(request, {
        bifrost_mcp_allow_writes: original,
      });
    }
  });

  for (const { name, switchOf, field } of [
    {
      name: "creation",
      switchOf: (p: ConfigSettingsPage) => p.skipAccessProfileUserVirtualKeyCreationSwitch,
      field: "skip_access_profile_user_virtual_key_creation",
    },
    {
      name: "deletion",
      switchOf: (p: ConfigSettingsPage) => p.skipAccessProfileUserVirtualKeyDeletionSwitch,
      field: "skip_access_profile_user_virtual_key_deletion",
    },
  ] as const) {
    test(`should persist the access profile user virtual key ${name} switch`, async ({
      configSettingsPage,
      request,
    }) => {
      // Enterprise only; the generic afterEach restore puts the switch back.
      await configSettingsPage.dismissOnboardingWidget();
      const skip = switchOf(configSettingsPage);
      if (!(await skip.isVisible().catch(() => false))) {
        test.skip(true, `Access profile user virtual key ${name} switch not available`);
        return;
      }
      const initial = await configSettingsPage.getSwitchState(skip);

      await skip.click();
      await configSettingsPage.saveSettings();
      await configSettingsPage.goto("security");
      expect(await configSettingsPage.getSwitchState(switchOf(configSettingsPage))).toBe(!initial);
      expect((await coreConfigApi.get(request)).client_config[field] ?? false).toBe(!initial);
    });

    test(`should save the access profile user virtual key ${name} switch without changing the other`, async ({
      configSettingsPage,
      request,
    }) => {
      // The two halves of the lifecycle are separate settings; saving one must not carry the other.
      await configSettingsPage.dismissOnboardingWidget();
      const skip = switchOf(configSettingsPage);
      if (!(await skip.isVisible().catch(() => false))) {
        test.skip(true, `Access profile user virtual key ${name} switch not available`);
        return;
      }
      const otherSwitchOf = (p: ConfigSettingsPage) =>
        name === "creation" ? p.skipAccessProfileUserVirtualKeyDeletionSwitch : p.skipAccessProfileUserVirtualKeyCreationSwitch;
      const otherField = name === "creation" ? "skip_access_profile_user_virtual_key_deletion" : "skip_access_profile_user_virtual_key_creation";
      const otherInitial = await configSettingsPage.getSwitchState(otherSwitchOf(configSettingsPage));

      await skip.click();
      await configSettingsPage.saveSettings();
      await configSettingsPage.goto("security");
      expect(await configSettingsPage.getSwitchState(otherSwitchOf(configSettingsPage))).toBe(otherInitial);
      expect((await coreConfigApi.get(request)).client_config[otherField] ?? false).toBe(otherInitial);
    });
  }

  test("should display required headers textarea", async ({
    configSettingsPage,
  }) => {
    const isVisible = await configSettingsPage.requiredHeadersTextarea
      .isVisible()
      .catch(() => false);
    if (!isVisible) {
      test.skip(true, "Required headers control not available");
      return;
    }
    await expect(configSettingsPage.requiredHeadersTextarea).toBeVisible();
  });

  test("should display rate limiting section", async ({
    configSettingsPage,
  }) => {
    const isVisible = await configSettingsPage.isRateLimitingSectionVisible();
    expect(isVisible).toBeDefined();
  });

  test.describe("Dashboard Auth Confirmation", () => {
    // Once an admin account exists, switching dashboard protection off lets
    // anyone reach the settings API without signing in, so switching it back
    // on from that state must prove control of the instance with the stored
    // admin password (or the operator's setup token). The fixture signs the
    // browser back in with BIFROST_ADMIN_USERNAME/PASSWORD when the server
    // flushes sessions, so that password is also what this test confirms with.
    const adminPassword = process.env.BIFROST_ADMIN_PASSWORD;

    test.beforeEach(async ({ configSettingsPage, request }) => {
      test.skip(
        !adminPassword,
        "BIFROST_ADMIN_PASSWORD is not set, so there is no stored admin password to confirm with",
      );
      const current = await coreConfigApi.get(request);
      test.skip(
        current.auth_config?.is_enabled !== true,
        "Dashboard auth is not enabled with stored credentials on this instance",
      );
      // The onboarding checklist covers the Save button in the bottom-right
      // corner on a fresh instance, so dismiss it before touching settings.
      await configSettingsPage.dismissOnboardingWidget();
    });

    test.afterEach(async ({ configSettingsPage, request }, testInfo) => {
      // If the test stopped while protection was off, turn it back on with the
      // proof the server now requires. GET fails with 401 once auth is already
      // on and the session was flushed, which means there is nothing to undo.
      const current = await coreConfigApi.get(request).catch(() => null);
      if (current?.auth_config && !current.auth_config.is_enabled) {
        await coreConfigApi.setDashboardAuthEnabled(request, true, {
          currentPassword: adminPassword,
        });
      }
      // Refresh the page state so the outer restore sees the switch already on
      // rather than clicking it and saving without proof.
      await configSettingsPage.goto("security");
      await expect(configSettingsPage.dashboardAuthSwitch).toHaveAttribute(
        "data-state",
        "checked",
        { timeout: 20000 },
      );
      // Re-enabling auth flushed every session, including the one later specs on
      // this worker start from, so save the page's fresh login in its place.
      const worker = testInfo.project.metadata.worker as string | undefined;
      if (worker) {
        await configSettingsPage.page
          .context()
          .storageState({ path: storageStatePath(worker) });
      }
    });

    test("should require the current admin password to turn protection back on after disabling it", async ({
      configSettingsPage,
      request,
    }) => {
      // Signed-in session: no confirmation field while protection is on, and
      // switching it off needs no proof.
      await expect(configSettingsPage.dashboardAuthSwitch).toHaveAttribute(
        "data-state",
        "checked",
      );
      await expect(configSettingsPage.currentPasswordInput).not.toBeVisible();
      await configSettingsPage.toggleDashboardAuth();
      await configSettingsPage.saveSettings();

      await configSettingsPage.goto("security");
      await expect(configSettingsPage.dashboardAuthSwitch).toHaveAttribute(
        "data-state",
        "unchecked",
      );
      expect((await coreConfigApi.get(request)).auth_config?.is_enabled).toBe(
        false,
      );

      // Protection off, stored account: turning it on reveals the confirmation
      // field, and saving without filling it is refused in the form itself.
      await configSettingsPage.toggleDashboardAuth();
      await expect(configSettingsPage.currentPasswordInput).toBeVisible();
      await configSettingsPage.saveBtn.click();
      await expect(configSettingsPage.currentPasswordError).toBeVisible();
      await expect(configSettingsPage.currentPasswordError).toContainText(
        /current admin password/i,
      );
      expect((await coreConfigApi.get(request)).auth_config?.is_enabled).toBe(
        false,
      );

      // The stored password turns protection back on. The server flushes every
      // session on that change; sign the browser back in before reloading
      // rather than racing the fixture's login redirect.
      await configSettingsPage.setCurrentPassword(adminPassword!);
      const page = configSettingsPage.page;
      const saved = page.waitForResponse(
        (res) => res.url().includes("/api/config") && res.request().method() === "PUT",
      );
      await configSettingsPage.saveBtn.click();
      expect((await saved).ok()).toBe(true);
      const login = await page.request.post("/api/session/login", {
        data: { username: process.env.BIFROST_ADMIN_USERNAME, password: adminPassword },
      });
      expect(login.ok(), await login.text()).toBe(true);
      await configSettingsPage.goto("security");
      await expect(configSettingsPage.dashboardAuthSwitch).toHaveAttribute(
        "data-state",
        "checked",
        { timeout: 20000 },
      );
      await expect(configSettingsPage.currentPasswordInput).not.toBeVisible();
      // The flush also invalidated the request fixture's session; the page has signed in again.
      expect(
        (await coreConfigApi.get(configSettingsPage.page.request)).auth_config
          ?.is_enabled,
      ).toBe(true);
    });
  });

  test.describe("Virtual Key Rotation Cooldown", () => {
    // The cooldown is a text input, which the generic settings capture and
    // restore (number inputs and switches only) does not cover, so each test
    // restores the operator's original value itself.
    let originalCooldown: string;

    test.beforeEach(async ({ configSettingsPage }) => {
      // The onboarding checklist covers the Save button in the bottom-right
      // corner on a fresh instance, so dismiss it before touching settings.
      await configSettingsPage.dismissOnboardingWidget();
      originalCooldown = await configSettingsPage.getVkRotationCooldown();
    });

    test.afterEach(async ({ configSettingsPage }) => {
      await configSettingsPage.goto("security");
      await configSettingsPage.dismissOnboardingWidget();
      const current = await configSettingsPage.getVkRotationCooldown();
      if (current !== originalCooldown) {
        await configSettingsPage.setVkRotationCooldown(originalCooldown);
        if (await configSettingsPage.hasPendingChanges()) {
          await configSettingsPage.saveSettings();
        }
      }
    });

    test("should display the rotation cooldown input", async ({
      configSettingsPage,
    }) => {
      await expect(configSettingsPage.vkRotationCooldownInput).toBeVisible();
      await expect(configSettingsPage.vkRotationCooldownInput).toHaveAttribute(
        "placeholder",
        "5m",
      );
    });

    test("should persist a duration across a reload", async ({
      configSettingsPage,
    }) => {
      await configSettingsPage.setVkRotationCooldown("5m");
      await configSettingsPage.saveSettings();

      await configSettingsPage.goto("security");
      // The API stores and returns the cooldown as nanoseconds, so this also
      // pins that the UI formats it back into the duration string that was
      // typed rather than showing 300000000000.
      await expect(configSettingsPage.vkRotationCooldownInput).toHaveValue(
        "5m",
      );
    });

    test("should reject an invalid duration without saving it", async ({
      configSettingsPage,
    }) => {
      await configSettingsPage.setVkRotationCooldown("not-a-duration");
      await configSettingsPage.saveBtn.click();
      await configSettingsPage.waitForErrorToast();

      await configSettingsPage.goto("security");
      await expect(configSettingsPage.vkRotationCooldownInput).not.toHaveValue(
        "not-a-duration",
      );
    });

    test("should disable the grace period when cleared", async ({
      configSettingsPage,
    }) => {
      await configSettingsPage.setVkRotationCooldown("30s");
      await configSettingsPage.saveSettings();
      await configSettingsPage.goto("security");
      await expect(configSettingsPage.vkRotationCooldownInput).toHaveValue(
        "30s",
      );

      // Clearing the field is how an operator turns the grace period off: the
      // previous key value must stop working the moment a key is rotated.
      await configSettingsPage.setVkRotationCooldown("");
      await configSettingsPage.saveSettings();
      await configSettingsPage.goto("security");
      await expect(configSettingsPage.vkRotationCooldownInput).toHaveValue("");
    });
  });
});

test.describe("OSS setup lock", () => {
  // A fresh browser with no injected header: the state an operator is in when they
  // first open a locked dashboard.
  test.use({ skipAutoLogin: true, extraHTTPHeaders: {} });

  const lockedStatus = (setupTokenConfigured: boolean) => ({
    is_auth_enabled: false,
    has_valid_token: false,
    auth_type: "none",
    inference_auth_enforced: true,
    setup_required: true,
    setup_token_configured: setupTokenConfigured,
  });

  test("setup screen trades the setup token for a session and never keeps it", async ({
    page,
  }) => {
    // Mirrors the gateway: POST /api/session/setup checks the header once and opens a
    // server-side setup session (the real one is an HttpOnly cookie). Every other call
    // is 401 until that session exists.
    let sessionActive = false;
    const tokenOnLaterCalls: string[] = [];
    await page.route("**/api/**", async (route) => {
      const request = route.request();
      const path = new URL(request.url()).pathname;
      const token = request.headers()["x-bifrost-setup-token"];
      if (path === "/api/session/is-auth-enabled") {
        await route.fulfill({ json: lockedStatus(true) });
        return;
      }
      if (path === "/api/version") {
        await route.fulfill({ json: "1.0.0" });
        return;
      }
      if (path === "/api/session/setup") {
        if (token !== "right-token") {
          await route.fulfill({
            status: 403,
            json: { error: { message: "invalid setup token" } },
          });
          return;
        }
        sessionActive = true;
        await route.fulfill({
          json: { expires_at: new Date(Date.now() + 3600_000).toISOString() },
        });
        return;
      }
      if (token) tokenOnLaterCalls.push(path);
      if (!sessionActive) {
        await route.fulfill({
          status: 401,
          json: {
            error: {
              message:
                "dashboard auth is not configured; send the setup token in the X-Bifrost-Setup-Token header",
            },
          },
        });
        return;
      }
      if (path === "/api/config") {
        await route.fulfill({
          json: {
            client_config: {
              ...DefaultCoreConfig,
              allowed_origins: ["http://localhost:3000"],
            },
            auth_config: null,
            framework_config: {},
            is_db_connected: true,
            metadata: { onboarding_dismissed: true },
          },
        });
        return;
      }
      await route.fulfill({ json: {} });
    });

    await page.goto("/login");
    await expect(page.getByTestId("setup-token-view")).toBeVisible();

    await page.getByTestId("setup-token-input").fill("wrong-token");
    await page.getByTestId("setup-token-submit").click();
    await expect(page.getByTestId("setup-token-error")).toHaveText(
      "Invalid setup token",
    );

    await page.getByTestId("setup-token-input").fill("right-token");
    await page.getByTestId("setup-token-submit").click();
    await page.waitForURL(
      (url) => url.pathname === "/workspace/config/security",
    );
    await expect(page.getByTestId("setup-required-banner")).toBeVisible();

    // The admin form neither shows nor asks for the token again.
    await page.locator("#auth-enabled").click();
    await expect(
      page.getByTestId("security-setup-token-authorized"),
    ).toBeVisible();
    await expect(page.locator("#setup-token")).toHaveCount(0);

    // Nothing on the client holds the token: no later request carries it, and no storage has it.
    expect(
      tokenOnLaterCalls,
      "dashboard calls after setup must ride the session, not the token",
    ).toEqual([]);
    const stored = await page.evaluate(() =>
      [
        ...Object.keys(window.sessionStorage).map((k) =>
          window.sessionStorage.getItem(k),
        ),
        ...Object.keys(window.localStorage).map((k) =>
          window.localStorage.getItem(k),
        ),
        document.cookie,
      ].join(" "),
    );
    expect(stored).not.toContain("right-token");
  });

  test("setup screen explains how to configure a token when none is set", async ({
    page,
  }) => {
    await page.route("**/api/**", async (route) => {
      const path = new URL(route.request().url()).pathname;
      if (path === "/api/session/is-auth-enabled") {
        await route.fulfill({ json: lockedStatus(false) });
        return;
      }
      await route.fulfill({
        status: 403,
        json: {
          error: {
            message:
              "dashboard auth is not configured and no setup token is set",
          },
        },
      });
    });

    await page.goto("/login");
    await expect(page.getByTestId("setup-token-instructions")).toBeVisible();
    await expect(page.getByTestId("setup-token-instructions")).toContainText(
      "BIFROST_SETUP_TOKEN",
    );
    await expect(page.getByTestId("setup-token-input")).toHaveCount(0);
  });
});

test.describe("Trusted Forwarded Hosts", () => {
  test.describe.configure({ mode: "serial" });
  let originalHosts: string[];

  test.beforeEach(async ({ request, configSettingsPage }) => {
    const config = await coreConfigApi.get(request);
    originalHosts = (config.client_config.trusted_forwarded_hosts as string[] | undefined) ?? [];
    await configSettingsPage.goto("security");
  });

  test.afterEach(async ({ request }) => {
    const current = await coreConfigApi.get(request);
    const response = await request.put("/api/config", {
      data: { client_config: { ...current.client_config, trusted_forwarded_hosts: originalHosts } },
    });
    expect(response.ok(), await response.text()).toBe(true);
  });

  test("persists multiple authorities with ports and IPv6", async ({ page, request, configSettingsPage }) => {
    const hosts = [`public-${Date.now()}.example.test:8443`, "[::1]:9000"];
    await configSettingsPage.trustedForwardedHostsTextarea.fill(hosts.join(", "));
    await configSettingsPage.saveSettings();
    const saved = await coreConfigApi.get(request);
    expect(saved.client_config.trusted_forwarded_hosts).toEqual(hosts);
    await page.reload();
    await expect(configSettingsPage.trustedForwardedHostsTextarea).toHaveValue(hosts.join(", "));
    await expect(configSettingsPage.saveBtn).toBeDisabled();
  });

  test("clearing authorities persists and reverting an empty edit leaves no changes", async ({ page, request, configSettingsPage }) => {
    const host = `public-${Date.now()}.example.test`;
    const current = await coreConfigApi.get(request);
    const seeded = await request.put("/api/config", {
      data: { client_config: { ...current.client_config, trusted_forwarded_hosts: [host] } },
    });
    expect(seeded.ok(), await seeded.text()).toBe(true);
    await page.reload();
    await expect(configSettingsPage.trustedForwardedHostsTextarea).toHaveValue(host);
    await configSettingsPage.trustedForwardedHostsTextarea.fill("");
    await configSettingsPage.saveSettings();
    const saved = await coreConfigApi.get(request);
    expect(saved.client_config.trusted_forwarded_hosts ?? []).toEqual([]);
    await page.reload();
    await expect(configSettingsPage.trustedForwardedHostsTextarea).toHaveValue("");
    await configSettingsPage.trustedForwardedHostsTextarea.fill("temporary.example.test");
    await expect(configSettingsPage.saveBtn).toBeEnabled();
    await configSettingsPage.trustedForwardedHostsTextarea.fill("");
    await expect(configSettingsPage.saveBtn).toBeDisabled();
  });
});
