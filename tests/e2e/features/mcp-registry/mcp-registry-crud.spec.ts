import { expect, test } from "../../core/fixtures/base.fixture";
import {
  createCodeModeClientData,
  createHTTPClientData,
  createSSEClientData,
  createSTDIOClientData,
} from "./mcp-registry.data";
import { expectListLoadError } from "../../core/utils/test-helpers";
import { coreConfigApi } from "../../core/actions/api";
import type { MCPRegistryPage } from "./pages/mcp-registry.page";

const hasSSEHeaders = Boolean(process.env.MCP_SSE_HEADERS);

// Track created clients for cleanup
const createdClients: string[] = [];

test.describe("MCP Registry", () => {
  // MCP client creation can be slow (backend connects to MCP server); give tests room to complete
  test.setTimeout(120000);

  test.beforeEach(async ({ mcpRegistryPage }) => {
    await mcpRegistryPage.goto();
  });

  test.afterEach(async ({ mcpRegistryPage }) => {
    const toClean = [...createdClients];
    createdClients.length = 0;
    if (toClean.length > 0) {
      await mcpRegistryPage.cleanupMCPClients(toClean);
    }
  });

  test.describe("MCP Client Display", () => {
    test("should display MCP clients table", async ({ mcpRegistryPage }) => {
      await expect(mcpRegistryPage.table).toBeVisible();
    });

    test("should display create button", async ({ mcpRegistryPage }) => {
      await expect(mcpRegistryPage.createBtn).toBeVisible();
    });

    test("should show empty state or client list", async ({
      mcpRegistryPage,
    }) => {
      const count = await mcpRegistryPage.getClientCount();
      const isEmptyStateVisible = await mcpRegistryPage.isEmptyStateVisible();

      if (count === 0) {
        expect(isEmptyStateVisible).toBe(true);
      } else {
        expect(count).toBeGreaterThan(0);
        expect(isEmptyStateVisible).toBe(false);
      }
    });

    test("should show the load error instead of the empty state when clients fail to load", async ({ page }) => {
      await expectListLoadError(page, "/api/mcp/clients", "mcp-servers-load-error", "mcp-registry-button-read-more");
    });
  });

  test.describe("MCP Client Creation", () => {
    test("should open client creation sheet", async ({ mcpRegistryPage }) => {
      await mcpRegistryPage.createBtn.click();
      await expect(mcpRegistryPage.sheet).toBeVisible();
      await expect(mcpRegistryPage.nameInput).toBeVisible();

      // Cancel to clean up
      await mcpRegistryPage.cancelCreation();
    });

    test("should create basic HTTP client", async ({ mcpRegistryPage }) => {
      const clientData = createHTTPClientData();

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true); // Client creation must succeed

      createdClients.push(clientData.name);
      const exists = await mcpRegistryPage.clientExists(clientData.name);
      expect(exists).toBe(true);

      // Verify connection type displayed correctly
      const connectionType = await mcpRegistryPage.getClientConnectionType(
        clientData.name,
      );
      expect(connectionType).toBe("HTTP");
    });

    test("should save a client from the dashboard with only the session cookie, as a same-origin request", async ({
      mcpRegistryPage,
      page,
      baseURL,
    }) => {
      // The cookie is only there when dashboard auth is on. Read that state from the server rather
      // than assume it, and fail loudly when auth is on but this worker holds no session: the case
      // would otherwise pass without ever sending the cookie it is meant to check.
      const authState = await page.request.get("/api/session/is-auth-enabled");
      expect(authState.status(), await authState.text()).toBe(200);
      const { is_auth_enabled: authEnabled, has_valid_token: hasSession } = await authState.json();
      if (authEnabled) {
        expect(
          hasSession,
          "dashboard auth is on but this worker has no session; check BIFROST_ADMIN_USERNAME and BIFROST_ADMIN_PASSWORD",
        ).toBe(true);
      }

      const clientData = createHTTPClientData();
      const createRequest = page.waitForRequest(
        (request) => request.method() === "POST" && new URL(request.url()).pathname.endsWith("/api/mcp/client"),
        { timeout: 60000 },
      );

      const created = await mcpRegistryPage.createClient(clientData);
      createdClients.push(clientData.name);
      expect(created).toBe(true);

      // The browser's own headers on the save: the session cookie is the only credential and the
      // request carries the dashboard's own Origin, so a browser-origin check on cookie sessions must
      // let it through. Chromium adds Sec-Fetch-Site at the network layer, where Playwright's request
      // headers do not show it; the 200 below is what proves the gateway accepted the browser's headers.
      const sent = await createRequest;
      const headers = await sent.allHeaders();
      expect(headers["authorization"]).toBeUndefined();
      if (authEnabled) {
        expect(headers["cookie"] ?? "").toMatch(/(?:^|;\s*)token=[^;]+/);
      }
      expect(headers["origin"]).toBe(new URL(baseURL!).origin);
      const response = await sent.response();
      expect(response?.status()).toBe(200);

      expect(await mcpRegistryPage.clientExists(clientData.name)).toBe(true);
    });

    test("should open a client's view sheet from its name with the keyboard", async ({
      mcpRegistryPage,
    }) => {
      const clientData = createHTTPClientData();
      expect(await mcpRegistryPage.createClient(clientData)).toBe(true);
      createdClients.push(clientData.name);

      // The row and its name open the view, so the actions menu no longer repeats it.
      expect(await mcpRegistryPage.getClientActionLabels(clientData.name)).not.toContain("View details");
      await mcpRegistryPage.viewClientDetailsFromKeyboard(clientData.name);
      const title = mcpRegistryPage.viewSheet.getByTestId("mcpclient-view-title");
      await expect(title).toContainText(clientData.name);
      // Focus moves into the sheet, to its title, so a screen reader announces it and Tab goes on from there.
      await expect(title).toBeFocused();
      await mcpRegistryPage.page.keyboard.press("Tab");
      await expect(title).not.toBeFocused();
      await expect(mcpRegistryPage.viewSheet.locator(":focus")).toHaveCount(1);
      // Closing it hands focus back to the name that opened it.
      await mcpRegistryPage.page.keyboard.press("Escape");
      await expect(mcpRegistryPage.viewSheet).toBeHidden();
      await expect(mcpRegistryPage.getClientRow(clientData.name).getByRole("button", { name: clientData.name, exact: true })).toBeFocused();
    });

    test("should hold the Access figure until the Virtual MCPs load, and say when they fail", async ({
      mcpRegistryPage,
    }) => {
      const clientData = createHTTPClientData();
      expect(await mcpRegistryPage.createClient(clientData)).toBe(true);
      createdClients.push(clientData.name);

      // A Virtual MCP can grant access, so until they are known the figure draws no conclusion.
      const virtualMcpsRoute = "**/api/mcp/virtual-mcps**";
      let release = () => {};
      const held = new Promise<void>((resolve) => {
        release = resolve;
      });
      await mcpRegistryPage.page.route(virtualMcpsRoute, async (route) => {
        await held;
        await route.fulfill({ status: 500, contentType: "application/json", body: '{"error":{"message":"virtual MCPs unavailable"}}' });
      });
      await mcpRegistryPage.viewClientDetails(clientData.name);
      const stat = mcpRegistryPage.viewSheet.getByTestId("mcpclient-view-stat-access");
      await expect(stat).toContainText("Loading virtual MCPs…");
      release();
      await expect(stat).toContainText("Couldn't load virtual MCPs.");
      await mcpRegistryPage.page.unroute(virtualMcpsRoute);
    });

    test("should ask the server which Virtual MCPs bundle a client and say when it lists only some", async ({ mcpRegistryPage }) => {
      const clientData = createHTTPClientData();
      expect(await mcpRegistryPage.createClient(clientData)).toBe(true);
      createdClients.push(clientData.name);

      // Past the 100-row page cap only the first page is listed, while the count stays exact.
      const virtualMcpsRoute = "**/api/mcp/virtual-mcps**";
      const lookups: URL[] = [];
      await mcpRegistryPage.page.route(virtualMcpsRoute, async (route) => {
        const url = new URL(route.request().url());
        lookups.push(url);
        const clientId = url.searchParams.get("mcp_client_id") ?? "";
        await route.fulfill({
          json: {
            virtual_mcps: [
              { id: 1, name: "Bundles it", endpoint_slug: "bundles-it", enabled: true, tools: [{ mcp_client_id: clientId, tool_names: ["*"] }], virtual_key_ids: [] },
            ],
            count: 1,
            total_count: 120,
            limit: 100,
            offset: 0,
          },
        });
      });
      await mcpRegistryPage.viewClientDetails(clientData.name);
      await expect(mcpRegistryPage.viewSheet.getByTestId("mcpclient-view-stat-access")).toContainText("120");
      expect(lookups.some((url) => url.searchParams.get("mcp_client_id"))).toBe(true);

      await mcpRegistryPage.viewSheet.getByTestId("mcpclient-view-tab-access").click();
      await expect(mcpRegistryPage.viewSheet.getByTestId("mcp-client-virtual-mcps-truncated")).toContainText("120");
      await mcpRegistryPage.page.unroute(virtualMcpsRoute);
    });

    test("should filter Virtual MCPs by exact client id on the real store", async ({ mcpRegistryPage, request }) => {
      const clientData = createHTTPClientData();
      expect(await mcpRegistryPage.createClient(clientData)).toBe(true);
      createdClients.push(clientData.name);
      const clients = await request.get(`/api/mcp/clients?search=${encodeURIComponent(clientData.name)}`);
      expect(clients.status(), await clients.text()).toBe(200);
      const clientId: string = (await clients.json()).clients[0].config.client_id;

      const created = await request.post("/api/mcp/virtual-mcps", {
        data: { name: `e2e_vmcp_filter_${Date.now()}`, tools: [{ mcp_client_id: clientId, tool_names: ["*"] }] },
      });
      expect(created.status(), await created.text()).toBe(201);
      const vmcpId: number = (await created.json()).virtual_mcp.id;
      try {
        const totalFor = async (id: string) => {
          const res = await request.get(`/api/mcp/virtual-mcps?mcp_client_id=${encodeURIComponent(id)}`);
          expect(res.status(), await res.text()).toBe(200);
          return (await res.json()).total_count;
        };
        expect(await totalFor(clientId)).toBe(1);
        expect(await totalFor(clientId.toUpperCase())).toBe(0);
        expect(await totalFor(clientId.slice(0, -1))).toBe(0);
      } finally {
        await request.delete(`/api/mcp/virtual-mcps/${vmcpId}`);
      }
    });

    test("should keep each stat's full text on hover when a narrow cell truncates it", async ({ mcpRegistryPage }) => {
      const clientData = createHTTPClientData();
      expect(await mcpRegistryPage.createClient(clientData)).toBe(true);
      createdClients.push(clientData.name);

      await mcpRegistryPage.viewClientDetails(clientData.name);
      // The Access figure settles once the Virtual MCPs are known; read it after that.
      await expect(mcpRegistryPage.viewSheet.getByTestId("mcpclient-view-stat-access")).not.toContainText("Loading virtual MCPs…");
      // The stat lines truncate to one line, so a long figure (several counts joined) is clipped in a
      // narrow cell; the title carries the whole text.
      for (const key of ["tools", "access"]) {
        for (const line of ["value", "sub"]) {
          const el = mcpRegistryPage.viewSheet.getByTestId(`mcpclient-view-stat-${key}-${line}`);
          await expect(el).toHaveAttribute("title", (await el.textContent()) ?? "");
        }
      }
    });

    test("should create SSE client", async ({ mcpRegistryPage }) => {
      test.skip(
        !hasSSEHeaders,
        "Requires MCP_SSE_HEADERS for authenticated SSE MCP endpoint",
      );
      const clientData = createSSEClientData({
        name: `sse_test_${Date.now()}`,
      });

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true); // Client creation must succeed

      createdClients.push(clientData.name);
      const exists = await mcpRegistryPage.clientExists(clientData.name);
      expect(exists).toBe(true);

      // Verify connection type displayed correctly
      const connectionType = await mcpRegistryPage.getClientConnectionType(
        clientData.name,
      );
      expect(connectionType).toBe("SSE");
    });

    test("should create STDIO client with command", async ({
      mcpRegistryPage,
    }) => {
      const clientData = createSTDIOClientData();

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true); // Client creation must succeed

      createdClients.push(clientData.name);
      const exists = await mcpRegistryPage.clientExists(clientData.name);
      expect(exists).toBe(true);
    });

    test("should create client with code mode enabled", async ({
      mcpRegistryPage,
    }) => {
      const clientData = createCodeModeClientData({
        name: `codemode_test_${Date.now()}`,
      });

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true); // Client creation must succeed

      createdClients.push(clientData.name);
      const exists = await mcpRegistryPage.clientExists(clientData.name);
      expect(exists).toBe(true);
    });

    test("should cancel client creation", async ({ mcpRegistryPage }) => {
      await mcpRegistryPage.createBtn.click();
      await expect(mcpRegistryPage.sheet).toBeVisible();

      const testName = `cancelled_client_${Date.now()}`;
      await mcpRegistryPage.nameInput.fill(testName);

      await mcpRegistryPage.cancelCreation();

      // Sheet should be closed
      await expect(mcpRegistryPage.sheet).not.toBeVisible();

      // Client should not exist
      const exists = await mcpRegistryPage.clientExists(testName);
      expect(exists).toBe(false);
    });
  });

  test.describe("Slug Code Mode", () => {
    test("should store a code mode override for the slug endpoint and clear it back to inherit", async ({
      mcpRegistryPage,
      request,
    }) => {
      const clientData = createCodeModeClientData({
        name: `server_type_on_slug_${Date.now()}`,
        serverTypeOnSlug: "disabled",
      });
      const stored = () => mcpRegistryPage.storedServerTypeOnSlug(request, clientData.name);
      const summary = mcpRegistryPage.viewSheet.getByTestId("mcpclient-view-summary");

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true);
      createdClients.push(clientData.name);
      expect(await stored()).toBe("disabled");
      const slug = await mcpRegistryPage.storedEndpointSlug(request, clientData.name);
      const directBadge = summary.getByText(`Direct tools on /mcp/${slug}`, { exact: true });
      const codeModeBadge = summary.getByText(`Code mode on /mcp/${slug}`, { exact: true });

      await mcpRegistryPage.viewClientDetails(clientData.name);
      await expect(directBadge).toBeVisible();
      await expect(codeModeBadge).toHaveCount(0);
      await mcpRegistryPage.closeDetailSheet();

      await mcpRegistryPage.openClientEditor(clientData.name);
      await expect(mcpRegistryPage.detailSheet.getByTestId("mcp-client-server-type-on-slug-select")).toContainText("Direct tools");
      // The Code Mode switch keeps its label in the edit sheet.
      await expect(mcpRegistryPage.detailSheet.getByRole("switch", { name: "Code Mode Server" })).toBeChecked();
      await mcpRegistryPage.closeDetailSheet();

      await mcpRegistryPage.editClient(clientData.name, { serverTypeOnSlug: "enabled" });
      expect(await stored()).toBe("enabled");
      await mcpRegistryPage.viewClientDetails(clientData.name);
      await expect(codeModeBadge).toBeVisible();
      await expect(directBadge).toHaveCount(0);
      await mcpRegistryPage.closeDetailSheet();

      await mcpRegistryPage.editClient(clientData.name, { serverTypeOnSlug: "inherit" });
      expect(await stored()).toBe("inherit");
      await mcpRegistryPage.viewClientDetails(clientData.name);
      await expect(summary).toBeVisible();
      await expect(codeModeBadge).toHaveCount(0);
      await expect(directBadge).toHaveCount(0);
      await mcpRegistryPage.closeDetailSheet();
    });

    test("should default a new client to inherit", async ({ mcpRegistryPage }) => {
      await mcpRegistryPage.createBtn.click();
      await expect(mcpRegistryPage.sheet).toBeVisible();
      await expect(mcpRegistryPage.sheet.getByTestId("mcp-client-server-type-on-slug-select")).toContainText("Inherit (Disabled)");
      // The override's help opens from the keyboard.
      const help = mcpRegistryPage.sheet.getByTestId("mcp-client-server-type-on-slug-help");
      await expect(help).toHaveAccessibleName(/^About Code Mode behaviour on /);
      await help.focus();
      await expect(mcpRegistryPage.page.getByRole("tooltip")).toContainText("Overrides Code Mode only when this server is used through its own endpoint.");
      await mcpRegistryPage.closeSheet();
    });
  });

  test.describe("Description", () => {
    test("should create a client with a description, change it, and clear it", async ({ mcpRegistryPage, request }) => {
      const clientData = createHTTPClientData({
        name: `described_${Date.now()}`,
        description: "  Dashboards, alerts and Loki queries  ",
      });
      const stored = () => mcpRegistryPage.storedDescription(request, clientData.name);

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true);
      createdClients.push(clientData.name);
      expect(await stored()).toBe("Dashboards, alerts and Loki queries");

      await mcpRegistryPage.editClient(clientData.name, { description: "Incident timelines" });
      expect(await stored()).toBe("Incident timelines");

      await mcpRegistryPage.editClient(clientData.name, { description: "" });
      expect(await stored()).toBe("");
    });

    test("should refuse a description over 200 characters in the create form", async ({ mcpRegistryPage }) => {
      await mcpRegistryPage.createBtn.click();
      await expect(mcpRegistryPage.sheet).toBeVisible();
      await mcpRegistryPage.fillClientForm(createHTTPClientData({ name: `too_long_${Date.now()}`, description: "é".repeat(201) }));
      await mcpRegistryPage.saveBtn.first().click();
      await expect(mcpRegistryPage.sheet.getByText("200 characters")).toBeVisible();
      await mcpRegistryPage.closeSheet();
    });
  });

  test.describe("Max Protocol Version", () => {
    test("should create a client with a max protocol version and switch it to the global setting", async ({
      mcpRegistryPage,
      request,
    }) => {
      const clientData = createHTTPClientData({
        name: `capped_${Date.now()}`,
        maxProtocolVersion: "2025-06-18",
      });
      const stored = () => mcpRegistryPage.storedMaxProtocolVersion(request, clientData.name);

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true);
      createdClients.push(clientData.name);
      expect(await stored()).toBe("2025-06-18");

      await mcpRegistryPage.editClient(clientData.name, { maxProtocolVersion: "global" });
      expect(await stored()).toBe("");
    });

    test("should default a new client to the global setting", async ({ mcpRegistryPage }) => {
      await mcpRegistryPage.createBtn.click();
      await expect(mcpRegistryPage.sheet).toBeVisible();
      await expect(mcpRegistryPage.sheet.getByTestId("mcp-client-max-protocol-version-select")).toContainText("Use global setting");
      // The form label must target the select, not the wrapper.
      await expect(mcpRegistryPage.sheet.getByLabel("Max Protocol Version", { exact: true })).toHaveAttribute(
        "data-testid",
        "mcp-client-max-protocol-version-select",
      );
      await mcpRegistryPage.closeSheet();
    });

    test.describe("following the global setting", () => {
      // Rewrites the shared global cap, so these must not interleave with each other.
      test.describe.configure({ mode: "serial" });
      let originalGlobal: string;

      test.beforeEach(async ({ request, mcpRegistryPage }) => {
        originalGlobal =
          ((await coreConfigApi.get(request)).client_config.mcp_max_protocol_version as string | undefined) || "auto";
        await coreConfigApi.updateClientConfig(request, { mcp_max_protocol_version: "2025-11-25" });
        // The outer beforeEach loaded the page with the previous global.
        await mcpRegistryPage.goto();
      });

      test.afterEach(async ({ request }) => {
        await coreConfigApi.updateClientConfig(request, { mcp_max_protocol_version: originalGlobal });
      });

      test("should create a client that follows the global setting when none is picked", async ({
        mcpRegistryPage,
        request,
      }) => {
        const clientData = createHTTPClientData({ name: `follows_global_${Date.now()}` });

        const created = await mcpRegistryPage.createClient(clientData);
        expect(created).toBe(true);
        createdClients.push(clientData.name);

        expect(
          await mcpRegistryPage.storedMaxProtocolVersion(request, clientData.name),
          "a new client has no cap of its own",
        ).toBe("");

        // The view states the global value it falls back to; the edit form offers the same.
        await mcpRegistryPage.viewClientDetails(clientData.name);
        await expect(mcpRegistryPage.viewSheet.getByTestId("mcpclient-view-row-max_protocol_version")).toHaveText(
          "2025-11-25 · global default",
        );
        await mcpRegistryPage.closeDetailSheet();

        await mcpRegistryPage.openClientEditor(clientData.name);
        await expect(mcpRegistryPage.editSheet.getByTestId("mcp-client-max-protocol-version-select")).toContainText(
          "Use global setting (2025-11-25)",
        );
        await mcpRegistryPage.closeDetailSheet();
      });
    });
  });

  test.describe("MCP Server Connection Validation", () => {
    test("should connect to HTTP server and list tools", async ({
      mcpRegistryPage,
    }) => {
      const clientData = createHTTPClientData({
        name: `http_validation_${Date.now()}`,
      });

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true);
      createdClients.push(clientData.name);

      // Wait for the connection check to settle; health checks run every 10s
      await expect
        .poll(() => mcpRegistryPage.getClientStatus(clientData.name), {
          timeout: 30_000,
        })
        .toBe("healthy");

      // Verify tools are loaded (http-no-ping-server has: echo, add, greet)
      await mcpRegistryPage.viewClientDetails(clientData.name);
      const toolsCount = await mcpRegistryPage.getToolsCount();
      expect(toolsCount).toBeGreaterThanOrEqual(3);

      await mcpRegistryPage.closeDetailSheet();
    });

    test("should show a tool's title and output schema", async ({ mcpRegistryPage }) => {
      const clientData = createHTTPClientData({ name: `tool_metadata_${Date.now()}` });
      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true);
      createdClients.push(clientData.name);

      await expect
        .poll(() => mcpRegistryPage.getClientStatus(clientData.name), { timeout: 30_000 })
        .toBe("healthy");

      // http-no-ping-server's chart tool is titled "Chart" and declares an output schema.
      await mcpRegistryPage.viewClientDetails(clientData.name);
      const sheet = mcpRegistryPage.viewSheet;
      await sheet.getByTestId("mcpclient-view-tab-tools").click();
      await expect(sheet.getByTestId("mcp-tool-title-chart")).toHaveText("Chart");
      await expect(sheet.getByTestId("mcpclient-view-tool-chart")).toContainText("Read-only");
      await expect(sheet.getByTestId("mcp-tool-output-schema-chart")).toHaveCount(0);
      await sheet.getByTestId("mcp-tool-expand-chart").click();
      await expect(sheet.getByTestId("mcp-tool-output-schema-chart")).toContainText("points: integer");
      await mcpRegistryPage.closeDetailSheet();
    });

    test("should connect to SSE server and list tools", async ({
      mcpRegistryPage,
    }) => {
      test.skip(
        !hasSSEHeaders,
        "Requires MCP_SSE_HEADERS for authenticated SSE MCP endpoint",
      );
      const clientData = createSSEClientData({
        name: `sse_validation_${Date.now()}`,
      });

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true);
      createdClients.push(clientData.name);

      // Verify tools are loaded
      await mcpRegistryPage.viewClientDetails(clientData.name);
      const toolsCount = await mcpRegistryPage.getToolsCount();
      expect(toolsCount).toBeGreaterThanOrEqual(3);

      await mcpRegistryPage.closeDetailSheet();
    });

    test("should connect to STDIO server and list tools", async ({
      mcpRegistryPage,
    }) => {
      const clientData = createSTDIOClientData({
        name: `stdio_validation_${Date.now()}`,
      });

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true);
      createdClients.push(clientData.name);

      // Verify tools from test-tools-server (echo, calculator, get_weather, delay, throw_error)
      await mcpRegistryPage.viewClientDetails(clientData.name);
      const toolsCount = await mcpRegistryPage.getToolsCount();
      expect(toolsCount).toBeGreaterThanOrEqual(5);

      await mcpRegistryPage.closeDetailSheet();
    });
  });

  // http-no-ping-server lists one prompt (review) and one resource (file:///fixture/handbook.md).
  test.describe("MCP Client Prompts and Resources", () => {
    // These tests open MCP logs, whose table has no room for a clickable row at 720px.
    test.use({ viewport: { width: 1440, height: 900 } });
    const PROMPT = "review";
    const RESOURCE = "file:///fixture/handbook.md";

    async function createServedClient(mcpRegistryPage: MCPRegistryPage, prefix: string): Promise<string> {
      const clientData = createHTTPClientData({ name: `${prefix}_${Date.now()}` });
      expect(await mcpRegistryPage.createClient(clientData)).toBe(true);
      createdClients.push(clientData.name);
      await expect
        .poll(() => mcpRegistryPage.getClientStatus(clientData.name), { timeout: 30_000 })
        .toBe("healthy");
      return clientData.name;
    }

    test("should list the server's prompts and resources, all served by default", async ({ mcpRegistryPage, request }) => {
      const name = await createServedClient(mcpRegistryPage, "served_default");
      await mcpRegistryPage.openExposeList(name, "prompts");

      const sheet = mcpRegistryPage.editSheet;
      await expect(sheet.getByTestId(`mcp-expose-prompts-row-${PROMPT}`)).toContainText(PROMPT);
      await expect(mcpRegistryPage.exposeStatus("prompts")).toHaveText("All served");
      await expect(mcpRegistryPage.exposeToggle("prompts", PROMPT)).toHaveAttribute("aria-checked", "true");
      await mcpRegistryPage.showEditorTab("resources");
      await expect(sheet.getByTestId(`mcp-expose-resources-row-${RESOURCE}`)).toContainText(RESOURCE);
      await expect(mcpRegistryPage.exposeStatus("resources")).toHaveText("All served");
      await expect(mcpRegistryPage.exposeToggle("resources", RESOURCE)).toHaveAttribute("aria-checked", "true");
      await mcpRegistryPage.closeDetailSheet();

      const stored = await mcpRegistryPage.storedClientConfig(request, name);
      expect(stored.prompts_to_expose ?? null, "a new client stores no list, which serves everything").toBeNull();
      expect(stored.resources_to_expose ?? null).toBeNull();
    });

    test("should save a prompt turned off and leave the untouched list unset", async ({ mcpRegistryPage, request }) => {
      const name = await createServedClient(mcpRegistryPage, "served_prompt_off");
      await mcpRegistryPage.openExposeList(name, "prompts");
      await mcpRegistryPage.exposeToggle("prompts", PROMPT).click();
      await expect(mcpRegistryPage.exposeStatus("prompts")).toHaveText("None served");
      await mcpRegistryPage.saveDetailSheet();

      const stored = await mcpRegistryPage.storedClientConfig(request, name);
      expect(stored.prompts_to_expose).toEqual([]);
      expect(stored.resources_to_expose ?? null, "an untouched list keeps serving everything").toBeNull();
    });

    test("should show the saved lists when the sheet is reopened", async ({ mcpRegistryPage }) => {
      const name = await createServedClient(mcpRegistryPage, "served_reopen");
      await mcpRegistryPage.openExposeList(name, "resources");
      await mcpRegistryPage.exposeToggle("resources", RESOURCE).click();
      await mcpRegistryPage.saveDetailSheet();

      await mcpRegistryPage.openExposeList(name, "resources");
      await expect(mcpRegistryPage.exposeToggle("resources", RESOURCE)).toHaveAttribute("aria-checked", "false");
      await expect(mcpRegistryPage.exposeStatus("resources")).toHaveText("None served");
      await mcpRegistryPage.showEditorTab("prompts");
      await expect(mcpRegistryPage.exposeToggle("prompts", PROMPT)).toHaveAttribute("aria-checked", "true");
      await mcpRegistryPage.closeDetailSheet();
    });

    test("should collapse back to serving everything when the last item is turned on again", async ({ mcpRegistryPage, request }) => {
      const name = await createServedClient(mcpRegistryPage, "served_back_on");
      await mcpRegistryPage.setExposeLists(request, name, { prompts_to_expose: [] });
      // The page cached the client list before this API write; reload to read it back.
      await mcpRegistryPage.goto();

      await mcpRegistryPage.openExposeList(name, "prompts");
      await expect(mcpRegistryPage.exposeToggle("prompts", PROMPT)).toHaveAttribute("aria-checked", "false");
      await mcpRegistryPage.exposeToggle("prompts", PROMPT).click();
      await expect(mcpRegistryPage.exposeStatus("prompts")).toHaveText("All served");
      await mcpRegistryPage.saveDetailSheet();

      expect((await mcpRegistryPage.storedClientConfig(request, name)).prompts_to_expose).toEqual(["*"]);
    });

    test("should clear and restore a whole list with its serve-all box", async ({ mcpRegistryPage, request }) => {
      const name = await createServedClient(mcpRegistryPage, "served_all_box");
      await mcpRegistryPage.openExposeList(name, "resources");

      await mcpRegistryPage.exposeAll("resources").click();
      await expect(mcpRegistryPage.exposeAll("resources")).toHaveAttribute("aria-checked", "false");
      await expect(mcpRegistryPage.exposeToggle("resources", RESOURCE)).toHaveAttribute("aria-checked", "false");
      await mcpRegistryPage.saveDetailSheet();
      expect((await mcpRegistryPage.storedClientConfig(request, name)).resources_to_expose).toEqual([]);

      await mcpRegistryPage.openExposeList(name, "resources");
      await mcpRegistryPage.exposeAll("resources").click();
      await expect(mcpRegistryPage.exposeAll("resources")).toHaveAttribute("aria-checked", "true");
      await mcpRegistryPage.saveDetailSheet();
      expect((await mcpRegistryPage.storedClientConfig(request, name)).resources_to_expose).toEqual(["*"]);
    });

    test("should not send the lists when another setting is edited", async ({ mcpRegistryPage, request }) => {
      const name = await createServedClient(mcpRegistryPage, "served_other_edit");
      await mcpRegistryPage.setExposeLists(request, name, { resources_to_expose: [RESOURCE] });

      await mcpRegistryPage.editClient(name, { maxProtocolVersion: "2025-06-18" });

      const stored = await mcpRegistryPage.storedClientConfig(request, name);
      expect(stored.max_protocol_version).toBe("2025-06-18");
      expect(stored.prompts_to_expose ?? null, "an edit elsewhere does not pin the prompts list").toBeNull();
      expect(stored.resources_to_expose).toEqual([RESOURCE]);
    });

    test("should keep pattern rules and undiscovered entries when a switch is toggled", async ({ mcpRegistryPage, request }) => {
      const name = await createServedClient(mcpRegistryPage, "served_rules");
      const GONE = "file:///fixture/gone.md";
      await mcpRegistryPage.setExposeLists(request, name, { prompts_to_expose: ["regex:rev.*"], resources_to_expose: [GONE] });
      // The page cached the client list before this API write; reload to read it back.
      await mcpRegistryPage.goto();

      await mcpRegistryPage.openExposeList(name, "prompts");
      // A prompt served by a pattern rule reads as served and cannot be switched off on its own.
      await expect(mcpRegistryPage.exposeToggle("prompts", PROMPT)).toHaveAttribute("aria-checked", "true");
      await expect(mcpRegistryPage.exposeToggle("prompts", PROMPT)).toBeDisabled();
      await mcpRegistryPage.showEditorTab("resources");
      await expect(mcpRegistryPage.exposeToggle("resources", RESOURCE)).toHaveAttribute("aria-checked", "false");
      await mcpRegistryPage.exposeToggle("resources", RESOURCE).click();
      await mcpRegistryPage.saveDetailSheet();

      const stored = await mcpRegistryPage.storedClientConfig(request, name);
      expect(stored.prompts_to_expose).toEqual(["regex:rev.*"]);
      expect(stored.resources_to_expose, "the undiscovered entry stays and the list does not widen to *").toEqual([GONE, RESOURCE]);
    });

    test("should discard a toggle when the sheet is closed without saving", async ({ mcpRegistryPage, request }) => {
      const name = await createServedClient(mcpRegistryPage, "served_discard");
      await mcpRegistryPage.openExposeList(name, "prompts");
      await mcpRegistryPage.exposeToggle("prompts", PROMPT).click();
      await mcpRegistryPage.closeDetailSheet();

      expect((await mcpRegistryPage.storedClientConfig(request, name)).prompts_to_expose ?? null).toBeNull();
      await mcpRegistryPage.openExposeList(name, "prompts");
      await expect(mcpRegistryPage.exposeToggle("prompts", PROMPT)).toHaveAttribute("aria-checked", "true");
      await mcpRegistryPage.closeDetailSheet();
    });

    test("should stop serving hidden prompts and resources through the MCP gateway", async ({ mcpRegistryPage, request }) => {
      const name = await createServedClient(mcpRegistryPage, "served_gateway");
      const prompt = `${name}-${PROMPT}`;

      const listed = await mcpRegistryPage.mcpGatewayCall(request, name, "prompts/list");
      expect(listed.result?.prompts.map((p: { name: string }) => p.name)).toContain(prompt);
      const read = await mcpRegistryPage.mcpGatewayCall(request, name, "resources/read", { uri: RESOURCE });
      expect(read.error, JSON.stringify(read)).toBeUndefined();
      expect(read.result?.contents[0].text).toBe("# Handbook");

      // Both lists are saved together: the prompt toggle survives the switch to the Resources tab.
      await mcpRegistryPage.openExposeList(name, "prompts");
      await mcpRegistryPage.exposeToggle("prompts", PROMPT).click();
      await mcpRegistryPage.showEditorTab("resources");
      await mcpRegistryPage.exposeToggle("resources", RESOURCE).click();
      await mcpRegistryPage.saveDetailSheet();

      const hidden = await mcpRegistryPage.mcpGatewayCall(request, name, "prompts/list");
      expect(hidden.result?.prompts.map((p: { name: string }) => p.name)).not.toContain(prompt);
      const fetched = await mcpRegistryPage.mcpGatewayCall(request, name, "prompts/get", { name: prompt });
      expect(fetched.error, "a hidden prompt cannot be fetched").toBeDefined();
      const resources = await mcpRegistryPage.mcpGatewayCall(request, name, "resources/list");
      expect(resources.result?.resources.map((r: { uri: string }) => r.uri)).not.toContain(RESOURCE);
      const refused = await mcpRegistryPage.mcpGatewayCall(request, name, "resources/read", { uri: RESOURCE });
      expect(refused.error, "a hidden resource cannot be read").toBeDefined();
    });

    test("should record a prompt read through the gateway in MCP logs as a prompt", async ({ mcpRegistryPage, mcpLogsPage, request, page }) => {
      const name = await createServedClient(mcpRegistryPage, "served_logged");
      const got = await mcpRegistryPage.mcpGatewayCall(request, name, "prompts/get", { name: `${name}-${PROMPT}` });
      expect(got.error, JSON.stringify(got)).toBeUndefined();

      // The log writer flushes in batches, so wait for the row to land.
      await expect
        .poll(
          async () => {
            const res = await request.get(`/api/mcp-logs?tool_names=${PROMPT}&server_labels=${encodeURIComponent(name)}`);
            const rows = res.ok() ? ((await res.json()).logs ?? []) : [];
            return rows.map((row: { method?: string; status: string }) => `${row.method}:${row.status}`);
          },
          { timeout: 20_000 },
        )
        .toContain("prompts/get:success");

      await page.goto(`/workspace/mcp-logs?server_labels=${encodeURIComponent(name)}`);
      await expect(mcpLogsPage.logsTable).toBeVisible();
      await expect(page.getByTestId("mcp-log-read-kind").first()).toHaveText("Prompt");
      await mcpLogsPage.viewLogDetails(0);
      await expect(mcpLogsPage.logDetailSheet.getByTestId("mcplogdetails-tool-label")).toHaveText("Prompt");
    });

    test("should show empty states for a server that lists no prompts or resources", async ({ mcpRegistryPage }) => {
      const clientData = createSTDIOClientData({ name: `served_none_${Date.now()}` });
      expect(await mcpRegistryPage.createClient(clientData)).toBe(true);
      createdClients.push(clientData.name);

      await mcpRegistryPage.openExposeList(clientData.name, "prompts");
      await expect(mcpRegistryPage.editSheet.getByTestId("mcp-expose-prompts-empty")).toBeVisible();
      await expect(mcpRegistryPage.exposeAll("prompts")).toHaveCount(0);
      await mcpRegistryPage.showEditorTab("resources");
      await expect(mcpRegistryPage.editSheet.getByTestId("mcp-expose-resources-empty")).toBeVisible();
      await mcpRegistryPage.closeDetailSheet();
    });

    test("should show what is served read-only on the view sheet and follow a change made elsewhere", async ({
      mcpRegistryPage,
      request,
    }) => {
      const name = await createServedClient(mcpRegistryPage, "served_view");
      await mcpRegistryPage.viewClientDetails(name);
      const sheet = mcpRegistryPage.viewSheet;

      await sheet.getByTestId("mcpclient-view-tab-prompts").click();
      await expect(sheet.getByTestId(`mcp-expose-prompts-label-${PROMPT}`)).toHaveText("Served");
      await expect(mcpRegistryPage.exposeToggle("prompts", PROMPT)).toHaveCount(0);
      await expect(mcpRegistryPage.exposeAll("prompts")).toHaveCount(0);

      await sheet.getByTestId("mcpclient-view-tab-resources").click();
      await expect(sheet.getByTestId(`mcp-expose-resources-row-${RESOURCE}`)).toContainText("text/markdown");
      await expect(sheet.getByTestId(`mcp-expose-resources-label-${RESOURCE}`)).toHaveText("Served");

      // The open view shows the server as the polled list has it, not as it was when opened.
      await mcpRegistryPage.setExposeLists(request, name, { resources_to_expose: [] });
      await expect(sheet.getByTestId(`mcp-expose-resources-label-${RESOURCE}`)).toHaveText("Not served", { timeout: 15_000 });
      await expect(mcpRegistryPage.exposeStatus("resources")).toHaveText("None served");
      await mcpRegistryPage.closeDetailSheet();
    });
  });

  test.describe("MCP Client Management", () => {
    test("should delete MCP client", async ({ mcpRegistryPage }) => {
      // Create a client first using HTTP (most reliable)
      const clientData = createHTTPClientData({
        name: `delete_test_${Date.now()}`,
      });

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true); // Client creation must succeed for this test

      // Verify it exists
      let exists = await mcpRegistryPage.clientExists(clientData.name);
      expect(exists).toBe(true);

      // Delete it
      await mcpRegistryPage.deleteClient(clientData.name);

      // Verify it's gone
      exists = await mcpRegistryPage.clientExists(clientData.name);
      expect(exists).toBe(false);
    });

    test("should view client details", async ({ mcpRegistryPage }) => {
      // Create a client first
      const clientData = createHTTPClientData({
        name: `view_test_${Date.now()}`,
      });

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true); // Client creation must succeed for this test
      createdClients.push(clientData.name);

      // A row click opens the read-only view on its Overview tab.
      await mcpRegistryPage.viewClientDetails(clientData.name);
      const sheet = mcpRegistryPage.viewSheet;
      await expect(sheet.getByTestId("mcpclient-view-title")).toContainText(clientData.name);
      await expect(sheet.getByTestId("mcpclient-view-tab-overview")).toHaveAttribute("data-state", "active");
      await expect(sheet.getByTestId("mcpclient-view-row-ping")).toBeVisible();
      await expect(sheet.getByRole("button", { name: /Save/i })).toHaveCount(0);
      await expect(sheet.getByRole("textbox")).toHaveCount(0);

      // Its actions menu has the server's actions, but editing starts from the table row.
      await sheet.getByTestId("mcpclient-view-actions-btn").click();
      const items = mcpRegistryPage.page.getByRole("menuitem");
      await expect(items.first()).toBeVisible();
      expect((await items.allTextContents()).map((label) => label.trim())).not.toContain("Edit");
      await mcpRegistryPage.page.keyboard.press("Escape");
      await expect(items).toHaveCount(0);

      await mcpRegistryPage.closeDetailSheet();
    });

    test("should open the edit sheet from the row menu and return to the table on Cancel", async ({ mcpRegistryPage }) => {
      const clientData = createHTTPClientData({ name: `edit_sheet_test_${Date.now()}` });
      expect(await mcpRegistryPage.createClient(clientData)).toBe(true);
      createdClients.push(clientData.name);

      await mcpRegistryPage.openClientEditor(clientData.name);
      await expect(mcpRegistryPage.editSheet.getByTestId("mcpclient-edit-title")).toContainText(`Edit ${clientData.name}`);
      await expect(mcpRegistryPage.viewSheet).toHaveCount(0);

      await mcpRegistryPage.editSheet.getByTestId("mcpclient-cancel-btn").click();
      await expect(mcpRegistryPage.editSheet).toHaveCount(0);
      await expect(mcpRegistryPage.viewSheet).toHaveCount(0);
      await expect(mcpRegistryPage.getClientRow(clientData.name)).toBeVisible();
    });

    test("should not open the view from the row's own controls", async ({ mcpRegistryPage }) => {
      const clientData = createHTTPClientData({ name: `row_controls_test_${Date.now()}` });
      expect(await mcpRegistryPage.createClient(clientData)).toBe(true);
      createdClients.push(clientData.name);

      const row = mcpRegistryPage.getClientRow(clientData.name);
      await row.getByTestId(/^mcp-client-endpoint-copy-/).click();
      // The copy toast can cover the row menu's trigger.
      await mcpRegistryPage.dismissToasts();
      // Opening the row menu would fail under an open sheet's overlay, so this also waits out the copy click.
      const actions = await mcpRegistryPage.getClientActionLabels(clientData.name);
      expect(actions).toContain("Edit");
      await expect(mcpRegistryPage.viewSheet).toHaveCount(0);
      await expect(mcpRegistryPage.editSheet).toHaveCount(0);
    });

    test("should close client details sheet", async ({ mcpRegistryPage }) => {
      // Create a client first
      const clientData = createHTTPClientData({
        name: `close_sheet_test_${Date.now()}`,
      });

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true); // Client creation must succeed for this test
      createdClients.push(clientData.name);

      // Open details
      await mcpRegistryPage.viewClientDetails(clientData.name);
      await expect(mcpRegistryPage.detailSheet).toBeVisible();

      // Close it
      await mcpRegistryPage.closeDetailSheet();

      // Should be closed
      await expect(mcpRegistryPage.detailSheet).not.toBeVisible();
    });

    test("should reconnect MCP client", async ({ mcpRegistryPage }) => {
      // Reconnect only applies to clients holding a persistent connection; a
      // default HTTP client dials per call, so use STDIO.
      const clientData = createSTDIOClientData({
        name: `reconnect_test_${Date.now()}`,
      });

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true); // Client creation must succeed for this test
      createdClients.push(clientData.name);

      // Reconnect - method waits for success toast
      await mcpRegistryPage.reconnectClient(clientData.name);

      // Verify client still exists and has a status (reconnect completed)
      const exists = await mcpRegistryPage.clientExists(clientData.name);
      expect(exists).toBe(true);
      const status = await mcpRegistryPage.getClientStatus(clientData.name);
      expect(status).toBeTruthy();
      expect([
        "healthy",
        "unstable",
        "pending_verification",
        "needs_reauth",
        "disabled",
      ]).toContain(status.toLowerCase());
    });
  });

  test.describe("View Sheet Details", () => {
    // One listed server, mocked: plain HTTP, failing its connection checks, with a tool and a prompt
    // whose descriptions run longer than two lines.
    const longText =
      "Analyzes a production error and returns a detailed root cause analysis, with the stack frames involved, the recent changes that touched them and a suggested fix for each, so the next step is clear without opening the issue tracker.";
    const failingServer = () => ({
      config: {
        client_id: "vd-1",
        name: "view_details_server",
        connection_type: "http",
        connection_string: { value: "http://127.0.0.1:9/mcp", type: "plain_text" },
        auth_type: "none",
        tools_to_execute: ["*"],
      },
      tools: [
        {
          name: "analyze",
          description: longText,
          // Tall enough that its JSON outgrows the editor's 300px.
          parameters: {
            type: "object",
            properties: Object.fromEntries([
              ["issue", { type: "string", description: "The issue to analyze" }],
              ...Array.from({ length: 30 }, (_, i) => [`field_${i}`, { type: "string" }]),
            ]),
          },
        },
        {
          name: "report",
          description: "Summarizes a period.",
          parameters: { type: "object", properties: { period: { type: "string" } } },
          output_schema: { type: "object", properties: { summary: { type: "string" } } },
        },
      ],
      prompts: [{ name: "summarize", description: longText }],
      state: "unstable",
      last_failure: {
        stage: "connect",
        message: "transport error: failed to send request: dial tcp 127.0.0.1:9: connect: connection refused",
        at: new Date().toISOString(),
        since: new Date().toISOString(),
      },
      vk_configs: [],
    });

    test("keeps the failure short, TLS where it applies, and long descriptions readable", async ({ mcpRegistryPage }) => {
      await mcpRegistryPage.page.route("**/api/mcp/clients?**", (route) =>
        route.fulfill({ json: { clients: [failingServer()], count: 1, total_count: 1, limit: 25, offset: 0 } }),
      );
      await mcpRegistryPage.goto();
      await mcpRegistryPage.viewClientDetails("view_details_server");
      const view = mcpRegistryPage.viewSheet;

      // The title says what is wrong; the raw error is one click away, and nothing else is added.
      const alert = view.getByTestId("mcpclient-view-alert");
      await expect(alert).toContainText("Last connection check failed");
      await expect(alert).toContainText("Last failed");
      await expect(alert).not.toContainText("connection refused");
      await expect(alert).not.toContainText("Tool calls are still attempted normally");
      const toggle = view.getByTestId("mcpclient-view-alert-detail-toggle");
      await expect(toggle).toHaveText("Show details");
      await toggle.click();
      await expect(view.getByTestId("mcpclient-view-alert-detail")).toContainText("connection refused");
      await expect(toggle).toHaveText("Hide details");

      // A plain HTTP URL involves no TLS.
      await expect(view.getByTestId("mcpclient-view-row-tls_verification")).toHaveText("Not used");
      await expect(view.getByTestId("mcpclient-view-row-tls_ca")).toHaveCount(0);

      // A long tool description can be read in full, and its parameters switch between the table and the JSON.
      await view.getByTestId("mcpclient-view-tab-tools").click();
      const toolRow = view.getByTestId("mcpclient-view-tool-analyze");
      await toolRow.getByRole("button", { name: "View more" }).click();
      await expect(toolRow.getByRole("button", { name: "View less" })).toBeVisible();
      await view.getByTestId("mcp-tool-expand-analyze").click();
      const schemaButton = view.getByTestId("mcp-tool-json-analyze");
      const paramRow = view.getByText("issue", { exact: true });
      await expect(schemaButton).toHaveText("View as JSON");
      await expect(paramRow).toBeVisible();
      await schemaButton.click();
      // The label names what the button does, so it carries no pressed state.
      await expect(schemaButton).not.toHaveAttribute("aria-pressed");
      await expect(schemaButton).toHaveText("View as table");
      await expect(paramRow).toHaveCount(0);
      const editor = view.locator(".monaco-editor").first();
      await expect(editor.locator(".view-lines")).toContainText('"issue"');
      await expect(editor.locator(".view-lines")).toContainText("The issue to analyze");
      // A schema taller than the editor shows its scrollbar.
      await editor.hover();
      await mcpRegistryPage.page.mouse.wheel(0, 120);
      await expect(editor.locator(".editor-scrollable > .scrollbar.vertical")).toHaveClass(/(^|\s)visible(\s|$)/);
      await schemaButton.click();
      await expect(paramRow).toBeVisible();

      // A tool with an output schema shows it in its JSON too.
      await view.getByTestId("mcp-tool-expand-report").click();
      await view.getByTestId("mcp-tool-json-report").click();
      const reportJson = view.locator(".monaco-editor").first().locator(".view-lines");
      await expect(reportJson).toContainText('"output"');
      await expect(reportJson).toContainText('"summary"');

      // So can a prompt's.
      await view.getByTestId("mcpclient-view-tab-prompts").click();
      const promptRow = view.getByTestId("mcp-expose-prompts-row-summarize");
      await promptRow.getByRole("button", { name: "View more" }).click();
      await expect(promptRow.getByRole("button", { name: "View less" })).toBeVisible();
    });

    test("does not show the previous server's Virtual MCP count while the next one loads", async ({ mcpRegistryPage }) => {
      const second = failingServer();
      second.config = { ...second.config, client_id: "vd-2", name: "view_details_server_2" };
      await mcpRegistryPage.page.route("**/api/mcp/clients?**", (route) =>
        route.fulfill({ json: { clients: [failingServer(), second], count: 2, total_count: 2, limit: 25, offset: 0 } }),
      );
      let release = () => {};
      const held = new Promise<void>((resolve) => {
        release = resolve;
      });
      await mcpRegistryPage.page.route("**/api/mcp/virtual-mcps**", async (route) => {
        const clientId = new URL(route.request().url()).searchParams.get("mcp_client_id");
        if (clientId === "vd-2") await held;
        await route.fulfill({
          json: { virtual_mcps: [], count: 0, total_count: clientId === "vd-2" ? 7 : 120, limit: 100, offset: 0 },
        });
      });
      await mcpRegistryPage.goto();
      await mcpRegistryPage.viewClientDetails("view_details_server");
      const view = mcpRegistryPage.viewSheet;
      const stat = view.getByTestId("mcpclient-view-stat-access");
      await expect(stat).toContainText("120");

      await view.getByRole("button", { name: "Next server" }).click();
      await expect(view.getByTestId("mcpclient-view-title")).toContainText("view_details_server_2");
      await expect(stat).toContainText("Loading virtual MCPs…");
      await expect(stat).not.toContainText("120");
      release();
      await expect(stat).toContainText("7");
    });

    test("starts each server's failure details collapsed", async ({ mcpRegistryPage }) => {
      const second = failingServer();
      second.config = { ...second.config, client_id: "vd-2", name: "view_details_server_2" };
      second.last_failure = { ...second.last_failure, message: "the second server's own failure" };
      await mcpRegistryPage.page.route("**/api/mcp/clients?**", (route) =>
        route.fulfill({ json: { clients: [failingServer(), second], count: 2, total_count: 2, limit: 25, offset: 0 } }),
      );
      await mcpRegistryPage.goto();
      await mcpRegistryPage.viewClientDetails("view_details_server");
      const view = mcpRegistryPage.viewSheet;
      await view.getByTestId("mcpclient-view-alert-detail-toggle").click();
      await expect(view.getByTestId("mcpclient-view-alert-detail")).toContainText("connection refused");

      await view.getByRole("button", { name: "Next server" }).click();
      await expect(view.getByTestId("mcpclient-view-title")).toContainText("view_details_server_2");
      await expect(view.getByTestId("mcpclient-view-alert-detail")).toHaveCount(0);
      await expect(view.getByTestId("mcpclient-view-alert-detail-toggle")).toHaveText("Show details");
    });
  });

  test.describe("View Sheet Paging", () => {
    // pagedClient is a minimal listed server; the list below holds 26 of them, so 25 on page one.
    const pagedClient = (i: number) => ({
      config: {
        client_id: `pg-${i}`,
        name: `pg_server_${String(i).padStart(2, "0")}`,
        connection_type: "http",
        connection_string: { value: "http://127.0.0.1:9/mcp", type: "plain_text" },
        auth_type: "none",
        tools_to_execute: [],
      },
      tools: [],
      state: "healthy",
      vk_configs: [],
    });

    test("Next on the last server of a page opens the first server of the next page", async ({ mcpRegistryPage }) => {
      const clients = Array.from({ length: 26 }, (_, i) => pagedClient(i));
      await mcpRegistryPage.page.route("**/api/mcp/clients?**", async (route) => {
        const offset = Number(new URL(route.request().url()).searchParams.get("offset") ?? "0");
        // The next page arrives late, so the table still holds this page while it loads.
        if (offset >= 25) await new Promise((resolve) => setTimeout(resolve, 1500));
        const page = clients.slice(offset, offset + 25);
        await route.fulfill({ json: { clients: page, count: page.length, total_count: clients.length, limit: 25, offset } });
      });
      await mcpRegistryPage.goto();

      await mcpRegistryPage.viewClientDetails("pg_server_24");
      await mcpRegistryPage.viewSheet.getByRole("button", { name: "Next server" }).click();
      await expect(mcpRegistryPage.viewSheet.getByTestId("mcpclient-view-title")).toContainText("pg_server_25", { timeout: 10000 });
    });
  });

  test.describe("Client Status Display", () => {
    test("should display client connection status", async ({
      mcpRegistryPage,
    }) => {
      // Create a client first
      const clientData = createHTTPClientData({
        name: `status_test_${Date.now()}`,
      });

      const created = await mcpRegistryPage.createClient(clientData);
      expect(created).toBe(true); // Client creation must succeed for this test
      createdClients.push(clientData.name);

      // Get status
      const status = await mcpRegistryPage.getClientStatus(clientData.name);

      // Status should be one of the expected values
      expect(status).toBeTruthy();
      expect([
        "healthy",
        "unstable",
        "pending_verification",
        "needs_reauth",
        "disabled",
      ]).toContain(status?.toLowerCase());
    });
  });

  test.describe("Form Validation", () => {
    test("should validate name format", async ({ mcpRegistryPage }) => {
      await mcpRegistryPage.createBtn.click();
      await expect(mcpRegistryPage.sheet).toBeVisible();

      // Try invalid name with hyphens (not allowed)
      await mcpRegistryPage.nameInput.fill("invalid-name-with-hyphens");

      // Fill connection URL to satisfy other validation
      await mcpRegistryPage.connectionUrlInput.fill("http://localhost:3001");

      // Complex forms keep the action enabled and show exact inline errors on submit.
      await mcpRegistryPage.saveBtn.click();
      await expect(
        mcpRegistryPage.page.getByText(
          "Server name can only contain letters, numbers, and underscores",
        ),
      ).toBeVisible();

      await mcpRegistryPage.cancelCreation();
    });

    test("should require connection URL for HTTP clients", async ({
      mcpRegistryPage,
    }) => {
      await mcpRegistryPage.createBtn.click();
      await expect(mcpRegistryPage.sheet).toBeVisible();

      // Fill valid name
      await mcpRegistryPage.nameInput.fill(`valid_name_${Date.now()}`);

      // Leave connection URL empty, submit, and assert the highlighted requirement.
      await mcpRegistryPage.saveBtn.click();
      await expect(
        mcpRegistryPage.page.getByText("Connection URL is required"),
      ).toBeVisible();

      await mcpRegistryPage.cancelCreation();
    });
  });
});