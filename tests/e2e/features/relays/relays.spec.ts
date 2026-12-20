import type { APIRequestContext } from "@playwright/test";
import { createServer } from "http";
import type { AddressInfo } from "net";
import { expect, test } from "../../core/fixtures/base.fixture";
import { fillSelect } from "../../core/utils/test-helpers";

const API = "/api/relays";
const VK_API = "/api/governance/virtual-keys";
const created: string[] = [];
const createdVkIds: string[] = [];

/** Reads a relay back from the API; secrets come back redacted. */
async function getRelay(request: APIRequestContext, name: string) {
  const res = await request.get(`${API}/${name}`);
  expect(res.status(), await res.text()).toBe(200);
  return res.json();
}

test.describe("Relays", () => {
  test.afterEach(async ({ relaysPage: page, request }) => {
    await page.closeSheets().catch(() => undefined);
    for (const id of createdVkIds.splice(0)) {
      await request.delete(`${VK_API}/${id}`).catch(() => undefined);
    }
    for (const name of created.splice(0)) {
      await request.delete(`${API}/${name}`).catch(() => undefined);
    }
  });

  test("creates an endpoint, prices a route override and previews its cost", async ({
    relaysPage: page,
  }) => {
    const name = `e2e-pte-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.createEndpoint(name, "https://api.example.com", "sk-e2e-secret");
    await page.select(name);
    await expect(page.editor).toBeVisible();

    // The header names the relay and summarizes how callers reach it.
    await expect(page.page.getByTestId("relay-title")).toHaveText(name);
    await expect(page.page.getByTestId("relay-detail-gateway")).toContainText(`/relay/${name}`);
    await expect(page.page.getByTestId("relay-detail-upstream")).toContainText("https://api.example.com");
    await expect(page.page.getByTestId("relay-routes-count")).toHaveText("0");

    // Endpoint-level pricing lives on the General tab of the config sheet.
    await page.openConfigTab("general");
    await page.page.getByTestId("relay-usage-cost-per-request").fill("0.001");
    await page.page.getByTestId("relay-save-general").click();
    await expect(page.getToast("success")).toBeVisible();
    await page.page.keyboard.press("Escape");

    // A route whose override adds a per-unit charge read from the response.
    await page.page.getByTestId("relay-routes-add").click();
    await page.page.getByTestId("relay-route-path").fill("/search");
    // The override is collapsed until opened.
    await expect(page.page.getByTestId("relay-route-usage-units-path")).toBeHidden();
    await page.page.getByTestId("relay-route-pricing-toggle").click();
    await page.page.getByTestId("relay-route-usage-units-path").fill("usage.credits");
    await page.page.getByTestId("relay-route-usage-cost-per-unit").fill("0.008");
    await page.page.getByTestId("relay-route-save").click();
    await expect(page.page.getByTestId("relay-route-row-0")).toContainText("/search");
    await expect(page.page.getByTestId("relay-route-row-0")).toContainText("Override");
    await expect(page.page.getByTestId("relay-route-enabled-switch-0")).toBeChecked();

    // Test a call against the saved mapping: 0.001 + 4 * 0.008.
    await page.page.getByTestId("relay-preview-toggle").click();
    await expect(page.page.getByTestId("relay-preview-sheet")).toBeVisible();
    // The status takes three digits; letters and a fourth digit are refused as typed.
    const status = page.page.getByTestId("relay-preview-status");
    await status.fill("");
    await status.pressSequentially("2001sas");
    await expect(status).toHaveValue("200");
    await page.page.getByTestId("relay-preview-path").fill("/search");
    await page.page.getByTestId("relay-preview-response-body").fill('{"usage":{"credits":4}}');
    await page.page.getByTestId("relay-preview-run").click();
    await expect(page.page.getByTestId("relay-preview-cost")).toHaveText("$0.033");
    await expect(page.page.getByTestId("relay-preview-formula")).toContainText("4 × $0.008");
  });

  test("warns when the endpoint relays any path", async ({ relaysPage: page }) => {
    const name = `e2e-pte-open-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.createEndpoint(name, "https://api.example.com", "sk-e2e-secret");
    await page.select(name);
    await page.openConfigTab("general");
    await page.page.getByTestId("relay-skip-route-check").click();
    await expect(page.page.getByTestId("relay-all-routes-warning")).toBeVisible();
  });

  test("deletes an endpoint", async ({ relaysPage: page, request }) => {
    const name = `e2e-pte-del-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.createEndpoint(name, "https://api.example.com", "sk-e2e-secret");
    await page.select(name);
    await page.deleteSelected();
    await expect(page.getToast("success")).toBeVisible();
    const res = await request.get(`${API}/${name}`);
    expect(res.status()).toBe(404);
  });

  test("virtual key sheet offers relay access", async ({ page }) => {
    await page.goto("/workspace/virtual-keys");
    await page
      .getByTestId("create-vk-btn")
      .or(page.getByRole("button", { name: /add virtual key|create virtual key/i }))
      .first()
      .click();
    await expect(page.getByTestId("vk-relays-editor")).toBeVisible();
    // A key is grant rows only, like its agent and MCP grants: there is no allow-all switch.
    await expect(page.getByTestId("vk-relays-allow-all")).toHaveCount(0);
  });

  test("relay logs page loads", async ({ page }) => {
    await page.goto("/workspace/relay-logs");
    await expect(
      page.getByTestId("relay-logs-page").or(page.getByTestId("relay-logs-empty")),
    ).toBeVisible();
  });

  // ---------------------------------------------------------------------------------------------
  // Authentication types
  // ---------------------------------------------------------------------------------------------

  test("creates relays with header, query and basic authentication", async ({ relaysPage: page, request }) => {
    const stamp = Date.now();
    await page.goto();

    // Custom header: the header name and an optional literal prefix before the key.
    const header = `e2e-pte-auth-header-${stamp}`;
    created.push(header);
    await page.openCreate();
    await page.page.getByTestId("relay-name").fill(header);
    await page.page.getByTestId("relay-new-base-url").fill("https://api.example.com");
    await expect(page.authTypeTrigger).toContainText("Bearer token");
    await page.selectAuthType("Custom header");
    await page.page.getByTestId("relay-header-name").fill("X-API-Key");
    await page.addSheet.getByPlaceholder("Token ").fill("Token");
    await page.page.getByTestId("relay-credential").fill("sk-header-secret");
    await page.submitCreate(header);
    const headerRelay = await getRelay(request, header);
    expect(headerRelay.auth.type).toBe("header");
    expect(headerRelay.auth.header_name).toBe("X-API-Key");
    expect(headerRelay.auth.value_prefix).toBe("Token");
    // The credential is stored, but never echoed back in the clear.
    expect(headerRelay.credential?.value?.value ?? "").not.toBe("sk-header-secret");

    // Query parameter.
    const query = `e2e-pte-auth-query-${stamp}`;
    created.push(query);
    await page.openCreate();
    await page.page.getByTestId("relay-name").fill(query);
    await page.page.getByTestId("relay-new-base-url").fill("https://api.example.com");
    await page.selectAuthType("Query parameter");
    await expect(page.page.getByTestId("relay-header-name")).toHaveCount(0);
    await page.page.getByTestId("relay-query-param").fill("api_key");
    await page.page.getByTestId("relay-credential").fill("sk-query-secret");
    await page.submitCreate(query);
    const queryRelay = await getRelay(request, query);
    expect(queryRelay.auth.type).toBe("query");
    expect(queryRelay.auth.query_param).toBe("api_key");

    // Basic auth takes user:password in the one credential field.
    const basic = `e2e-pte-auth-basic-${stamp}`;
    created.push(basic);
    await page.openCreate();
    await page.page.getByTestId("relay-name").fill(basic);
    await page.page.getByTestId("relay-new-base-url").fill("https://api.example.com");
    await page.selectAuthType("Basic auth");
    await expect(page.page.getByTestId("relay-query-param")).toHaveCount(0);
    await expect(page.addSheet).toContainText("Credentials (Required)");
    await page.page.getByTestId("relay-credential").fill("user:password");
    await page.submitCreate(basic);
    const basicRelay = await getRelay(request, basic);
    expect(basicRelay.auth.type).toBe("basic");
  });

  test("creates relays with AWS SigV4 explicit credentials and with no authentication", async ({
    relaysPage: page,
    request,
  }) => {
    const stamp = Date.now();
    await page.goto();

    const aws = `e2e-pte-auth-aws-${stamp}`;
    created.push(aws);
    await page.openCreate();
    await page.page.getByTestId("relay-name").fill(aws);
    await page.page.getByTestId("relay-new-base-url").fill("https://textract.us-east-1.amazonaws.com");
    await page.selectAuthType("AWS SigV4");
    // SigV4 has no API key field; it signs with AWS credentials.
    await expect(page.page.getByTestId("relay-credential")).toHaveCount(0);
    await page.page.getByTestId("relay-aws-service").fill("textract");
    await expect(page.page.getByTestId("relay-aws-iam-role-tab")).toHaveAttribute("data-state", "active");
    await expect(page.page.getByTestId("relay-aws-access_key")).toHaveCount(0);
    await page.page.getByTestId("relay-aws-explicit-tab").click();
    await page.page.getByTestId("relay-aws-access_key").fill("AKIAE2EEXAMPLE");
    await page.page.getByTestId("relay-aws-secret_key").fill("e2e-secret-key");
    await page.page.getByTestId("relay-aws-region").fill("us-east-1");
    await page.submitCreate(aws);
    const awsRelay = await getRelay(request, aws);
    expect(awsRelay.auth.type).toBe("aws_sigv4");
    expect(awsRelay.auth.aws?.service).toBe("textract");
    expect(awsRelay.credential?.aws?.region?.value).toBe("us-east-1");
    expect(awsRelay.credential?.aws?.secret_key?.value ?? "").not.toBe("e2e-secret-key");

    const none = `e2e-pte-auth-none-${stamp}`;
    created.push(none);
    await page.openCreate();
    await page.page.getByTestId("relay-name").fill(none);
    await page.page.getByTestId("relay-new-base-url").fill("https://api.example.com");
    await page.selectAuthType("No authentication");
    await expect(page.page.getByTestId("relay-credential")).toHaveCount(0);
    await expect(page.page.getByTestId("relay-aws-service")).toHaveCount(0);
    await page.submitCreate(none);
    const noneRelay = await getRelay(request, none);
    expect(noneRelay.auth.type).toBe("none");
  });

  test("changes the authentication of an existing relay from the config sheet", async ({
    relaysPage: page,
    request,
  }) => {
    const name = `e2e-pte-auth-edit-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.createEndpoint(name, "https://api.example.com", "sk-e2e-secret");
    await page.select(name);

    await page.openConfigTab("authentication");
    await expect(page.authTypeTrigger).toContainText("Bearer token");
    await expect(page.saveButton("authentication")).toBeDisabled();
    await page.selectAuthType("Custom header");
    await page.page.getByTestId("relay-header-name").fill("X-Edited-Key");
    await page.page.getByTestId("relay-credential").fill("sk-edited-secret");
    await page.saveConfigTab("authentication");

    const relay = await getRelay(request, name);
    expect(relay.auth.type).toBe("header");
    expect(relay.auth.header_name).toBe("X-Edited-Key");

    // Reopening shows the saved type.
    await page.closeSheets();
    await page.openConfigTab("authentication");
    await expect(page.authTypeTrigger).toContainText("Custom header");
    await expect(page.page.getByTestId("relay-header-name")).toHaveValue("X-Edited-Key");
  });

  test("creates a per-user headers relay that holds no credential, and warns that a new header name asks for values again", async ({
    relaysPage: page,
    request,
  }) => {
    const name = `e2e-pte-puh-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.openCreate();
    await page.page.getByTestId("relay-name").fill(name);
    await page.page.getByTestId("relay-new-base-url").fill("https://api.example.com");
    await page.selectAuthType("Per-user headers");
    await expect(page.page.getByTestId("relay-credential")).toHaveCount(0);
    await page.page.getByTestId("relay-per-user-header-keys").fill("X-User-Key, X-Tenant");
    await page.submitCreate(name);

    const relay = await getRelay(request, name);
    expect(relay.auth.type).toBe("per_user_headers");
    expect(relay.auth.per_user_header_keys).toEqual(["X-User-Key", "X-Tenant"]);
    expect(relay.credential?.value).toBeUndefined();

    await page.select(name);
    await expect(page.page.getByTestId("relay-detail-auth")).toContainText("Per-user headers");
    await expect(page.page.getByTestId("relay-detail-auth")).toContainText("X-User-Key, X-Tenant");
    await page.openConfigTab("authentication");
    await expect(page.page.getByTestId("relay-per-user-header-keys")).toHaveValue("X-User-Key, X-Tenant");
    await expect(page.page.getByTestId("relay-per-user-header-keys-warning")).toBeVisible();
    await expect(page.saveButton("authentication")).toBeDisabled();
  });

  test("refuses a per-user headers relay with no header names or an invalid one", async ({ relaysPage: page }) => {
    const name = `e2e-pte-puh-bad-${Date.now()}`;
    await page.goto();
    await page.openCreate();
    await page.page.getByTestId("relay-name").fill(name);
    await page.page.getByTestId("relay-new-base-url").fill("https://api.example.com");
    await page.selectAuthType("Per-user headers");
    await page.page.getByTestId("relay-create").click();
    await expect(page.addSheet).toContainText("Declare at least one header name users must supply");
    await page.page.getByTestId("relay-per-user-header-keys").fill("X User");
    await expect(page.addSheet).toContainText("X User is not a valid header name");
    await expect(page.addSheet).toBeVisible();
  });

  test("creates a per-user OAuth relay that registers its OAuth client on save, and warns before replacing it", async ({
    relaysPage: page,
    request,
  }) => {
    const name = `e2e-pte-puo-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.openCreate();
    await page.page.getByTestId("relay-name").fill(name);
    await page.page.getByTestId("relay-new-base-url").fill("https://api.example.com");
    await page.selectAuthType("Per-user OAuth");
    await expect(page.page.getByTestId("relay-credential")).toHaveCount(0);
    await expect(page.page.getByTestId("relay-per-user-oauth-fields")).toBeVisible();
    // Endpoints given by hand, so the save needs neither discovery nor dynamic registration.
    await page.page.getByTestId("relay-oauth-client-id").fill("e2e-relay-client");
    await page.page.getByTestId("relay-oauth-authorize-url").fill("https://auth.example.com/authorize");
    await page.page.getByTestId("relay-oauth-token-url").fill("https://auth.example.com/token");
    await page.page.getByTestId("relay-oauth-scopes").fill("read, write");
    await page.submitCreate(name);

    const relay = await getRelay(request, name);
    expect(relay.auth.type).toBe("per_user_oauth");
    expect(relay.auth.oauth_config_id).toBeTruthy();
    // The OAuth client block is write-only.
    expect(relay.auth.oauth_config).toBeUndefined();
    expect(relay.credential?.value).toBeUndefined();

    await page.select(name);
    await expect(page.page.getByTestId("relay-detail-auth")).toContainText("Per-user OAuth");
    await page.openConfigTab("authentication");
    await expect(page.page.getByTestId("relay-oauth-client-id")).toHaveValue("");
    await expect(page.page.getByTestId("relay-oauth-client-replace-warning")).toHaveCount(0);
    await expect(page.saveButton("authentication")).toBeDisabled();
    await page.page.getByTestId("relay-oauth-client-id").fill("e2e-relay-client-2");
    await expect(page.page.getByTestId("relay-oauth-client-replace-warning")).toBeVisible();
  });

  test("a key's own header values for a relay are submitted on the relay page its 401 names, and listed among relay credentials only", async ({
    page,
    request,
  }) => {
    const stamp = Date.now();
    const relayName = `e2e-pte-puh-flow-${stamp}`;
    created.push(relayName);
    const relayRes = await request.post(API, {
      data: {
        name: relayName,
        base_url: "https://api.example.com",
        skip_route_check: true,
        auth: { type: "per_user_headers", per_user_header_keys: ["X-User-Key"] },
      },
    });
    expect(relayRes.status(), await relayRes.text()).toBe(201);
    const vkRes = await request.post(VK_API, {
      data: { name: `e2e-pte-puh-key-${stamp}`, is_active: true, relay_configs: [{ relay_name: relayName, routes: ["*"] }] },
    });
    expect(vkRes.ok(), await vkRes.text()).toBeTruthy();
    const vk = (await vkRes.json()).virtual_key;
    createdVkIds.push(vk.id);

    // A call without values is refused before anything goes upstream, naming the page to submit them on.
    const call = await request.post(`/relay/${relayName}/v1/search`, { headers: { "x-bf-vk": vk.value }, data: { q: "x" } });
    expect(call.status(), await call.text()).toBe(401);
    const refusal = (await call.json()) as { extra_fields?: { relay_auth_required?: { kind: string; relay_name: string; submit_url: string } } };
    const required = refusal.extra_fields?.relay_auth_required;
    expect(required?.kind).toBe("headers");
    expect(required?.relay_name).toBe(relayName);
    const submit = new URL(required?.submit_url ?? "");

    expect(submit.pathname).toBe("/workspace/relay-sessions/auth");

    await page.goto(`${submit.pathname}${submit.search}${submit.hash}`);
    await expect(page.getByRole("heading", { name: `Your header values for ${relayName}` })).toBeVisible();
    await page.getByTestId("relay-auth-headers-input-x-user-key").fill("user-key-1");
    await page.getByTestId("relay-auth-headers-submit-btn").click();
    await expect(page.getByTestId("relay-auth-headers-saved")).toHaveText(
      `Bifrost stored your values for ${relayName}. You can close this tab and retry the original request.`,
    );

    // The credential is on the relay credentials page and not on the MCP sessions page.
    await page.goto("/workspace/relay-sessions");
    const relayRows = page.locator('[data-testid^="relay-session-row-"]').filter({ hasText: relayName });
    await expect(relayRows.first()).toBeVisible({ timeout: 10000 });
    await expect(relayRows.first()).toContainText("Headers");
    const mcpSessions = await request.get("/api/mcp/sessions?limit=500");
    expect(mcpSessions.ok(), await mcpSessions.text()).toBeTruthy();
    expect(JSON.stringify(await mcpSessions.json())).not.toContain(relayName);
  });

  // ---------------------------------------------------------------------------------------------
  // Routes
  // ---------------------------------------------------------------------------------------------

  test("adds, edits, disables and removes routes with header matchers", async ({ relaysPage: page, request }) => {
    const name = `e2e-pte-routes-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.createEndpoint(name, "https://api.example.com", "sk-e2e-secret");
    // Give the relay a fee, so a billable route shows a price while a non-billable one stays free.
    const priced = await request.put(`${API}/${name}`, {
      data: {
        name,
        base_url: "https://api.example.com",
        auth: { type: "bearer" },
        credential: { value: { value: "sk-e2e-secret" } },
        usage: { cost_per_request: 0.001 },
      },
    });
    expect(priced.status(), await priced.text()).toBe(200);
    await page.goto();
    await page.select(name);
    await expect(page.routesEmpty).toBeVisible();

    // A GET route with a header matcher; GETs are free by default.
    await page.addRoute({
      method: "GET",
      path: "/v1/status",
      headers: [{ name: "X-Amz-Target", value: "Textract.Analyze*" }],
    });
    await expect(page.routesEmpty).toHaveCount(0);
    await expect(page.routeRow(0)).toContainText("GET");
    await expect(page.routeRow(0)).toContainText("/v1/status");
    await expect(page.routeRow(0)).toContainText("X-Amz-Target: Textract.Analyze*");
    await expect(page.routeRow(0)).toContainText("Free");
    await expect(page.routeEnabledSwitch(0)).toBeChecked();

    // Clearing a matcher's name keeps the row and its value, so saving is refused rather than
    // silently dropping the matcher and widening the route.
    await page.openEditRoute(0);
    await page.page.getByTestId("relay-route-header-name-0").fill("");
    await expect(page.page.getByTestId("relay-route-header-value-0")).toHaveValue("Textract.Analyze*");
    await page.page.getByTestId("relay-route-save").click();
    await expect(page.routeSheet).toContainText("A header matcher needs a header name");
    await page.page.getByTestId("relay-route-header-name-0").fill("X-Amz-Target");
    await page.saveRoute();
    await expect(page.routeRow(0)).toContainText("X-Amz-Target: Textract.Analyze*");

    // Renaming a second matcher to the first one's name is refused too, rather than saving its old name.
    await page.openEditRoute(0);
    await page.page.getByTestId("relay-route-header-name-1").fill("X-Kind");
    await page.page.getByTestId("relay-route-header-value-1").fill("poll");
    await page.page.getByTestId("relay-route-header-name-1").fill("X-Amz-Target");
    await page.page.getByTestId("relay-route-save").click();
    await expect(page.routeSheet).toContainText("This header is already matched on this route");
    await page.closeSheets();
    expect((await getRelay(request, name)).routes[0].headers).toEqual({ "X-Amz-Target": "Textract.Analyze*" });

    // A POST route (the default method) with no matcher. Routes are saved in the order they were
    // added; the gateway ranks them itself, and two literal paths keep that order.
    await page.addRoute({ path: "/v1/search" });
    await expect(page.routeRow(1)).toContainText("POST");
    await expect(page.routeRow(1)).toContainText("/v1/search");
    await expect(page.routeRow(1)).not.toContainText("Free");
    await expect(page.routeRow(0)).toContainText("/v1/status");

    let relay = await getRelay(request, name);
    expect(relay.routes).toHaveLength(2);
    expect(relay.routes[1]).toMatchObject({ method: "POST", path: "/v1/search" });
    expect(relay.routes[0].method).toBe("GET");
    expect(relay.routes[0].headers).toEqual({ "X-Amz-Target": "Textract.Analyze*" });

    // Edit: widen /v1/search into a catch-all. It keeps its saved place, and is listed after the
    // literal route, which the gateway tries first.
    await page.openEditRoute(1);
    await expect(page.page.getByTestId("relay-route-path")).toHaveValue("/v1/search");
    await page.fillRoute({ path: "/v1/search/**" });
    await page.saveRoute();
    await expect(page.routeRow(0)).toContainText("/v1/status");
    await expect(page.routeRow(1)).toContainText("/v1/search/**");
    await expect(page.routeRows().nth(0)).toContainText("/v1/status");
    await expect(page.routeRows().nth(1)).toContainText("/v1/search/**");

    // Disable from the row switch.
    await page.routeEnabledSwitch(1).click();
    await page.waitForSuccessToast("Route disabled");
    await expect(page.routeEnabledSwitch(1)).not.toBeChecked();
    relay = await getRelay(request, name);
    expect(relay.routes[1].path).toBe("/v1/search/**");
    expect(relay.routes[1].enabled).toBe(false);

    // Re-enable it.
    await page.routeEnabledSwitch(1).click();
    await page.waitForSuccessToast("Route enabled");
    await expect(page.routeEnabledSwitch(1)).toBeChecked();

    // Remove the first; the second moves up.
    await page.removeRoute(0);
    await expect(page.routeRow(1)).toHaveCount(0);
    await expect(page.routeRow(0)).toContainText("/v1/search/**");
    relay = await getRelay(request, name);
    expect(relay.routes).toHaveLength(1);
    expect(relay.routes[0].path).toBe("/v1/search/**");

    await page.removeRoute(0);
    await expect(page.routesEmpty).toBeVisible();
    relay = await getRelay(request, name);
    expect(relay.routes ?? []).toHaveLength(0);
  });

  test("Tab in a body override name moves to that row's value, not the header table's", async ({ relaysPage: page }) => {
    const name = `e2e-pte-tab-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.createEndpoint(name, "https://api.example.com", "sk-e2e-secret");
    await page.select(name);
    await page.openAddRoute();
    await page.page.getByTestId("relay-route-body-override-name-0").fill("search_depth");
    await page.page.getByTestId("relay-route-body-override-name-0").press("Tab");
    await expect(page.page.getByTestId("relay-route-body-override-value-0")).toBeFocused();
    await expect(page.page.getByTestId("relay-route-header-value-0")).not.toBeFocused();
  });

  test("adds an async job as one start route: callers' status checks need no route of their own", async ({ relaysPage: page, request }) => {
    const name = `e2e-pte-job-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.createEndpoint(name, "https://textract.example.com", "sk-e2e-secret");
    await page.select(name);
    await expect(page.routesEmpty).toBeVisible();

    await page.openAddAsyncJob();
    await page.fillAsyncJob({
      start: { path: "/", headers: [{ name: "X-Amz-Target", value: "Textract.StartDocumentAnalysis" }] },
      fee: "0.01",
      idPath: "JobId",
      poll: { method: "POST", path: "/", headers: [{ name: "X-Amz-Target", value: "Textract.GetDocumentAnalysis" }] },
      statusPath: "JobStatus",
      succeeded: "SUCCEEDED",
      failed: "FAILED",
    });
    // A status check that never names the job is refused on the field, as the gateway would refuse it.
    await page.page.getByTestId("relay-async-job-save").click();
    await expect(page.asyncJobSheet).toContainText("every check asks about no job");
    await page.page.getByTestId("relay-job-poll-body").fill('{"JobId":"{{job.id}}"}');
    await page.page.getByTestId("relay-job-poll-content-type").fill("application/x-amz-json-1.1");
    await page.saveAsyncJob();

    // The gateway relays status checks free, so only the start route is saved.
    const relay = await getRelay(request, name);
    expect(relay.routes).toHaveLength(1);
    expect(relay.routes[0]).toMatchObject({
      method: "POST",
      path: "/",
      headers: { "X-Amz-Target": "Textract.StartDocumentAnalysis" },
      usage: { cost_per_request: 0.01 },
      job: { id_path: "JobId", poll: { method: "POST", path: "/" }, status_path: "JobStatus", succeeded: ["SUCCEEDED"], failed: ["FAILED"] },
    });
    const rows = page.routeRows();
    await expect(rows).toHaveCount(1);
    await expect(rows.nth(0).locator('[data-testid^="relay-route-job-badge-"]')).toBeVisible();

    // Editing the start route opens the job again.
    await page.page.getByTestId("relay-route-actions-0").click();
    await page.page.getByTestId("relay-route-edit-0").click();
    await expect(page.asyncJobSheet).toBeVisible();
    await expect(page.page.getByTestId("relay-job-id-path")).toHaveValue("JobId");
    await page.page.getByTestId("relay-job-reused-id").click();
    await page.saveAsyncJob();
    const saved = await getRelay(request, name);
    expect(saved.routes).toHaveLength(1);
    expect(saved.routes[0].job.reused_id_is_new_job).toBe(true);
  });

  test("usage preview shows a sample that is a job's status check as relayed free", async ({ relaysPage: page, request }) => {
    const name = `e2e-pte-job-preview-${Date.now()}`;
    created.push(name);
    const res = await request.post(API, {
      data: {
        name,
        base_url: "https://jobs.example.com",
        auth: { type: "bearer" },
        credential: { value: { value: "sk-e2e-secret" } },
        routes: [
          {
            method: "POST",
            path: "/v1/jobs",
            usage: { cost_per_request: 0.01 },
            job: { id_path: "id", poll: { method: "GET", path: "/v1/jobs/{{job.id}}" }, status_path: "status", succeeded: ["done"] },
          },
        ],
      },
    });
    expect(res.status(), await res.text()).toBe(201);

    await page.goto();
    await page.select(name);
    await page.page.getByTestId("relay-preview-toggle").click();
    await expect(page.page.getByTestId("relay-preview-sheet")).toBeVisible();
    await fillSelect(page.page, '[data-testid="relay-preview-method"]', "GET");
    await page.page.getByTestId("relay-preview-path").fill("/v1/jobs/job-123");
    await page.page.getByTestId("relay-preview-response-body").fill('{"status":"running"}');
    await page.page.getByTestId("relay-preview-run").click();
    // No route lists GET /v1/jobs/**, yet the gateway relays the job's status check free.
    await expect(page.page.getByTestId("relay-preview-status-check")).toBeVisible();
    // And it is free: no charge, and the billing badge says so.
    await expect(page.page.getByTestId("relay-preview-cost")).toHaveText("$0");
    await expect(page.page.getByTestId("relay-preview-result")).toContainText("Not charged");
  });

  test("route sheet flags a malformed path pattern under the field and saves nothing", async ({ relaysPage: page, request }) => {
    const name = `e2e-pte-glob-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.createEndpoint(name, "https://api.example.com", "sk-e2e-secret");
    await page.select(name);

    await page.openAddRoute();
    const path = page.page.getByTestId("relay-route-path");
    await path.fill("/a/[b");
    // Flagged as typed, before any save.
    await expect(path).toHaveAttribute("aria-invalid", "true");
    await expect(page.routeSheet).toContainText("This path has a malformed pattern");
    await page.page.getByTestId("relay-route-save").click();
    await expect(page.routeSheet).toContainText("This path has a malformed pattern");
    // Fixed as typed, the message goes and the route saves.
    await path.fill("/a/[b]");
    await expect(page.routeSheet).not.toContainText("This path has a malformed pattern");
    await expect(path).toHaveAttribute("aria-invalid", "false");
    await page.saveRoute();
    expect((await getRelay(request, name)).routes.map((r: { path: string }) => r.path)).toEqual(["/a/[b]"]);
  });

  test("deleting a job's start route removes only that route", async ({ relaysPage: page, request }) => {
    const name = `e2e-pte-job-delete-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.createEndpoint(name, "https://jobs.example.com", "sk-e2e-secret");
    await page.select(name);
    await page.openAddAsyncJob();
    await page.fillAsyncJob({
      start: { path: "/jobs" },
      idPath: "id",
      poll: { method: "POST", path: "/jobs/{{job.id}}" },
      statusPath: "status",
      succeeded: "done",
    });
    await page.saveAsyncJob();
    let relay = await getRelay(request, name);
    expect(relay.routes.map((r: { method: string; path: string }) => `${r.method} ${r.path}`)).toEqual(["POST /jobs"]);

    await page.page.getByTestId("relay-route-actions-0").click();
    await page.page.getByTestId("relay-route-remove-0").click();
    await page.page.getByTestId("relay-route-delete-confirm").click();
    await page.waitForSuccessToast("Route deleted");
    relay = await getRelay(request, name);
    expect(relay.routes ?? []).toHaveLength(0);
  });

  test("async job sheet keeps each job's status check headers and its route settings", async ({ relaysPage: page, request }) => {
    const name = `e2e-pte-job-edit-${Date.now()}`;
    created.push(name);
    const job = (path: string, headers: Record<string, string>) => ({
      id_path: "id",
      poll: { method: "GET", path: `${path}/{{job.id}}`, headers },
      status_path: "status",
      succeeded: ["done"],
    });
    await page.goto();
    await page.createEndpoint(name, "https://api.example.com", "sk-e2e-secret");
    const saved = await request.put(`${API}/${name}`, {
      data: {
        name,
        base_url: "https://api.example.com",
        auth: { type: "bearer" },
        credential: { value: { value: "sk-e2e-secret" } },
        routes: [
          { method: "POST", path: "/a", job: job("/a", { "X-Mode": "A" }) },
          { method: "POST", path: "/b", job: job("/b", { "X-Mode": "B", "X-Region": "east" }) },
        ],
      },
    });
    expect(saved.status(), await saved.text()).toBe(200);
    await page.goto();
    await page.select(name);
    const relay = await getRelay(request, name);
    const indexOf = (path: string) => relay.routes.findIndex((r: { path: string }) => r.path === path);
    const openJob = async (index: number) => {
      await page.page.getByTestId(`relay-route-actions-${index}`).click();
      await page.page.getByTestId(`relay-route-edit-${index}`).click();
      await expect(page.asyncJobSheet).toBeVisible();
    };

    // Opening a second job shows its own headers, and editing one keeps the other.
    await openJob(indexOf("/a"));
    await expect(page.page.locator('[data-testid^="relay-job-poll-header-name-"]')).toHaveCount(1);
    await page.page.getByTestId("relay-async-job-cancel").click();
    await expect(page.asyncJobSheet).toBeHidden();
    await openJob(indexOf("/b"));
    const names = page.page.locator('[data-testid^="relay-job-poll-header-name-"]');
    await expect(names).toHaveCount(2);
    const modeRow = (await names.nth(0).inputValue()) === "X-Mode" ? 0 : 1;
    await page.page.getByTestId(`relay-job-poll-header-value-${modeRow}`).fill("C");
    await page.saveAsyncJob();
    let current = await getRelay(request, name);
    expect(current.routes.find((r: { path: string }) => r.path === "/b").job.poll.headers).toEqual({ "X-Mode": "C", "X-Region": "east" });
    expect(current.routes.find((r: { path: string }) => r.path === "/a").job.poll.headers).toEqual({ "X-Mode": "A" });

    // A job route's body overrides are reached through its route settings, and the job survives.
    const start = current.routes.findIndex((r: { path: string }) => r.path === "/b");
    await page.page.getByTestId(`relay-route-actions-${start}`).click();
    await page.page.getByTestId(`relay-route-settings-${start}`).click();
    await expect(page.routeSheet).toBeVisible();
    await page.waitForSheetAnimation();
    await page.fillBodyOverrides("relay-route-body-override", [{ path: "search_depth", value: '"advanced"' }]);
    await page.saveRoute();
    current = await getRelay(request, name);
    const route = current.routes.find((r: { path: string }) => r.path === "/b");
    expect(route.body_overrides).toEqual({ search_depth: "advanced" });
    expect(route.job.id_path).toBe("id");
  });

  test("async job sheet refuses a per-unit price with no units path, whatever route status checks reach", async ({ relaysPage: page, request }) => {
    const name = `e2e-pte-job-refuse-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.createEndpoint(name, "https://api.example.com", "sk-e2e-secret");
    const saved = await request.put(`${API}/${name}`, {
      data: {
        name,
        base_url: "https://api.example.com",
        auth: { type: "bearer" },
        credential: { value: { value: "sk-e2e-secret" } },
        routes: [{ method: "GET", path: "/jobs/**", enabled: false }],
      },
    });
    expect(saved.status(), await saved.text()).toBe(200);
    await page.goto();
    await page.select(name);
    await page.openAddAsyncJob();
    await page.fillAsyncJob({ start: { path: "/jobs" }, idPath: "id", poll: { method: "GET", path: "/jobs/{{job.id}}" }, statusPath: "status", succeeded: "done" });
    // A disabled route on the status path no longer blocks the job: the gateway relays status checks itself.
    await expect(page.page.getByTestId("relay-async-job-save")).toBeEnabled();
    await page.page.getByTestId("relay-job-usage-cost-per-unit").fill("0.5");
    await page.page.getByTestId("relay-async-job-save").click();
    await expect(page.page.getByTestId("relay-job-usage-units-path")).toHaveAttribute("aria-invalid", "true");
    await expect(page.asyncJobSheet).toBeVisible();
    expect((await getRelay(request, name)).routes).toHaveLength(1);
  });

  test("lists routes in the order the gateway tries them, and edits the route each row shows", async ({ relaysPage: page, request }) => {
    const name = `e2e-pte-order-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.createEndpoint(name, "https://api.example.com", "sk-e2e-secret");
    const saved = await request.put(`${API}/${name}`, {
      data: {
        name,
        base_url: "https://api.example.com",
        auth: { type: "bearer" },
        credential: { value: { value: "sk-e2e-secret" } },
        routes: [
          { method: "GET", path: "/**" },
          { method: "GET", path: "/jobs/**" },
          { method: "GET", path: "/jobs/metrics" },
        ],
      },
    });
    expect(saved.status(), await saved.text()).toBe(200);
    expect((await saved.json()).match_order).toEqual([2, 1, 0]);
    await page.goto();
    await page.select(name);

    // The most specific route is listed first; each row keeps its saved index in its test ids.
    const rows = page.routeRows();
    await expect(rows.nth(0)).toHaveAttribute("data-testid", "relay-route-row-2");
    await expect(rows.nth(1)).toHaveAttribute("data-testid", "relay-route-row-1");
    await expect(rows.nth(2)).toHaveAttribute("data-testid", "relay-route-row-0");

    // Toggling and deleting the first row act on the route it shows, not on saved position 0.
    await page.routeEnabledSwitch(2).click();
    await page.waitForSuccessToast("Route disabled");
    let relay = await getRelay(request, name);
    expect(relay.routes.find((r: { path: string }) => r.path === "/jobs/metrics").enabled).toBe(false);
    expect(relay.routes.find((r: { path: string }) => r.path === "/**").enabled ?? true).toBe(true);
    await page.removeRoute(2);
    relay = await getRelay(request, name);
    expect(relay.routes.map((r: { path: string }) => r.path)).toEqual(["/**", "/jobs/**"]);
  });

  test("sets body overrides on a route and on the relay, refusing a value that is not JSON", async ({ relaysPage: page, request }) => {
    const name = `e2e-pte-body-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.createEndpoint(name, "https://api.example.com", "sk-e2e-secret");
    await page.select(name);

    // A bare word is not JSON, so the route is refused until the string is quoted.
    await page.openAddRoute();
    await page.fillRoute({ path: "/search", bodyOverrides: [{ path: "search_depth", value: "advanced" }] });
    await page.page.getByTestId("relay-route-save").click();
    await expect(page.routeSheet).toContainText('Enter a JSON value, such as true, 5 or "advanced" (text needs quotes)');
    await page.page.getByTestId("relay-route-body-override-value-0").fill('"advanced"');
    await page.fillBodyOverrides("relay-route-body-override", [{ path: "options.max_results", value: "5" }]);
    await page.saveRoute();
    // The chip counts the route's enforced fields and lists them on hover.
    const bodyBadge = page.page.getByTestId("relay-route-body-badge-0");
    await expect(bodyBadge).toHaveText("2 enforced fields");
    await expect(bodyBadge).toHaveAttribute("title", /search_depth/);
    await expect(bodyBadge).toHaveAttribute("title", /options\.max_results/);
    let relay = await getRelay(request, name);
    expect(relay.routes[0].body_overrides).toEqual({ search_depth: "advanced", "options.max_results": 5 });

    // The relay's own fields are set on the Advanced tab and shown on the route as inherited.
    await page.openConfigTab("advanced");
    await page.fillBodyOverrides("relay-body-override", [{ path: "include_usage", value: "true" }]);
    await page.saveConfigTab("advanced");
    relay = await getRelay(request, name);
    expect(relay.body_overrides).toEqual({ include_usage: true });
    expect(relay.routes[0].body_overrides).toEqual({ search_depth: "advanced", "options.max_results": 5 });
    await page.closeSheets();
    await page.openEditRoute(0);
    await expect(page.page.getByTestId("relay-route-body-override-inherited")).toContainText("include_usage");
    // Saved fields come back in key order.
    await expect(page.page.getByTestId("relay-route-body-override-name-0")).toHaveValue("options.max_results");
    await expect(page.page.getByTestId("relay-route-body-override-value-1")).toHaveValue('"advanced"');

    // Turning the relay's fields off on this route is saved.
    await expect(page.page.getByTestId("relay-route-inherit-body-overrides")).toBeChecked();
    await page.page.getByTestId("relay-route-inherit-body-overrides").click();
    await expect(page.page.getByTestId("relay-route-body-override-inherited")).toHaveCount(0);
    await page.saveRoute();
    relay = await getRelay(request, name);
    expect(relay.routes[0].inherit_body_overrides).toBe(false);
    expect(relay.routes[0].body_overrides).toEqual({ search_depth: "advanced", "options.max_results": 5 });

    // A route edit made from the table (the enabled switch) keeps the route's body overrides.
    await page.routeEnabledSwitch(0).click();
    await page.waitForSuccessToast("Route disabled");
    relay = await getRelay(request, name);
    expect(relay.routes[0].enabled).toBe(false);
    expect(relay.routes[0].body_overrides).toEqual({ search_depth: "advanced", "options.max_results": 5 });
    expect(relay.routes[0].inherit_body_overrides).toBe(false);

    // A field set twice under different letter case is refused on the relay too.
    await page.openConfigTab("advanced");
    await page.fillBodyOverrides("relay-body-override", [{ path: "Include_Usage", value: "false" }]);
    await page.saveButton("advanced").click();
    await expect(page.configSheet).toContainText("This field is already set (paths ignore letter case)");
    expect((await getRelay(request, name)).body_overrides).toEqual({ include_usage: true });
  });

  test("refuses letters in a route price and clears a price back to the relay's", async ({ relaysPage: page, request }) => {
    const name = `e2e-pte-price-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.createEndpoint(name, "https://api.example.com", "sk-e2e-secret");
    await page.select(name);

    await page.openAddRoute();
    await page.fillRoute({ path: "/search" });
    await page.page.getByTestId("relay-route-pricing-toggle").click();
    const fee = page.page.getByTestId("relay-route-usage-cost-per-request");
    // Letters and signs are refused as typed, rather than shown while the form holds nothing.
    await fee.pressSequentially("e-1");
    await expect(fee).toHaveValue("1");
    await fee.fill("0.5");
    await page.saveRoute();
    let relay = await getRelay(request, name);
    expect(relay.routes[0].usage).toEqual({ cost_per_request: 0.5 });

    // Emptying the field stays empty and saves the route with no override.
    await page.openEditRoute(0);
    await page.page.getByTestId("relay-route-pricing-toggle").click();
    await expect(fee).toHaveValue("0.5");
    await fee.fill("");
    await expect(fee).toHaveValue("");
    await page.saveRoute();
    relay = await getRelay(request, name);
    expect(relay.routes[0].usage).toBeUndefined();
  });

  test("imports routes from an OpenAPI document fetched by URL", async ({ relaysPage: page, request }) => {
    // The gateway fetches the document (the browser could not, across origins); a relative server
    // resolves against the URL the document was read from.
    const spec = JSON.stringify({
      openapi: "3.0.0",
      info: { title: "Search API", version: "2" },
      servers: [{ url: "/v1" }],
      paths: { "/search": { post: { responses: { "200": { description: "ok" } } } }, "/status": { get: { responses: { "200": { description: "ok" } } } } },
    });
    const specServer = createServer((req, res) => {
      if (req.url === "/slow.json") {
        // Answers well after the dialog is cancelled; its document must not reach the reopened one.
        setTimeout(() => {
          res.writeHead(200, { "Content-Type": "application/json" });
          res.end(spec);
        }, 3000);
        return;
      }
      if (req.url === "/openapi.json") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(spec);
        return;
      }
      res.writeHead(404).end();
    });
    await new Promise<void>((resolve) => specServer.listen(0, "127.0.0.1", () => resolve()));
    const { port } = specServer.address() as AddressInfo;
    try {
      const name = `e2e-pte-import-${Date.now()}`;
      created.push(name);
      await page.goto();
      await page.createEndpoint(name, "https://api.example.com", "sk-e2e-secret");
      await page.select(name);

      await page.page.getByTestId("relay-routes-import").click();
      // The import opens in a side panel, not a modal dialog.
      await expect(page.page.getByTestId("relay-openapi-sheet")).toBeVisible();
      await page.page.getByTestId("openapi-spec-source-tab-url").click();
      const url = page.page.getByTestId("openapi-spec-url-input");

      // Cancelling during a fetch leaves nothing behind: the reopened dialog can fetch at once, and
      // the cancelled request's document never shows up in it.
      await url.fill(`http://127.0.0.1:${port}/slow.json`);
      await page.page.getByTestId("openapi-parse-btn").click();
      await expect(page.page.getByTestId("openapi-parse-btn")).toBeDisabled();
      await page.page.keyboard.press("Escape");
      await page.page.getByTestId("relay-routes-import").click();
      await page.page.getByTestId("openapi-spec-source-tab-url").click();
      await url.fill("https://example.invalid/spec.json");
      await expect(page.page.getByTestId("openapi-parse-btn")).toBeEnabled();
      await page.page.waitForTimeout(3500);
      await expect(page.page.getByTestId("relay-openapi-preview")).toHaveCount(0);

      // A relative address is refused before anything is fetched.
      await url.fill("/openapi.json");
      await page.page.getByTestId("openapi-parse-btn").click();
      await expect(page.page.getByTestId("openapi-spec-url-error")).toContainText("absolute http(s) URL");

      // A missing document reports the gateway's error.
      await url.fill(`http://127.0.0.1:${port}/missing.json`);
      await page.page.getByTestId("openapi-parse-btn").click();
      await expect(page.page.getByTestId("openapi-parse-error")).toContainText(/could not load spec_url/i);

      await url.fill(`http://127.0.0.1:${port}/openapi.json`);
      await page.page.getByTestId("openapi-parse-btn").click();
      const preview = page.page.getByTestId("relay-openapi-preview");
      await expect(preview).toContainText("Search API");
      await expect(preview).toContainText("2 routes");
      await expect(preview).toContainText(`http://127.0.0.1:${port}/v1`);
      await page.page.getByTestId("relay-openapi-import").click();
      await expect(page.page.getByTestId("relay-openapi-sheet")).toBeHidden();

      // The import is staged for review before it replaces the routes.
      await page.page.getByRole("button", { name: "Apply import" }).click();
      await page.waitForSuccessToast();
      const relay = await getRelay(request, name);
      expect(relay.routes.map((r: { method: string; path: string }) => `${r.method} ${r.path}`)).toEqual(["POST /search", "GET /status"]);
    } finally {
      await new Promise<void>((resolve) => specServer.close(() => resolve()));
    }
  });

  // ---------------------------------------------------------------------------------------------
  // Advanced, Network and Proxy tabs
  // ---------------------------------------------------------------------------------------------

  test("saves the Advanced, Network and Proxy tabs of the config sheet", async ({ relaysPage: page, request }) => {
    const name = `e2e-pte-tabs-${Date.now()}`;
    created.push(name);
    await page.goto();
    await page.createEndpoint(name, "https://api.example.com", "sk-e2e-secret");
    await page.select(name);

    // Advanced: always-stream paths, an extra header and the reported-cost switch.
    await page.openConfigTab("advanced");
    await expect(page.saveButton("advanced")).toBeDisabled();
    await page.page.getByTestId("relay-streaming-paths").fill("/v1/stream/**");
    await page.page.getByTestId("relay-extra-header-name-0").fill("X-Tenant");
    await page.page.getByTestId("relay-extra-header-value-0").fill("acme");
    await page.page.getByTestId("relay-ignore-upstream-cost").click();
    await expect(page.page.getByTestId("relay-ignore-upstream-cost")).toHaveAttribute("data-state", "checked");
    await page.saveConfigTab("advanced");
    let relay = await getRelay(request, name);
    expect(relay.streaming?.paths).toEqual(["/v1/stream/**"]);
    expect(Object.keys(relay.extra_headers ?? {})).toEqual(["X-Tenant"]);
    expect(relay.ignore_upstream_cost).toBe(true);

    // Network: the timeout and TLS verification.
    await page.openConfigTab("network");
    await expect(page.saveButton("network")).toBeDisabled();
    await expect(page.configSheet).toContainText("Timeout (seconds)");
    await page.configSheet.getByPlaceholder("60").first().fill("30");
    await page.page.getByTestId("relay-insecure-skip-verify").click();
    await expect(page.page.getByTestId("relay-insecure-skip-verify")).toHaveAttribute("data-state", "checked");
    await page.saveConfigTab("network");
    relay = await getRelay(request, name);
    expect(relay.network?.timeout_seconds).toBe(30);
    expect(relay.network?.insecure_skip_verify).toBe(true);

    // Proxy: an HTTP proxy with its URL; the CA field accepts a PEM and is cleared again so the
    // save does not depend on a real certificate.
    await page.openConfigTab("proxy");
    await expect(page.saveButton("proxy")).toBeDisabled();
    await expect(page.page.getByTestId("relay-proxy-url")).toBeHidden();
    // An unsaved choice can be discarded: the select has no unset entry to pick instead.
    await expect(page.page.getByTestId("relay-discard-proxy")).toBeHidden();
    await page.page.getByTestId("relay-proxy-type").click();
    await page.page.getByRole("option", { name: "SOCKS5", exact: true }).click();
    await expect(page.page.getByTestId("relay-proxy-url")).toBeVisible();
    await page.page.getByTestId("relay-discard-proxy").click();
    await expect(page.page.getByTestId("relay-proxy-url")).toBeHidden();
    await expect(page.page.getByTestId("relay-proxy-type")).not.toContainText("SOCKS5");
    await expect(page.saveButton("proxy")).toBeDisabled();
    await page.page.getByTestId("relay-proxy-type").click();
    await page.page.getByRole("option", { name: "HTTP", exact: true }).click();
    await expect(page.page.getByTestId("relay-proxy-url")).toBeVisible();
    await page.page.getByTestId("relay-proxy-url").fill("http://proxy.example.com:8080");
    const caCert = page.page.getByTestId("relay-proxy-ca-cert-pem");
    await expect(caCert).toBeVisible();
    await caCert.fill("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----");
    await expect(caCert).toHaveValue(/BEGIN CERTIFICATE/);
    await caCert.fill("");
    await page.saveConfigTab("proxy");
    relay = await getRelay(request, name);
    expect(relay.proxy_config?.type).toBe("http");
    // The proxy URL can carry credentials, so it is read back redacted; it must still be set.
    expect(relay.proxy_config?.url?.value ?? "").not.toBe("");

    // The tabs keep their saved values on reopen.
    await page.closeSheets();
    await page.openConfigTab("proxy");
    await expect(page.page.getByTestId("relay-proxy-type")).toContainText("HTTP");
    await page.openConfigTab("advanced");
    await expect(page.page.getByTestId("relay-streaming-paths")).toHaveValue("/v1/stream/**");
    await expect(page.page.getByTestId("relay-extra-header-name-0")).toHaveValue("X-Tenant");
  });

  // ---------------------------------------------------------------------------------------------
  // Virtual key details: relay access
  // ---------------------------------------------------------------------------------------------

  test("virtual key details list the granted relays", async ({ virtualKeysPage, request }) => {
    const stamp = Date.now();
    const relayName = `e2e-pte-vk-grant-${stamp}`;
    created.push(relayName);
    const relayRes = await request.post(API, {
      data: { name: relayName, base_url: "https://api.example.com", auth: { type: "bearer" }, credential: { value: { value: "sk-e2e" } } },
    });
    expect(relayRes.status(), await relayRes.text()).toBe(201);

    const vkName = `e2e-pte-vk-granted-${stamp}`;
    const vkRes = await request.post(VK_API, {
      data: { name: vkName, is_active: true, relay_grants: [{ relay_name: relayName }] },
    });
    expect(vkRes.ok(), await vkRes.text()).toBeTruthy();
    createdVkIds.push((await vkRes.json()).virtual_key.id);

    await virtualKeysPage.goto();
    await virtualKeysPage.searchVirtualKeys(vkName);
    const row = virtualKeysPage.getVirtualKeyRow(vkName);
    await expect(row).toBeVisible({ timeout: 10000 });
    await row.getByText(vkName, { exact: true }).click();

    const access = virtualKeysPage.page.getByTestId("vk-details-relay-access");
    await expect(access).toBeVisible({ timeout: 10000 });
    await expect(access).toContainText("Relay access");
    await expect(virtualKeysPage.page.getByTestId(`vk-details-relay-grant-${relayName}`)).toBeVisible();
    await expect(virtualKeysPage.page.getByTestId(`vk-details-relay-grant-${relayName}`)).toHaveText(`${relayName} · All routes`);
    await expect(virtualKeysPage.page.getByTestId("vk-details-relay-none")).toHaveCount(0);
  });

  test("virtual key details show no relays, then the relay granted from the edit sheet", async ({
    virtualKeysPage,
    request,
  }) => {
    const stamp = Date.now();
    const relayName = `e2e-pte-vk-pick-${stamp}`;
    created.push(relayName);
    const relayRes = await request.post(API, {
      data: { name: relayName, base_url: "https://api.example.com", auth: { type: "bearer" }, credential: { value: { value: "sk-e2e" } } },
    });
    expect(relayRes.status(), await relayRes.text()).toBe(201);

    const vkName = `e2e-pte-vk-pick-${stamp}`;
    const vkRes = await request.post(VK_API, { data: { name: vkName, is_active: true } });
    expect(vkRes.ok(), await vkRes.text()).toBeTruthy();
    const vkId = (await vkRes.json()).virtual_key.id as string;
    createdVkIds.push(vkId);

    await virtualKeysPage.goto();
    await virtualKeysPage.searchVirtualKeys(vkName);
    const row = virtualKeysPage.getVirtualKeyRow(vkName);
    await expect(row).toBeVisible({ timeout: 10000 });
    await row.getByText(vkName, { exact: true }).click();
    await expect(virtualKeysPage.page.getByTestId("vk-details-relay-none")).toBeVisible({ timeout: 10000 });
    await expect(virtualKeysPage.page.getByTestId("vk-details-relay-none")).toHaveText("No relays granted");
    await virtualKeysPage.page.keyboard.press("Escape");
    await expect(virtualKeysPage.page.getByTestId("vk-details-relay-access")).toBeHidden();

    // Grant the relay from the edit sheet's picker and save. A key is grant rows only: there is
    // no allow-all switch, exactly as for its agent and MCP grants.
    await virtualKeysPage.viewVirtualKey(vkName);
    const editor = virtualKeysPage.page.getByTestId("vk-relays-editor");
    await expect(editor).toBeVisible();
    await expect(virtualKeysPage.page.getByTestId("vk-relays-allow-all")).toHaveCount(0);
    await editor.getByRole("combobox").click();
    await virtualKeysPage.page.getByPlaceholder("Search relays...").fill(relayName);
    await virtualKeysPage.page.getByRole("option", { name: relayName, exact: true }).click();
    await expect(virtualKeysPage.page.getByTestId(`vk-relays-grant-${relayName}`)).toBeVisible();
    await expect(virtualKeysPage.saveBtn).toBeEnabled();
    await virtualKeysPage.saveBtn.click();
    await virtualKeysPage.waitForSuccessToast();
    await expect(virtualKeysPage.sheet).toBeHidden({ timeout: 10000 });

    const saved = await request.get(`${VK_API}/${vkId}`);
    expect(saved.status(), await saved.text()).toBe(200);
    const grants = (await saved.json()).virtual_key.relay_grants as { relay_name: string }[];
    expect(grants.map((grant) => grant.relay_name)).toEqual([relayName]);

    await virtualKeysPage.searchVirtualKeys(vkName);
    await expect(virtualKeysPage.getVirtualKeyRow(vkName)).toBeVisible({ timeout: 10000 });
    await virtualKeysPage.getVirtualKeyRow(vkName).getByText(vkName, { exact: true }).click();
    await expect(virtualKeysPage.page.getByTestId(`vk-details-relay-grant-${relayName}`)).toBeVisible({ timeout: 10000 });
    await expect(virtualKeysPage.page.getByTestId(`vk-details-relay-grant-${relayName}`)).toHaveText(`${relayName} · All routes`);
    await expect(virtualKeysPage.page.getByTestId("vk-details-relay-none")).toHaveCount(0);
  });

  test("virtual key edit sheet narrows a relay grant to one route, then back to all routes", async ({ virtualKeysPage, request }) => {
    const stamp = Date.now();
    const relayName = `e2e-pte-vk-route-${stamp}`;
    created.push(relayName);
    const relayRes = await request.post(API, {
      data: {
        name: relayName,
        base_url: "https://api.example.com",
        auth: { type: "bearer" },
        credential: { value: { value: "sk-e2e" } },
        routes: [
          { method: "POST", path: "/search" },
          { method: "POST", path: "/extract" },
        ],
      },
    });
    expect(relayRes.status(), await relayRes.text()).toBe(201);
    const routes = (await getRelay(request, relayName)).routes as { id: string; path: string }[];
    const searchId = routes.find((route) => route.path === "/search")?.id;
    expect(searchId, JSON.stringify(routes)).toBeTruthy();

    const vkName = `e2e-pte-vk-route-${stamp}`;
    const vkRes = await request.post(VK_API, { data: { name: vkName, is_active: true, relay_configs: [{ relay_name: relayName, routes: ["*"] }] } });
    expect(vkRes.ok(), await vkRes.text()).toBeTruthy();
    const vkId = (await vkRes.json()).virtual_key.id as string;
    createdVkIds.push(vkId);
    const savedRoutes = async () => {
      const saved = await request.get(`${VK_API}/${vkId}`);
      expect(saved.status(), await saved.text()).toBe(200);
      const configs = (await saved.json()).virtual_key.relay_configs as { relay_name: string; routes: string[] }[];
      return configs.find((config) => config.relay_name === relayName)?.routes;
    };

    // Picking one route while "All routes" is on replaces it.
    await virtualKeysPage.goto();
    await virtualKeysPage.viewVirtualKey(vkName);
    const picker = virtualKeysPage.page.getByTestId(`vk-relays-grant-${relayName}-routes`);
    await expect(picker).toBeVisible({ timeout: 10000 });
    const trigger = picker.getByRole("button", { name: /^Multi-select/ });
    await trigger.click();
    await virtualKeysPage.page.getByRole("option", { name: "POST /search, not selected" }).click();
    await expect(virtualKeysPage.page.getByRole("option", { name: "All routes, not selected" })).toBeVisible();
    // The modal picker hides its trigger while open, so Escape closes it (the sheet stays open).
    await virtualKeysPage.page.keyboard.press("Escape");
    await expect(virtualKeysPage.page.getByRole("listbox")).toBeHidden();
    await virtualKeysPage.saveBtn.click();
    await virtualKeysPage.waitForSuccessToast();
    await expect(virtualKeysPage.sheet).toBeHidden({ timeout: 10000 });
    expect(await savedRoutes()).toEqual([searchId]);

    await virtualKeysPage.searchVirtualKeys(vkName);
    await virtualKeysPage.getVirtualKeyRow(vkName).getByText(vkName, { exact: true }).click();
    await expect(virtualKeysPage.page.getByTestId(`vk-details-relay-grant-${relayName}`)).toHaveText(`${relayName} · POST /search`, { timeout: 10000 });
    await virtualKeysPage.page.keyboard.press("Escape");
    await expect(virtualKeysPage.page.getByTestId("vk-details-relay-access")).toBeHidden();

    // Picking "All routes" again replaces the chosen route.
    await virtualKeysPage.viewVirtualKey(vkName);
    await expect(picker).toBeVisible({ timeout: 10000 });
    await trigger.click();
    await virtualKeysPage.page.getByRole("option", { name: "All routes, not selected" }).click();
    await expect(virtualKeysPage.page.getByRole("option", { name: "POST /search, not selected" })).toBeVisible();
    // The modal picker hides its trigger while open, so Escape closes it (the sheet stays open).
    await virtualKeysPage.page.keyboard.press("Escape");
    await expect(virtualKeysPage.page.getByRole("listbox")).toBeHidden();
    await virtualKeysPage.saveBtn.click();
    await virtualKeysPage.waitForSuccessToast();
    await expect(virtualKeysPage.sheet).toBeHidden({ timeout: 10000 });
    expect(await savedRoutes()).toEqual(["*"]);
  });

  test("scrolls to the routes toolbar when a long description outgrows the pane", async ({ relaysPage: page, request }) => {
    const name = `e2e-pte-longdesc-${Date.now()}`;
    created.push(name);
    const res = await request.post(API, {
      data: {
        name,
        description: "A relay with a very long description. ".repeat(300),
        base_url: "https://api.example.com",
        auth: { type: "bearer" },
        credential: { value: { value: "sk-e2e" } },
      },
    });
    expect(res.status(), await res.text()).toBe(201);

    await page.goto();
    await page.select(name);

    const addRoute = page.page.getByTestId("relay-routes-add");
    await expect(addRoute).not.toBeInViewport();
    // A real wheel, not scrollIntoView, which also moves a pane that clips its overflow.
    await page.page.getByTestId("relay-header").hover();
    await page.page.mouse.wheel(0, 20000);
    await expect(addRoute).toBeInViewport();
    await addRoute.click();
    await expect(page.page.getByTestId("relay-route-sheet")).toBeVisible();
  });
});
