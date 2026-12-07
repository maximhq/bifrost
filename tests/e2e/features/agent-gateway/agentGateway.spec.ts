import { existsSync } from "fs";
import { resolve } from "path";
import { expect, test } from "../../core/fixtures/base.fixture";
import { AgentGatewayPage } from "./pages/agentGateway.page";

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
