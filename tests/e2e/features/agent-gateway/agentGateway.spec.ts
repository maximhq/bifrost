import { existsSync } from "fs";
import { resolve } from "path";
import { expect, test } from "../../core/fixtures/base.fixture";
import { AgentConnectionsPage, AgentGatewayPage } from "./pages/agentGateway.page";

// The agent list is mocked so the sheet can be checked without a reachable upstream agent.
const agent = {
  name: "caller-headers-agent",
  agent_card_url: "https://agent.example/.well-known/agent-card.json",
  enabled: true,
  allow_by_default: true,
  forward_accepted_credential: false,
  forward_accepted_credential_overrides_auth: false,
  allowed_caller_headers: ["x-tenant", "regex:^x-trace-.*$"],
  denied_caller_headers: ["x-trace-secret"],
  created_at: "2026-12-01T00:00:00Z",
  updated_at: "2026-12-01T00:00:00Z",
};

test.describe("Agent caller header lists", () => {
  let agentGatewayPage: AgentGatewayPage;
  let updates: unknown[];

  test.beforeEach(async ({ page }) => {
    updates = [];
    await page.route("**/api/agents", async (route) => {
      if (route.request().method() !== "GET") return route.continue();
      await route.fulfill({ json: { agents: [agent], count: 1 } });
    });
    await page.route(`**/api/agents/${agent.name}`, async (route) => {
      if (route.request().method() !== "PUT") return route.continue();
      const body = route.request().postDataJSON();
      updates.push(body);
      await route.fulfill({ json: { ...agent, ...body } });
    });
    agentGatewayPage = new AgentGatewayPage(page);
    await agentGatewayPage.goto();
  });

  test("a new agent forwards every caller header by default", async () => {
    await agentGatewayPage.createButton.click();
    await agentGatewayPage.callerHeadersToggle.click();
    await expect(agentGatewayPage.allowedCallerHeadersInput).toHaveValue("*");
    await expect(agentGatewayPage.deniedCallerHeadersInput).toHaveValue("");
    await expect(agentGatewayPage.callerHeadersCookieWarning).toBeHidden();
  });

  test("editing shows the stored lists and saves an emptied allowlist as []", async () => {
    await agentGatewayPage.editAgent(agent.name);
    await expect(agentGatewayPage.allowedCallerHeadersInput).toHaveValue("x-tenant, regex:^x-trace-.*$");
    await expect(agentGatewayPage.deniedCallerHeadersInput).toHaveValue("x-trace-secret");

    await agentGatewayPage.allowedCallerHeadersInput.fill("x-tenant, Cookie");
    await expect(agentGatewayPage.callerHeadersCookieWarning).toBeVisible();
    await agentGatewayPage.allowedCallerHeadersInput.fill("");
    await agentGatewayPage.deniedCallerHeadersInput.fill("authorization, x-user-id");
    await agentGatewayPage.saveButton.click();

    await expect.poll(() => updates.length).toBe(1);
    expect(updates[0]).toMatchObject({ allowed_caller_headers: [], denied_caller_headers: ["authorization", "x-user-id"] });
  });

  test("saving without touching the lists leaves them as stored", async () => {
    await agentGatewayPage.editAgent(agent.name);
    await agentGatewayPage.saveButton.click();

    await expect.poll(() => updates.length).toBe(1);
    expect(updates[0]).not.toHaveProperty("allowed_caller_headers");
    expect(updates[0]).not.toHaveProperty("denied_caller_headers");
  });
});

// The build the server under test runs: the runner sets E2E_TARGET_BUILD to the build it booted, and a
// run against another server sets it by hand; unset, the server is taken to be built from this checkout,
// which builds enterprise when the enterprise UI is linked in.
const targetIsEnterprise = process.env.E2E_TARGET_BUILD
  ? process.env.E2E_TARGET_BUILD === "enterprise"
  : existsSync(resolve(__dirname, "../../../../ui/app/enterprise"));

test.describe("Agent identity-provider client ID", () => {
  const linked = { ...agent, name: "linked-agent", idp_client_id: "0oa-linked-client" };
  const unlinked = { ...agent, name: "unlinked-agent" };
  let updates: unknown[];
  let conflict: boolean;

  test.beforeEach(async ({ page }) => {
    updates = [];
    conflict = false;
    await page.route("**/api/agents", async (route) => {
      if (route.request().method() !== "GET") return route.continue();
      await route.fulfill({ json: { agents: [linked, unlinked], count: 2 } });
    });
    await page.route(/\/api\/agents\/(linked|unlinked)-agent$/, async (route) => {
      if (route.request().method() !== "PUT") return route.continue();
      const body = route.request().postDataJSON();
      updates.push(body);
      if (conflict) {
        await route.fulfill({
          status: 409,
          json: { is_bifrost_error: true, status_code: 409, error: { message: 'client ID "0oa-taken" is already linked to agent "other-agent"' } },
        });
        return;
      }
      await route.fulfill({ json: { ...linked, ...body } });
    });
    await new AgentGatewayPage(page).goto();
  });

  test("shows the stored client ID and saves a cleared one as an empty string", async ({ page }) => {
    const agentGatewayPage = new AgentGatewayPage(page);
    await agentGatewayPage.editAgent(linked.name);
    await expect(agentGatewayPage.idpClientIdInput).toHaveValue("0oa-linked-client");

    await agentGatewayPage.idpClientIdInput.fill("");
    await agentGatewayPage.saveButton.click();

    await expect.poll(() => updates.length).toBe(1);
    expect(updates[0]).toMatchObject({ idp_client_id: "" });
  });

  test("shows a client ID another agent links beside the field, not as a toast", async ({ page }) => {
    const agentGatewayPage = new AgentGatewayPage(page);
    conflict = true;
    await agentGatewayPage.editAgent(linked.name);
    await agentGatewayPage.idpClientIdInput.fill("0oa-taken");
    await agentGatewayPage.saveButton.click();

    await expect.poll(() => updates.length).toBe(1);
    await expect(agentGatewayPage.idpClientIdError).toHaveText('Client ID "0oa-taken" is already linked to agent "other-agent"');
    await expect(page.getByText("Unable to save agent", { exact: true })).toHaveCount(0);
  });

  test("leaves the client ID out of the update when the field is hidden", async ({ page }) => {
    test.skip(targetIsEnterprise, "enterprise builds with an identity provider show the field");
    const agentGatewayPage = new AgentGatewayPage(page);
    await agentGatewayPage.editAgent(unlinked.name);
    await expect(agentGatewayPage.idpClientIdInput).toHaveCount(0);
    await agentGatewayPage.saveButton.click();

    await expect.poll(() => updates.length).toBe(1);
    expect(updates[0]).not.toHaveProperty("idp_client_id");
  });
});

test.describe("Agent runtime token exchange", () => {
  test("is not offered in an OSS build", async ({ page }) => {
    test.skip(targetIsEnterprise, "token exchange is offered by enterprise builds");
    const agentGatewayPage = new AgentGatewayPage(page);
    await agentGatewayPage.goto();
    await agentGatewayPage.createButton.click();
    await agentGatewayPage.manualAuthSwitch.click();
    await agentGatewayPage.runtimeAuthTypeSelect.click();

    await expect(agentGatewayPage.runtimeAuthTypeOption("oauth")).toBeVisible();
    await expect(agentGatewayPage.runtimeAuthTypeOption("token_exchange")).toHaveCount(0);
  });
});

test.describe("Agent runtime per-user OAuth", () => {
  test("registers an agent whose callers each sign in", async ({ page }) => {
    const created: unknown[] = [];
    await page.route("**/api/agents", async (route) => {
      if (route.request().method() !== "POST") return route.continue();
      const body = route.request().postDataJSON();
      created.push(body);
      await route.fulfill({ json: { ...agent, ...body } });
    });
    const agentGatewayPage = new AgentGatewayPage(page);
    await agentGatewayPage.goto();
    await agentGatewayPage.createButton.click();
    await page.getByTestId("agent-name-input").fill("per-user-agent");
    await page.getByTestId("agent-card-url-input").fill("https://agent.example/.well-known/agent-card.json");
    await agentGatewayPage.manualAuthSwitch.click();
    await agentGatewayPage.runtimeAuthTypeSelect.click();
    await agentGatewayPage.runtimeAuthTypeOption("per_user_oauth").click();

    await expect(
      page.getByTestId("agent-runtime-per-user-oauth-registration").or(page.getByTestId("agent-runtime-per-user-oauth-no-external-url")),
    ).toBeVisible();
    await page.getByTestId("agent-runtime-per-user-oauth-metadata-url-input").fill("ftp://as.example/metadata");
    await agentGatewayPage.saveButton.click();
    await expect(page.getByText("Must be a valid HTTP or HTTPS URL")).toBeVisible();
    expect(created).toHaveLength(0);

    await page.getByTestId("agent-runtime-per-user-oauth-metadata-url-input").fill("https://as.example/.well-known/oauth-authorization-server");
    await page.getByTestId("agent-runtime-per-user-oauth-scopes-input").fill("tasks.read, tasks.write");
    await agentGatewayPage.saveButton.click();

    await expect.poll(() => created.length).toBe(1);
    expect(created[0]).toMatchObject({
      name: "per-user-agent",
      forward_accepted_credential_overrides_auth: false,
      runtime_auth: {
        type: "per_user_oauth",
        per_user_oauth: {
          authorization_server_metadata_url: "https://as.example/.well-known/oauth-authorization-server",
          scopes: ["tasks.read", "tasks.write"],
        },
      },
    });
  });
});

test.describe("Agent per-user OAuth re-register", () => {
  test("re-registers a stored agent's OAuth client from the edit sheet", async ({ page }) => {
    const stored = {
      ...agent,
      name: "per-user-stored",
      runtime_auth: {
        type: "per_user_oauth",
        per_user_oauth: { authorization_server_metadata_url: "https://as.example/.well-known/oauth-authorization-server", scopes: ["tasks.read"] },
      },
    };
    const reregistered: string[] = [];
    await page.route("**/api/agents", async (route) => {
      if (route.request().method() !== "GET") return route.continue();
      await route.fulfill({ json: { agents: [stored], count: 1 } });
    });
    await page.route("**/api/agents/*/oauth/reregister", async (route) => {
      reregistered.push(route.request().url());
      await route.fulfill({ status: 204 });
    });
    const agentGatewayPage = new AgentGatewayPage(page);
    await agentGatewayPage.goto();
    await agentGatewayPage.editAgent(stored.name);

    const reregister = page.getByTestId("agent-runtime-per-user-oauth-reregister");
    await expect(reregister).toBeEnabled();
    await reregister.click();
    await page.getByTestId("agent-runtime-per-user-oauth-reregister-confirm").click();
    await expect.poll(() => reregistered.length).toBe(1);
    expect(reregistered[0]).toContain("/api/agents/per-user-stored/oauth/reregister");
  });
});

test.describe("Agent connections", () => {
  test("opens from the navigation and shows the empty state", async ({ page, sidebarPage }) => {
    // An empty list, whatever connections the server under test holds.
    await page.route("**/api/agents/connections?*", (route) =>
      route.fulfill({ json: { connections: [], total: 0, limit: 25, offset: 0 } }),
    );
    const connectionsPage = new AgentConnectionsPage(page);
    await new AgentGatewayPage(page).goto();
    await sidebarPage.openSubItem("agents", "agent-connections");

    await expect(page).toHaveURL(/\/workspace\/agent-gateway\/connections/);
    await expect(connectionsPage.table).toBeVisible();
    await expect(connectionsPage.emptyState).toBeVisible();
  });

  test("shows a finished sign-in and drops ?completed from the URL", async ({ page }) => {
    const connectionsPage = new AgentConnectionsPage(page);
    await connectionsPage.goto("?completed=1");

    await expect(connectionsPage.completedAlert).toBeVisible();
    await expect(connectionsPage.errorAlert).toHaveCount(0);
    await expect(page).not.toHaveURL(/completed=/);
  });

  test("shows a failed sign-in's message and drops ?error from the URL", async ({ page }) => {
    const connectionsPage = new AgentConnectionsPage(page);
    await connectionsPage.goto(`?error=${encodeURIComponent("The authorization server denied access")}`);

    await expect(connectionsPage.errorAlert).toBeVisible();
    await expect(connectionsPage.errorAlert).toContainText("The authorization server denied access");
    await expect(connectionsPage.completedAlert).toHaveCount(0);
    await expect(page).not.toHaveURL(/error=/);
  });
});
