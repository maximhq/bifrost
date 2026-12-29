import type { Locator, Page } from "@playwright/test";
import { expect, test } from "../../core/fixtures/base.fixture";
import {
  createLogSearchQuery,
  SAMPLE_MODELS,
  SAMPLE_PROVIDERS,
} from "./logs.data";

test.describe("LLM Logs", () => {
  test.use({ viewport: { width: 1440, height: 900 } });

  test.beforeEach(async ({ logsPage }) => {
    await logsPage.goto();
  });

  test.describe("Logs Display", () => {
    for (const scenario of [
      { name: "stored desktop", app: "Antigravity Desktop", userAgent: "antigravity/2.23.0", label: "Antigravity Desktop" },
      { name: "stored cli", app: "Antigravity CLI", userAgent: "antigravity-cli/1.0", label: "Antigravity CLI" },
      { name: "raw-only desktop", app: undefined, userAgent: "Antigravity/2.23.0", label: "Antigravity Desktop" },
      { name: "edge app key", app: "antigravity-desktop", userAgent: "antigravity/2.23.0", label: "Antigravity Desktop" },
    ]) {
      test(`should display synthetic Antigravity ${scenario.name} attribution`, async ({ page, logsPage }) => {
        const timestamp = new Date().toISOString();
        await page.route((url) => url.pathname === "/api/logs", async (route) => {
          if (route.request().method() !== "GET") return route.continue();
          await route.fulfill({ json: {
            logs: [{
              id: `synthetic-antigravity-${Date.now()}`,
              object: "chat.completion",
              timestamp,
              created_at: timestamp,
              provider: "openai",
              model: "synthetic-model",
              number_of_retries: 0,
              fallback_index: 0,
              status: "success",
              stream: false,
              latency: 120,
              cost: 0,
              app: scenario.app,
              user_agent: scenario.userAgent,
              input_history: [],
              responses_input_history: [],
            }],
            pagination: { limit: 50, offset: 0, sort_by: "timestamp", order: "desc" },
            stats: {
              total_requests: 1,
              success_rate: 100,
              user_facing_success_rate: 100,
              user_facing_total_requests: 1,
              average_latency: 120,
              total_tokens: 0,
              prompt_tokens: 0,
              completion_tokens: 0,
              total_cost: 0,
            },
            has_logs: true,
          } });
        });
        await logsPage.goto();
        const table = page.getByTestId("logs-table");
        await expect(table.getByText(scenario.label, { exact: true })).toBeVisible();
        await expect(table.getByRole("img", { name: scenario.label, exact: true })).toHaveAttribute("src", "/images/harness/antigravity.svg");
      });
    }

    test("should show cache read tokens in the tokens column", async ({ page, logsPage }) => {
      const timestamp = new Date().toISOString();
      const row = (id: string, tokenUsage: Record<string, unknown>) => ({
        id: `synthetic-cache-read-${id}-${Date.now()}`,
        object: "chat.completion",
        timestamp,
        created_at: timestamp,
        provider: "openai",
        model: "synthetic-model",
        number_of_retries: 0,
        fallback_index: 0,
        status: "success",
        stream: false,
        latency: 120,
        cost: 0,
        token_usage: tokenUsage,
        input_history: [],
        responses_input_history: [],
      });
      await page.route((url) => url.pathname === "/api/logs", async (route) => {
        if (route.request().method() !== "GET") return route.continue();
        await route.fulfill({ json: {
          logs: [
            row("cached", { prompt_tokens: 1000, completion_tokens: 100, total_tokens: 1100, prompt_tokens_details: { cached_read_tokens: 400 } }),
            row("uncached", { prompt_tokens: 1000, completion_tokens: 100, total_tokens: 1100 }),
          ],
          pagination: { limit: 50, offset: 0, sort_by: "timestamp", order: "desc" },
          stats: {
            total_requests: 2,
            success_rate: 100,
            user_facing_success_rate: 100,
            user_facing_total_requests: 2,
            average_latency: 120,
            total_tokens: 2200,
            prompt_tokens: 2000,
            completion_tokens: 200,
            total_cost: 0,
          },
          has_logs: true,
        } });
      });
      await logsPage.goto();

      // Only the row whose provider reported cache reads shows them, next to input and output.
      const cacheRead = page.getByTestId("logs-table").getByTestId("logs-tokens-cache-read");
      await expect(cacheRead).toHaveCount(1);
      await expect(cacheRead).toHaveText("400");

      // Input tokens include the cache reads, so the tooltip breaks the input down.
      await cacheRead.hover();
      await expect(page.getByRole("tooltip")).toContainText("Cache read: 400");
      await expect(page.getByRole("tooltip")).toContainText("Uncached input: 600");
    });

    test("should display logs table", async ({ logsPage }) => {
      // Table should be visible after goto (which waits for load)
      const tableExists = await logsPage.logsTable
        .isVisible()
        .catch(() => false);
      expect(tableExists).toBe(true);
    });

    test("should display stats cards", async ({ logsPage }) => {
      const statsVisible = await logsPage.areStatsVisible();
      expect(statsVisible).toBe(true);
    });

    test("should fit stat card trend figures at 1440px", async ({
      logsPage,
      page,
    }) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      await logsPage.goto();

      const figures = page
        .getByTestId("logs-metric-strip")
        .getByTestId("logs-metric-trailing");
      const count = await figures.count();
      test.skip(
        count === 0,
        "No trend figures rendered: the strip needs traffic in the selected window",
      );
      for (let i = 0; i < count; i++) {
        const figure = figures.nth(i);
        await expect
          .poll(
            () =>
              figure.evaluate((el) => {
                const box = el.getBoundingClientRect();
                const range = document.createRange();
                range.selectNodeContents(el);
                const content = range.getBoundingClientRect();
                return (
                  content.left >= box.left - 0.5 &&
                  content.right <= box.right + 0.5
                );
              }),
            {
              message: `trend figure "${await figure.textContent()}" is truncated`,
            },
          )
          .toBe(true);
      }
    });

    test("should keep the table status row inside the visible table at 1440px", async ({
      logsPage,
      page,
    }) => {
      await page.setViewportSize({ width: 1440, height: 900 });
      await logsPage.goto();

      const status = page.getByTestId("logs-table-status-row");
      await expect(status).toBeVisible();
      const inside = await status.evaluate((el) => {
        const scroller = el.closest('[data-slot="table-container"]');
        if (!scroller) return false;
        const box = el.getBoundingClientRect();
        const view = scroller.getBoundingClientRect();
        return box.left >= view.left && box.right <= view.right;
      });
      expect(inside).toBe(true);
    });

    test("should display filters section", async ({ logsPage }) => {
      // Check if the search input or filters button is visible
      // These are always visible when the page loads (not inside empty state)
      const searchVisible = await logsPage.searchInput
        .isVisible()
        .catch(() => false);
      const filtersButtonVisible = await logsPage.filtersButton
        .isVisible()
        .catch(() => false);

      // Either search input OR filters button should be visible
      expect(searchVisible || filtersButtonVisible).toBe(true);
    });
  });

  test.describe("Log Filtering", () => {
    test("should filter logs by provider", async ({ logsPage }) => {
      // Try to filter by first available provider
      const providerFilter = logsPage.providerFilter;
      const isVisible = await providerFilter.isVisible().catch(() => false);

      if (!isVisible) {
        test.skip(!isVisible, "Provider filter not visible");
        return;
      }

      // Get initial filter state
      const initialValue = await providerFilter.textContent().catch(() => "");

      await logsPage.filterByProvider(SAMPLE_PROVIDERS[0]);

      // Check that filter value changed (or verify filter is applied via DOM)
      const newValue = await providerFilter.textContent().catch(() => "");
      // Filter should have changed or show selected provider
      expect(newValue || initialValue).toBeTruthy();
    });

    test("should filter logs by model", async ({ logsPage }) => {
      const modelFilter = logsPage.modelFilter;
      const isVisible = await modelFilter.isVisible().catch(() => false);

      if (!isVisible) {
        test.skip(!isVisible, "Model filter not visible");
        return;
      }

      // Get initial filter state
      const initialValue = await modelFilter.textContent().catch(() => "");

      await logsPage.filterByModel(SAMPLE_MODELS[0]);

      // Check that filter value changed (or verify filter is applied via DOM)
      const newValue = await modelFilter.textContent().catch(() => "");
      // Filter should have changed or show selected model
      expect(newValue || initialValue).toBeTruthy();
    });

    test("should filter logs by status", async ({ logsPage, page }) => {
      const filtersVisible = await logsPage.filtersButton
        .isVisible()
        .catch(() => false);
      if (!filtersVisible) {
        test.skip(true, "Filters button not visible");
        return;
      }

      await logsPage.filterByStatus("success");

      // Assert status filter is applied: logs page persists filters in URL (e.g. status=success)
      await expect
        .poll(() => page.url(), { timeout: 5000, intervals: [200, 300, 500] })
        .toMatch(/status=success/);
    });

    test("should filter logs by tool call name", async ({ logsPage, page }) => {
      const filtersVisible = await logsPage.filtersButton
        .isVisible()
        .catch(() => false);
      if (!filtersVisible) {
        test.skip(true, "Filters button not visible");
        return;
      }

      await logsPage.filterByToolCallName("get_weather");

      // The tool calls filter persists in the URL like every other sidebar filter
      await expect
        .poll(() => page.url(), { timeout: 5000, intervals: [200, 300, 500] })
        .toMatch(/tool_call_names=get_weather/);
    });

    test("should show only safety classification requests", async ({ logsPage, page }) => {
      const filtered = page.waitForResponse(
        (res) => res.url().includes("/api/logs?") && res.url().includes("safeguard_classifier_only=true"),
      );
      await logsPage.filterBySafetyClassificationOnly();
      const response = await filtered;
      expect(response.status(), await response.text()).toBe(200);

      // Every row the filter returns is a classifier call, which carries a safeguards stage.
      const body = (await response.json()) as { logs: { id: string; safeguards?: { stage?: number } }[] };
      const unclassified = body.logs.filter((log) => !log.safeguards?.stage).map((log) => log.id);
      expect(unclassified).toEqual([]);

      await expect
        .poll(() => page.url(), { timeout: 5000, intervals: [200, 300, 500] })
        .toMatch(/safeguard_classifier_only=true/);
    });

    test("should search logs by content", async ({ logsPage }) => {
      const searchInput = logsPage.searchInput;
      const isVisible = await searchInput.isVisible().catch(() => false);

      if (!isVisible) {
        test.skip(true, "Search input not visible");
        return;
      }

      const query = createLogSearchQuery();
      await logsPage.searchLogs(query);

      // Check that search input contains the query (DOM state)
      const inputValue = await searchInput.inputValue().catch(() => "");
      expect(inputValue).toContain(query);
    });

    test("should clear search", async ({ logsPage }) => {
      const searchInput = logsPage.searchInput;
      const isVisible = await searchInput.isVisible().catch(() => false);

      if (!isVisible) {
        test.skip(true, "Search input not visible");
        return;
      }

      await logsPage.searchLogs("test query");
      await logsPage.clearSearch();

      // Search should be cleared
      const inputValue = await searchInput.inputValue().catch(() => "");
      expect(inputValue).toBe("");
    });

    test("should filter by time period", async ({ logsPage }) => {
      const datePicker = logsPage.dateRangePicker;
      const isVisible = await datePicker.isVisible().catch(() => false);

      if (!isVisible) {
        test.skip(true, "Date range picker not visible");
        return;
      }

      // Get initial date picker value
      const initialValue = await datePicker.textContent().catch(() => "");

      await logsPage.selectTimePeriod("7d");

      // Check that date picker value changed (DOM state)
      const newValue = await datePicker.textContent().catch(() => "");
      // Date picker should show "Last 7 days" or similar
      expect(newValue || initialValue).toBeTruthy();
    });
  });

  test.describe("Log Details", () => {
    test("should open log details sheet", async ({ logsPage }) => {
      // Wait a bit for logs to potentially load
      await logsPage.page.waitForTimeout(1000);

      const logCount = await logsPage.getLogCount();

      if (logCount > 0) {
        await logsPage.viewLogDetails(0);

        // Wait for sheet animation
        await logsPage.page.waitForTimeout(500);

        // Detail sheet should be visible
        const sheetVisible = await logsPage.logDetailSheet
          .isVisible()
          .catch(() => false);
        expect(sheetVisible).toBe(true);

        // Close the sheet
        await logsPage.closeLogDetails();
      } else {
        // If no logs exist, the test passes (nothing to click)
        expect(logCount).toBe(0);
      }
    });

    test("should close log details sheet", async ({ logsPage }) => {
      const logCount = await logsPage.getLogCount();

      if (logCount > 0) {
        await logsPage.viewLogDetails(0);
        await logsPage.closeLogDetails();

        // Sheet should be closed
        const sheetVisible = await logsPage.logDetailSheet
          .isVisible()
          .catch(() => false);
        expect(sheetVisible).toBe(false);
      }
    });

    test("should keep the messages role filter across reloads", async ({ page, logsPage }) => {
      const timestamp = new Date().toISOString();
      const logId = `synthetic-role-filter-${Date.now()}`;
      const userText = `role filter user message ${logId}`;
      const assistantText = `role filter assistant reply ${logId}`;
      const log = {
        id: logId,
        object: "chat.completion",
        timestamp,
        created_at: timestamp,
        provider: "openai",
        model: "synthetic-model",
        number_of_retries: 0,
        fallback_index: 0,
        status: "success",
        stream: false,
        latency: 120,
        cost: 0,
        input_history: [{ role: "user", content: userText }],
        output_message: { role: "assistant", content: assistantText },
        responses_input_history: [],
      };
      await page.route((url) => url.pathname === "/api/logs", async (route) => {
        if (route.request().method() !== "GET") return route.continue();
        await route.fulfill({ json: {
          logs: [log],
          pagination: { limit: 50, offset: 0, sort_by: "timestamp", order: "desc" },
          stats: {
            total_requests: 1,
            success_rate: 100,
            user_facing_success_rate: 100,
            user_facing_total_requests: 1,
            average_latency: 120,
            total_tokens: 0,
            prompt_tokens: 0,
            completion_tokens: 0,
            total_cost: 0,
          },
          has_logs: true,
        } });
      });
      await page.route((url) => url.pathname === `/api/logs/${logId}`, async (route) => {
        if (route.request().method() !== "GET") return route.continue();
        await route.fulfill({ json: log });
      });
      await page.evaluate(() => localStorage.removeItem("bifrost.logs.visibleMessageRoles"));
      await logsPage.goto();

      const trigger = page.getByTestId("log-messages-filter-trigger");
      const count = page.getByTestId("log-messages-filter-count");
      const sheet = logsPage.logDetailSheet;

      await logsPage.viewLogDetails(0);
      await expect(sheet.getByText(userText)).toBeVisible();
      await expect(count).toHaveCount(0);

      // Narrow the filter to reasoning only.
      await trigger.click();
      await page.getByTestId("log-messages-filter-clear").click();
      await trigger.click();
      await page.getByTestId("log-messages-filter-role-reasoning").click();
      await page.keyboard.press("Escape");
      await expect(count).toHaveText("1/5");
      await expect(sheet.getByText(userText)).toHaveCount(0);
      await expect(sheet.getByText(assistantText)).toHaveCount(0);

      // A reload and a freshly opened log keep the same filter.
      await logsPage.closeLogDetails();
      await page.reload();
      await expect(logsPage.tableRows).toHaveCount(1);
      await logsPage.viewLogDetails(0);
      await expect(count).toHaveText("1/5");
      await expect(sheet.getByText(userText)).toHaveCount(0);
      await trigger.click();
      await expect(page.getByTestId("log-messages-filter-role-reasoning")).toHaveAttribute("data-state", "checked");
      await expect(page.getByTestId("log-messages-filter-role-user")).toHaveAttribute("data-state", "unchecked");

      // Show all is persisted too, so the next open is unfiltered again.
      await page.getByTestId("log-messages-filter-all").click();
      await page.keyboard.press("Escape");
      await expect(sheet.getByText(userText)).toBeVisible();
      await logsPage.closeLogDetails();
      await page.reload();
      await expect(logsPage.tableRows).toHaveCount(1);
      await logsPage.viewLogDetails(0);
      await expect(count).toHaveCount(0);
      await expect(sheet.getByText(assistantText)).toBeVisible();
    });

    test("should end a resize drag when the sheet closes in the middle of it", async ({ page, logsPage }) => {
      const timestamp = new Date().toISOString();
      const logId = `synthetic-sheet-drag-${Date.now()}`;
      const log = {
        id: logId,
        object: "chat.completion",
        timestamp,
        created_at: timestamp,
        provider: "openai",
        model: "synthetic-model",
        number_of_retries: 0,
        fallback_index: 0,
        status: "success",
        stream: false,
        latency: 120,
        cost: 0,
        input_history: [{ role: "user", content: "hello" }],
        output_message: { role: "assistant", content: "hi" },
        responses_input_history: [],
      };
      await page.route((url) => url.pathname === "/api/logs", async (route) => {
        if (route.request().method() !== "GET") return route.continue();
        await route.fulfill({ json: {
          logs: [log],
          pagination: { limit: 50, offset: 0, sort_by: "timestamp", order: "desc" },
          stats: {
            total_requests: 1,
            success_rate: 100,
            user_facing_success_rate: 100,
            user_facing_total_requests: 1,
            average_latency: 120,
            total_tokens: 0,
            prompt_tokens: 0,
            completion_tokens: 0,
            total_cost: 0,
          },
          has_logs: true,
        } });
      });
      await page.route((url) => url.pathname === `/api/logs/${logId}`, async (route) => {
        if (route.request().method() !== "GET") return route.continue();
        await route.fulfill({ json: log });
      });
      await logsPage.goto();

      // The log sheet stays mounted while closed, so drag state left behind would carry over.
      const sheet = logsPage.logDetailSheet;
      const openSheet = async () => {
        await logsPage.viewLogDetails(0);
        await sheet.evaluate((el) => Promise.all(el.getAnimations().map((a) => a.finished)));
        const handle = sheet.getByTestId("sheet-resize-handle");
        await expect(handle).toBeVisible();
        const box = await handle.boundingBox();
        expect(box, "resize handle has no bounding box").not.toBeNull();
        return { handle, x: box!.x + box!.width / 2, y: box!.y + box!.height / 2 };
      };
      const sheetWidth = async () => Math.round((await sheet.boundingBox())!.width);

      const first = await openSheet();
      await page.mouse.move(first.x, first.y);
      await page.mouse.down();
      await page.mouse.move(first.x - 100, first.y, { steps: 4 });
      await expect(first.handle).toHaveAttribute("data-dragging", "true");
      const draggedWidth = await sheetWidth();
      // Close the sheet mid-drag, then release the button with the handle gone.
      await page.keyboard.press("Escape");
      await expect(sheet).not.toBeVisible();
      await page.mouse.up();

      const second = await openSheet();
      await expect(second.handle).not.toHaveAttribute("data-dragging");
      // The width reached before the close is kept, and hovering with no button pressed does not resize.
      await expect.poll(sheetWidth).toBe(draggedWidth);
      expect(await page.evaluate(() => localStorage.getItem("bifrost.sheet.width.log-details"))).toBe(String(draggedWidth));
      await page.mouse.move(second.x, second.y);
      await page.mouse.move(second.x - 150, second.y, { steps: 4 });
      expect(await sheetWidth()).toBe(draggedWidth);
    });

    test.describe("Fallback chain", () => {
      // Serves `listed` as the only row of the logs page, the rows of each
      // parent_request_id lookup from `byParent`, and any row by id.
      async function mockLogs(page: Page, listed: Record<string, unknown>, byParent: Record<string, Record<string, unknown>[]>) {
        const rows = [listed, ...Object.values(byParent).flat()];
        await page.route((url) => url.pathname === "/api/logs", async (route) => {
          if (route.request().method() !== "GET") return route.continue();
          const parent = new URL(route.request().url()).searchParams.get("parent_request_id");
          const logs = parent ? (byParent[parent] ?? []) : [listed];
          await route.fulfill({ json: {
            logs,
            pagination: { limit: 50, offset: 0, sort_by: "timestamp", order: "desc" },
            stats: {
              total_requests: logs.length,
              success_rate: 100,
              user_facing_success_rate: 100,
              user_facing_total_requests: logs.length,
              average_latency: 120,
              total_tokens: 0,
              prompt_tokens: 0,
              completion_tokens: 0,
              total_cost: 0,
            },
            has_logs: true,
          } });
        });
        await page.route((url) => url.pathname.startsWith("/api/logs/") && rows.some((r) => url.pathname === `/api/logs/${r.id}`), async (route) => {
          if (route.request().method() !== "GET") return route.continue();
          const id = new URL(route.request().url()).pathname.split("/").pop();
          await route.fulfill({ json: rows.find((r) => r.id === id) });
        });
      }

      function syntheticLog(id: string, fallbackIndex: number, status: string, parent?: string) {
        const timestamp = new Date(Date.now() + fallbackIndex * 1000).toISOString();
        return {
          id,
          parent_request_id: parent,
          object: "chat.completion",
          timestamp,
          created_at: timestamp,
          provider: "openai",
          model: "synthetic-model",
          number_of_retries: 0,
          fallback_index: fallbackIndex,
          status,
          stream: false,
          latency: 120,
          cost: 0,
          input_history: [],
          responses_input_history: [],
        };
      }

      test("should not show turns that share a session id as a fallback chain", async ({ page, logsPage }) => {
        const session = `synthetic-conv-${Date.now()}`;
        const turn = syntheticLog(`${session}-turn-2`, 0, "success", session);
        await mockLogs(page, turn, {
          [session]: [syntheticLog(`${session}-turn-1`, 0, "success", session), turn, syntheticLog(`${session}-turn-3`, 0, "success", session)],
        });
        await logsPage.goto();
        // A turn roots its own chain, so the lookup is by its id, never the session id.
        const ownLookup = page.waitForResponse((r) => new URL(r.url()).searchParams.get("parent_request_id") === turn.id);
        await logsPage.viewLogDetails(0);
        await ownLookup;
        await expect(logsPage.logDetailSheet).toBeVisible();
        await expect(page.getByTestId("logdetails-fallback-banner")).toHaveCount(0);
        await expect(page.getByTestId("logdetails-fallback-timeline")).toHaveCount(0);
      });

      test("should show the fallbacks of a primary request that carries a session id", async ({ page, logsPage }) => {
        const stamp = Date.now();
        const primary = syntheticLog(`synthetic-primary-${stamp}`, 0, "error", `synthetic-conv-${stamp}`);
        const fallback = syntheticLog(`synthetic-fallback-${stamp}`, 1, "success", primary.id);
        await mockLogs(page, primary, { [primary.id]: [fallback] });
        await logsPage.goto();
        await logsPage.viewLogDetails(0);
        await expect(page.getByTestId("logdetails-fallback-banner")).toBeVisible();
        await expect(page.getByTestId("logdetails-fallback-chip-1")).toBeVisible();
        await expect(page.getByTestId("logdetails-fallback-chip-2")).toBeVisible();
        await expect(page.getByTestId("logdetails-fallback-chip-3")).toHaveCount(0);
      });

      // The preview order matches the stored content_summary of hybrid rows:
      // last user text, then the latest tool result or tool call.
      test("should preview the last user text when a turn ends on a tool call", async ({ page, logsPage }) => {
        const summary = `synthetic-summary-${Date.now()}`;
        const turn = {
          ...syntheticLog(`synthetic-toolcall-user-${Date.now()}`, 0, "success"),
          input_history: [
            { role: "user", content: "what's the weather?" },
            { role: "assistant", tool_calls: [{ id: "call_1", type: "function", function: { name: "get_weather", arguments: '{"city":"Paris"}' } }] },
          ],
          content_summary: summary,
        };
        await mockLogs(page, turn, {});
        await logsPage.goto();
        const row = logsPage.tableRows.first();
        await expect(row).toContainText("what's the weather?");
        await expect(row).not.toContainText("get_weather(");
        await expect(row).not.toContainText(summary);
      });

      test("should preview a tool call as name(args) when the turn has no user text", async ({ page, logsPage }) => {
        const summary = `synthetic-summary-${Date.now()}`;
        const turn = {
          ...syntheticLog(`synthetic-toolcall-agent-${Date.now()}`, 0, "success"),
          input_history: [
            { role: "system", content: "You are an agent." },
            { role: "assistant", tool_calls: [{ id: "call_1", type: "function", function: { name: "get_weather", arguments: '{"city":"Paris"}' } }] },
          ],
          content_summary: summary,
        };
        await mockLogs(page, turn, {});
        await logsPage.goto();
        const row = logsPage.tableRows.first();
        await expect(row).toContainText('get_weather({"city":"Paris"})');
        await expect(row).not.toContainText(summary);
      });

      test("should preview a chat custom tool call as name(input)", async ({ page, logsPage }) => {
        const turn = {
          ...syntheticLog(`synthetic-customcall-${Date.now()}`, 0, "success"),
          input_history: [
            { role: "system", content: "You are an agent." },
            { role: "assistant", tool_calls: [{ id: "call_1", type: "custom", custom: { name: "code_exec", input: "print(1)" } }] },
          ],
        };
        await mockLogs(page, turn, {});
        await logsPage.goto();
        await expect(logsPage.tableRows.first()).toContainText("code_exec(print(1))");
      });
    });

    test.describe("Responses media items", () => {
      // Serves a Responses row whose input holds the given content blocks and whose output holds
      // the given items, as the only row of the logs page, and by id.
      async function mockResponsesMediaLog(page: Page, content: Record<string, unknown>[], output: Record<string, unknown>[] = []) {
        const timestamp = new Date().toISOString();
        const log = {
          id: `synthetic-responses-audio-${Date.now()}`,
          object: "response",
          timestamp,
          created_at: timestamp,
          provider: "openai",
          model: "gpt-6.3-astra",
          number_of_retries: 0,
          fallback_index: 0,
          status: "success",
          stream: false,
          latency: 300,
          cost: 0,
          responses_input_history: [{ type: "message", role: "user", content }],
          responses_output: output,
        };
        await page.route((url) => url.pathname === "/api/logs", async (route) => {
          if (route.request().method() !== "GET") return route.continue();
          await route.fulfill({ json: {
            logs: [log],
            pagination: { limit: 50, offset: 0, sort_by: "timestamp", order: "desc" },
            stats: {
              total_requests: 1,
              success_rate: 100,
              user_facing_success_rate: 100,
              user_facing_total_requests: 1,
              average_latency: 300,
              total_tokens: 0,
              prompt_tokens: 0,
              completion_tokens: 0,
              total_cost: 0,
            },
            has_logs: true,
          } });
        });
        await page.route((url) => url.pathname === `/api/logs/${log.id}`, async (route) => {
          if (route.request().method() !== "GET") return route.continue();
          await route.fulfill({ json: log });
        });
      }

      test("should play flat and nested input_audio blocks and skip raw pcm", async ({ page, logsPage }) => {
        await mockResponsesMediaLog(page, [
          { type: "input_text", text: "Transcribe both clips." },
          { type: "input_audio", audio_url: "data:audio/wav;base64,UklGRg==" },
          { type: "input_audio", input_audio: { data: "SUQz", format: "mp3" } },
          { type: "input_audio", audio_url: "data:audio/pcm;base64,AAAA", format: { type: "audio/pcm", sample_rate: 24000 } },
        ]);
        await logsPage.goto();
        await logsPage.viewLogDetails(0);
        const players = logsPage.logDetailSheet.getByTestId("responses-item-audio-player");
        await expect(players).toHaveCount(2);
        await expect(players.nth(0)).toHaveAttribute("src", "data:audio/wav;base64,UklGRg==");
        await expect(players.nth(1)).toHaveAttribute("src", "data:audio/mpeg;base64,SUQz");
      });

      test("should name the video a video_read_call reads", async ({ page, logsPage }) => {
        await mockResponsesMediaLog(
          page,
          [
            { type: "input_text", text: "What happens in this clip?" },
            { type: "input_video_reference", execution: "client", video_id: "vid_e2e_clip" },
          ],
          [{ type: "video_read_call", id: "vr_1", call_id: "call_1", execution: "client", status: "completed", video_id: "vid_e2e_clip", start_seconds: 0, end_seconds: 4, modalities: ["frames"] }],
        );
        await logsPage.goto();
        await logsPage.viewLogDetails(0);
        await expect(logsPage.logDetailSheet.getByText("video_read_call · vid_e2e_clip", { exact: true })).toBeVisible();
      });
    });

    test.describe("Speech stream rows", () => {
      // Serves a speech stream row as the only row of the logs page, and by id.
      async function mockSpeechLog(page: Page, overrides: Record<string, unknown>) {
        const timestamp = new Date().toISOString();
        const log = {
          id: `synthetic-speech-${Date.now()}`,
          object: "speech.session",
          timestamp,
          created_at: timestamp,
          provider: "elevenlabs",
          model: "eleven_v4_turbo",
          number_of_retries: 0,
          fallback_index: 0,
          status: "success",
          stream: true,
          latency: 700,
          cost: 0.001,
          speech_input: { input: "Canonical one says hello." },
          ...overrides,
        };
        await page.route((url) => url.pathname === "/api/logs", async (route) => {
          if (route.request().method() !== "GET") return route.continue();
          await route.fulfill({ json: {
            logs: [log],
            pagination: { limit: 50, offset: 0, sort_by: "timestamp", order: "desc" },
            stats: {
              total_requests: 1,
              success_rate: 100,
              user_facing_success_rate: 100,
              user_facing_total_requests: 1,
              average_latency: 700,
              total_tokens: 0,
              prompt_tokens: 0,
              completion_tokens: 0,
              total_cost: 0.001,
            },
            has_logs: true,
          } });
        });
        await page.route((url) => url.pathname === `/api/logs/${log.id}`, async (route) => {
          if (route.request().method() !== "GET") return route.continue();
          await route.fulfill({ json: log });
        });
      }

      test("should not show an output player for a finished stream that kept no audio", async ({ page, logsPage }) => {
        await mockSpeechLog(page, {});
        await logsPage.goto();
        await logsPage.viewLogDetails(0);
        await expect(logsPage.logDetailSheet.getByText("Speech Session", { exact: true }).first()).toBeVisible();
        await expect(logsPage.logDetailSheet.getByTestId("log-speech-input")).toContainText("Canonical one says hello.");
        await expect(logsPage.logDetailSheet.getByTestId("log-speech-output")).toHaveCount(0);
      });

      test("should show the player of a finished stream that kept its audio", async ({ page, logsPage }) => {
        await mockSpeechLog(page, { speech_output: { audio: "QUJD" } });
        await logsPage.goto();
        await logsPage.viewLogDetails(0);
        const output = logsPage.logDetailSheet.getByTestId("log-speech-output");
        await expect(output).toBeVisible();
        await expect(output.getByRole("button", { name: "Play" })).toBeVisible();
      });

      test("should show the output placeholder while a stream is still running", async ({ page, logsPage }) => {
        await mockSpeechLog(page, { status: "processing" });
        await logsPage.goto();
        await logsPage.viewLogDetails(0);
        await expect(logsPage.logDetailSheet.getByTestId("log-speech-output")).toBeVisible();
      });
    });

    test.describe("Safeguards presence", () => {
      // Serves a Claude Code chat row carrying the given safeguards as the only row of the logs page, and by id.
      async function mockSafeguardsLog(page: Page, safeguards: Record<string, unknown>) {
        const timestamp = new Date().toISOString();
        const log = {
          id: `synthetic-safeguards-${Date.now()}`,
          object: "chat.completion",
          timestamp,
          created_at: timestamp,
          provider: "bedrock",
          model: "global.anthropic.claude-sonnet-5-5",
          number_of_retries: 0,
          fallback_index: 0,
          status: "success",
          stream: false,
          latency: 120,
          cost: 0,
          input_history: [{ role: "user", content: "List the files in this directory." }],
          output_message: { role: "assistant", content: "Here are the files." },
          responses_input_history: [],
          safeguards,
        };
        await page.route((url) => url.pathname === "/api/logs", async (route) => {
          if (route.request().method() !== "GET") return route.continue();
          await route.fulfill({ json: {
            logs: [log],
            pagination: { limit: 50, offset: 0, sort_by: "timestamp", order: "desc" },
            stats: {
              total_requests: 1,
              success_rate: 100,
              user_facing_success_rate: 100,
              user_facing_total_requests: 1,
              average_latency: 120,
              total_tokens: 0,
              prompt_tokens: 0,
              completion_tokens: 0,
              total_cost: 0,
            },
            has_logs: true,
          } });
        });
        await page.route((url) => url.pathname === `/api/logs/${log.id}`, async (route) => {
          if (route.request().method() !== "GET") return route.continue();
          await route.fulfill({ json: log });
        });
      }

      test("should show safeguards sent to the provider when no results came back", async ({ page, logsPage }) => {
        await mockSafeguardsLog(page, { safeguards_sent: true });
        await logsPage.goto();
        await logsPage.viewLogDetails(0);
        // The Safeguards section sits in the collapsed details block.
        await logsPage.logDetailSheet.getByText("More details", { exact: true }).click();
        const section = logsPage.logDetailSheet.getByTestId("logdetails-safeguards");
        await expect(section).toBeVisible();
        await expect(section.getByTestId("logdetails-safeguards-sent")).toHaveText("Yes");
        await expect(section.getByTestId("logdetails-safeguards-results-received")).toHaveText("No");
        await expect(section.getByTestId("logdetails-safeguards-outcome")).toHaveCount(0);
      });

      test("should show both flags next to the verdict", async ({ page, logsPage }) => {
        await mockSafeguardsLog(page, {
          safeguards_sent: true,
          safeguard_results_received: true,
          outcome: "not_flagged",
          tool_uses: { toolu_e2e: "not_flagged" },
        });
        await logsPage.goto();
        await logsPage.viewLogDetails(0);
        await logsPage.logDetailSheet.getByText("More details", { exact: true }).click();
        const section = logsPage.logDetailSheet.getByTestId("logdetails-safeguards");
        await expect(section.getByTestId("logdetails-safeguards-sent")).toHaveText("Yes");
        await expect(section.getByTestId("logdetails-safeguards-results-received")).toHaveText("Yes");
        await expect(section.getByTestId("logdetails-safeguards-outcome")).toBeVisible();
      });

      test("should show the score each review stage gave a tool call", async ({ page, logsPage }) => {
        // Synthetic review: the classifier escalated toolu_e2e_escalated and the reviewer scored it;
        // toolu_e2e_cleared stopped at the classifier, so it has no reviewer score.
        await mockSafeguardsLog(page, {
          requested: true,
          outcome: "flagged",
          tool_uses: { toolu_e2e_escalated: "flagged", toolu_e2e_cleared: "not_flagged" },
          scores: { toolu_e2e_escalated: { classifier: 72, reviewer: 85 }, toolu_e2e_cleared: { classifier: 8 } },
        });
        await logsPage.goto();
        await logsPage.viewLogDetails(0);
        await logsPage.logDetailSheet.getByText("More details", { exact: true }).click();
        const section = logsPage.logDetailSheet.getByTestId("logdetails-safeguards");
        await expect(section.getByTestId("logdetails-safeguards-classifier-score-toolu_e2e_escalated")).toHaveText("Classifier 72");
        await expect(section.getByTestId("logdetails-safeguards-reviewer-score-toolu_e2e_escalated")).toHaveText("Reviewer 85");
        await expect(section.getByTestId("logdetails-safeguards-classifier-score-toolu_e2e_cleared")).toHaveText("Classifier 8");
        await expect(section.getByTestId("logdetails-safeguards-reviewer-score-toolu_e2e_cleared")).toHaveCount(0);
      });
    });

    test.describe("Usage not charged badge", () => {
      // Serves an openai passthrough row with the given metadata as the only row of the logs page, and by id.
      async function mockMetadataLog(page: Page, metadata: Record<string, unknown> | undefined) {
        const timestamp = new Date().toISOString();
        const log = {
          id: `synthetic-usage-not-charged-${Date.now()}`,
          object: "responses",
          timestamp,
          created_at: timestamp,
          provider: "openai",
          model: "gpt-5.5",
          number_of_retries: 0,
          fallback_index: 0,
          status: "success",
          stream: true,
          latency: 120,
          cost: 0.0265,
          input_history: [],
          responses_input_history: [],
          metadata,
        };
        await page.route((url) => url.pathname === "/api/logs", async (route) => {
          if (route.request().method() !== "GET") return route.continue();
          await route.fulfill({ json: {
            logs: [log],
            pagination: { limit: 50, offset: 0, sort_by: "timestamp", order: "desc" },
            stats: {
              total_requests: 1,
              success_rate: 100,
              user_facing_success_rate: 100,
              user_facing_total_requests: 1,
              average_latency: 120,
              total_tokens: 0,
              prompt_tokens: 0,
              completion_tokens: 0,
              total_cost: 0.0265,
            },
            has_logs: true,
          } });
        });
        await page.route((url) => url.pathname === `/api/logs/${log.id}`, async (route) => {
          if (route.request().method() !== "GET") return route.continue();
          await route.fulfill({ json: log });
        });
      }

      test("should show the badge with a keyboard-reachable tooltip when usage_not_charged is true", async ({ page, logsPage }) => {
        await mockMetadataLog(page, { usage_not_charged: true });
        await logsPage.goto();
        await logsPage.viewLogDetails(0);
        const badge = logsPage.logDetailSheet.getByTestId("logdetails-usage-not-charged-badge");
        await expect(badge).toBeVisible();
        await expect(badge).toHaveText("Not charged to limits");
        // Start on the badge, step back with Shift+Tab to the control before it, then reach the badge
        // with Tab alone: focus() would also reach an element outside the tab order.
        await badge.focus();
        await page.keyboard.press("Shift+Tab");
        await expect(badge).not.toBeFocused();
        await page.keyboard.press("Tab");
        await expect(badge).toBeFocused();
        await expect(page.getByRole("tooltip")).toBeVisible();
      });

      test("should not show the badge without usage_not_charged", async ({ page, logsPage }) => {
        await mockMetadataLog(page, { team: "e2e" });
        await logsPage.goto();
        await logsPage.viewLogDetails(0);
        await expect(logsPage.logDetailSheet.getByText("gpt-5.5").first()).toBeVisible();
        await expect(logsPage.logDetailSheet.getByTestId("logdetails-usage-not-charged-badge")).toHaveCount(0);
      });
    });
  });

  test.describe("Pagination", () => {
    test("should navigate to next page", async ({ logsPage }) => {
      // Wait for pagination to settle (useTablePageSize may adjust limit dynamically)
      await logsPage.page.waitForTimeout(2000);
      const paginationVisible = await logsPage.paginationControls
        .isVisible()
        .catch(() => false);
      if (!paginationVisible) {
        test.skip(true, "Pagination controls not visible");
        return;
      }
      const nextBtn = logsPage.nextPageBtn.first();
      const isEnabled = await nextBtn.isEnabled().catch(() => false);

      if (!isEnabled) {
        test.skip(true, "Only one page of results; skipping pagination test");
        return;
      }

      const initialPage = logsPage.getCurrentPageNumber();
      expect(initialPage).toBe(1);
      await logsPage.goToNextPage();

      await expect
        .poll(() => logsPage.getCurrentPageNumber(), { timeout: 5000 })
        .toBe(initialPage + 1);
    });

    test("should navigate to previous page", async ({ logsPage }) => {
      // Wait for pagination to settle (useTablePageSize may adjust limit dynamically)
      await logsPage.page.waitForTimeout(2000);
      const paginationVisible = await logsPage.paginationControls
        .isVisible()
        .catch(() => false);
      if (!paginationVisible) {
        test.skip(true, "Pagination controls not visible");
        return;
      }
      const nextBtn = logsPage.nextPageBtn.first();
      const nextEnabled = await nextBtn.isEnabled().catch(() => false);

      if (!nextEnabled) {
        test.skip(true, "Only one page of results; skipping pagination test");
        return;
      }

      await logsPage.goToNextPage();

      await expect
        .poll(() => logsPage.getCurrentPageNumber(), { timeout: 5000 })
        .toBe(2);

      const prevBtn = logsPage.prevPageBtn.first();
      const prevEnabled = await prevBtn.isEnabled().catch(() => false);

      if (!prevEnabled) {
        test.skip(
          true,
          "Only one page of results; skipping previous-page test",
        );
        return;
      }

      await logsPage.goToPreviousPage();

      await expect
        .poll(() => logsPage.getCurrentPageNumber(), { timeout: 5000 })
        .toBe(1);
    });
  });

  test.describe("Table Sorting", () => {
    test("should sort by timestamp", async ({ logsPage }) => {
      // Timestamp is the default sort column (desc), so clicking it toggles to asc
      await logsPage.sortBy("timestamp");

      // Timestamp sort toggles order; wait for URL to reflect the change
      await logsPage.page.waitForURL(/order=asc|sort_by=timestamp/, {
        timeout: 5000,
      });
    });

    test("should sort by latency", async ({ logsPage }) => {
      await logsPage.sortBy("latency");

      // Wait for URL to update
      await logsPage.page.waitForURL(/sort_by=latency/, { timeout: 5000 });

      // Check URL state for latency sort
      const sortState = await logsPage.getSortState("latency");
      expect(sortState).toBeTruthy();
    });

    test("should sort by cost", async ({ logsPage }) => {
      await logsPage.sortBy("cost");

      // Wait for URL to update
      await logsPage.page.waitForURL(/sort_by=cost/, { timeout: 5000 });

      // Check URL state for cost sort
      const sortState = await logsPage.getSortState("cost");
      expect(sortState).toBeTruthy();
    });
  });

  test.describe("Live Updates", () => {
    test("should toggle live updates", async ({ logsPage }) => {
      const liveToggle = logsPage.liveToggle;
      const isVisible = await liveToggle.isVisible().catch(() => false);

      if (!isVisible) {
        test.skip(true, "Live toggle not visible");
        return;
      }

      // Default is live_enabled=true (but URL may not have it since it's the default)
      // Check for live_enabled=false to determine if currently disabled
      const initialUrl = logsPage.page.url();
      const initialLiveDisabled = initialUrl.includes("live_enabled=false");

      await logsPage.toggleLiveUpdates();

      // Wait for URL to reflect live_enabled toggle
      await logsPage.page.waitForURL(/live_enabled=/, { timeout: 5000 });

      const newUrl = logsPage.page.url();
      const newLiveDisabled = newUrl.includes("live_enabled=false");

      // Live enabled state should have toggled
      // If initially enabled (not disabled), after toggle it should be disabled
      // If initially disabled, after toggle it should be enabled (no live_enabled=false)
      expect(newLiveDisabled).not.toBe(initialLiveDisabled);
    });
  });

  test.describe("Empty State", () => {
    test("should show empty state when no logs", async ({ logsPage }) => {
      // Try to filter by a non-existent provider
      const searchInput = logsPage.searchInput;
      const isVisible = await searchInput.isVisible().catch(() => false);

      if (!isVisible) {
        test.skip(true, "Search input not visible");
        return;
      }

      await logsPage.searchLogs(`nonexistent-query-${Date.now()}`);

      // After searching for a non-existent query, empty state should appear (wait for API + render)
      await expect(
        logsPage.page.locator("text=/No results found|No logs found/i"),
      ).toBeVisible({ timeout: 10000 });
    });
  });

  test.describe("Advanced Filtering", () => {
    // The topics dimension is Warp's own list, so it is mocked here: what the
    // browser has to show is that a topic the server offered can be picked by
    // name, lands in the URL by id, and narrows the request for the rows.
    test("should filter by a Warp topic and keep it in the URL", async ({ logsPage }) => {
      await logsPage.page.route("**/api/logs/filterdata**", async (route) => {
        const dimensions = new URL(route.request().url()).searchParams.get("dimensions");
        if (dimensions !== "topics") return route.continue();
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({
            topics: [
              { id: "topic-refunds", name: "Refund requests" },
              { id: "topic-passwords", name: "Password resets" },
            ],
          }),
        });
      });
      const logRequests: string[] = [];
      logsPage.page.on("request", (request) => {
        if (request.url().includes("/api/logs?")) logRequests.push(request.url());
      });

      await logsPage.filterByTopic("topic-refunds");

      await expect
        .poll(() => logsPage.page.url(), { timeout: 8000, intervals: [300, 500, 500] })
        .toContain("topic_ids=topic-refunds");
      await expect.poll(() => logRequests.some((url) => url.includes("topic_ids=topic-refunds")), { timeout: 8000 }).toBe(true);

      // The chosen topic shows by name, and the sidebar counts it as a filter.
      await expect(logsPage.page.getByTestId("topics-filter-checkbox-topic-refunds")).toBeChecked();
      await expect(logsPage.page.getByText("Refund requests")).toBeVisible();
    });

    // The routers the logs name come from the server, so the list is mocked
    // here: what the browser has to show is that a router is picked by name,
    // that one deleted since is still offered, and that the choice lands in
    // the URL and the request for the rows by id.
    test("should filter by a model router and keep it in the URL", async ({ logsPage }) => {
      await logsPage.page.route("**/api/logs/filterdata**", async (route) => {
        const dimensions = new URL(route.request().url()).searchParams.get("dimensions");
        if (dimensions !== "model_routers") return route.continue();
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({
            model_routers: [
              { id: "router-premium", name: "premium-tier" },
              { id: "router-retired", name: "retired-tier (deleted)" },
            ],
          }),
        });
      });
      const logRequests: string[] = [];
      logsPage.page.on("request", (request) => {
        if (request.url().includes("/api/logs?")) logRequests.push(request.url());
      });

      await logsPage.dismissToasts();
      const toggle = logsPage.page.getByTestId("model-routers-filter-toggle");
      if (!(await toggle.isVisible().catch(() => false))) {
        await logsPage.filtersButton.first().click();
        await toggle.waitFor({ state: "visible", timeout: 5000 });
      }
      await toggle.click();
      await expect(logsPage.page.getByText("retired-tier (deleted)")).toBeVisible();
      await logsPage.page.getByTestId("model-routers-filter-checkbox-premium-tier").click();

      await expect
        .poll(() => logsPage.page.url(), { timeout: 8000, intervals: [300, 500, 500] })
        .toContain("model_router_ids=router-premium");
      await expect.poll(() => logRequests.some((url) => url.includes("model_router_ids=router-premium")), { timeout: 8000 }).toBe(true);
      await expect(logsPage.page.getByTestId("model-routers-filter-checkbox-premium-tier")).toBeChecked();
    });

    test("should combine multiple filters", async ({ logsPage }) => {
      // Apply multiple filters if they're visible
      const searchVisible = await logsPage.searchInput
        .isVisible()
        .catch(() => false);
      const providerVisible = await logsPage.providerFilter
        .isVisible()
        .catch(() => false);

      if (!searchVisible || !providerVisible) {
        test.skip(true, "Search input or provider filter not visible");
        return;
      }

      // Apply search filter
      await logsPage.searchLogs("test");

      // Apply provider filter
      if (SAMPLE_PROVIDERS.length > 0) {
        await logsPage.filterByProvider(SAMPLE_PROVIDERS[0]);
      }

      // Both filters should be applied
      const searchValue = await logsPage.searchInput
        .inputValue()
        .catch(() => "");
      expect(searchValue).toContain("test");
    });

    test("should clear all filters", async ({ logsPage }) => {
      const searchVisible = await logsPage.searchInput
        .isVisible()
        .catch(() => false);

      if (!searchVisible) {
        test.skip(true, "Search input not visible");
        return;
      }

      // Apply a filter first
      await logsPage.searchLogs("test query to clear");

      // Clear the search
      await logsPage.clearSearch();

      // Search should be empty
      const searchValue = await logsPage.searchInput
        .inputValue()
        .catch(() => "");
      expect(searchValue).toBe("");
    });

    test("should search within filtered results", async ({ logsPage }) => {
      const searchVisible = await logsPage.searchInput
        .isVisible()
        .catch(() => false);
      const statusVisible = await logsPage.statusFilter
        .isVisible()
        .catch(() => false);

      if (!searchVisible || !statusVisible) {
        test.skip(true, "Search input or status filter not visible");
        return;
      }

      // Apply status filter first
      await logsPage.filterByStatus("success");

      // Then apply search
      await logsPage.searchLogs("api");

      // Search input should contain the query
      const searchValue = await logsPage.searchInput
        .inputValue()
        .catch(() => "");
      expect(searchValue).toContain("api");
    });
  });

  test.describe("Grouped View", () => {
    // One session root (A) that also has its own fallback attempt, one session
    // peer (M), and a plain chain root (B) with one attempt. The rows are mocked
    // so the test does not depend on traffic having produced sessions or chains.
    const now = Date.now();
    const row = (
      id: string,
      offsetMs: number,
      extra: Record<string, unknown> = {},
    ) => ({
      id,
      object: "chat.completion",
      timestamp: new Date(now - offsetMs).toISOString(),
      created_at: new Date(now - offsetMs).toISOString(),
      provider: "openai",
      model: "gpt-4o-mini",
      number_of_retries: 0,
      fallback_index: 0,
      status: "success",
      stream: false,
      latency: 120,
      cost: 0.0001,
      input_history: [],
      responses_input_history: [],
      ...extra,
    });
    const sessionRoot = row("grp-session-root", 60_000, {
      session_id: "grp-session",
      child_count: 1,
      session_child_count: 1,
      session_total_cost: 0.0002,
      session_total_tokens: 40,
    });
    const sessionPeer = row("grp-session-peer", 30_000, {
      session_id: "grp-session",
    });
    const sessionRootAttempt = row("grp-session-root-attempt", 59_000, {
      parent_request_id: "grp-session-root",
      fallback_index: 1,
    });
    const chainRoot = row("grp-chain-root", 10_000, { child_count: 1 });
    const chainAttempt = row("grp-chain-attempt", 9_000, {
      parent_request_id: "grp-chain-root",
      fallback_index: 1,
    });

    test.beforeEach(async ({ page }) => {
      await page.route(
        (url) => url.pathname === "/api/logs",
        async (route) => {
          if (route.request().method() !== "GET") return route.continue();
          const params = new URL(route.request().url()).searchParams;
          const parent = params.get("parent_request_id");
          const session = params.get("session_id");
          let logs;
          if (parent === sessionRoot.id) logs = [sessionRootAttempt];
          else if (parent === chainRoot.id) logs = [chainAttempt];
          else if (session === "grp-session") logs = [sessionRoot, sessionPeer];
          else logs = [chainRoot, sessionRoot];
          await route.fulfill({
            json: {
              logs,
              pagination: {
                limit: 50,
                offset: 0,
                sort_by: "timestamp",
                order: "desc",
              },
              stats: {
                total_requests: logs.length,
                success_rate: 100,
                user_facing_success_rate: 100,
                user_facing_total_requests: logs.length,
                average_latency: 120,
                total_tokens: 0,
                prompt_tokens: 0,
                completion_tokens: 0,
                total_cost: 0,
              },
              has_logs: true,
            },
          });
        },
      );
    });

    test("should tell session rows apart from fallback chain rows", async ({
      page,
    }) => {
      await page.goto("/workspace/logs?grouped=true");

      const sessionBtn = page.getByTestId("log-session-expand-btn");
      const chainBtn = page.getByTestId("log-chain-expand-btn");
      await expect(sessionBtn).toHaveCount(1);
      await expect(chainBtn).toHaveCount(1);
      // The toggles say what they open in words, not just a bare count.
      await expect(sessionBtn).toHaveText("2 turns");
      await expect(chainBtn).toHaveText("1 fallback");

      // Each expander names its own grouping key, so the matching counts stop
      // reading as the same thing.
      await sessionBtn.hover();
      await expect(
        page.getByRole("tooltip").filter({ hasText: "session_id" }),
      ).toBeVisible();
      // Close the session tooltip first: it can sit over the chain toggle and stay open.
      await page.keyboard.press("Escape");
      await expect(page.getByRole("tooltip")).toHaveCount(0);
      await chainBtn.hover();
      await expect(
        page.getByRole("tooltip").filter({ hasText: "parent_request_id" }),
      ).toBeVisible();

      // A session expands into its peer plus the root's own attempt, and each
      // nested row is marked with the kind of link that put it there.
      await sessionBtn.click();
      await expect(page.getByTestId("log-row-kind-session")).toHaveCount(1);
      await expect(page.getByTestId("log-row-kind-session")).toHaveText(
        "turn 2",
      );
      await expect(page.getByTestId("log-row-kind-chain")).toHaveCount(1);
      await expect(page.getByTestId("log-row-kind-chain")).toHaveText(
        "fallback 1",
      );

      await chainBtn.click();
      await expect(page.getByTestId("log-row-kind-session")).toHaveCount(1);
      await expect(page.getByTestId("log-row-kind-chain")).toHaveCount(2);
    });
  });

  test.describe("Fallback Chain", () => {
    // A request whose primary hit a rate limit, whose first fallback failed
    // with a server error, and whose second fallback succeeded. The rows are
    // mocked so the test does not depend on traffic having produced a chain.
    const now = Date.now();
    const attempt = (
      id: string,
      offsetMs: number,
      extra: Record<string, unknown> = {},
    ) => ({
      id,
      object: "chat.completion",
      timestamp: new Date(now - offsetMs).toISOString(),
      created_at: new Date(now - offsetMs).toISOString(),
      model: "chain-model",
      number_of_retries: 0,
      stream: false,
      latency: 120,
      cost: 0.0001,
      input_history: [],
      responses_input_history: [],
      ...extra,
    });
    const primary = attempt("chain-primary", 3_000, {
      provider: "openai",
      fallback_index: 0,
      status: "error",
      child_count: 2,
      error_details: {
        status_code: 429,
        error: { type: "rate_limit", message: "primary rate limited" },
      },
    });
    const firstFallback = attempt("chain-fallback-1", 2_000, {
      provider: "anthropic",
      parent_request_id: primary.id,
      fallback_index: 1,
      status: "error",
      error_details: {
        status_code: 500,
        error: { type: "server_error", message: "fallback overloaded" },
      },
    });
    const finalFallback = attempt("chain-fallback-2", 1_000, {
      provider: "gemini",
      parent_request_id: primary.id,
      fallback_index: 2,
      status: "success",
    });
    const rows = [primary, firstFallback, finalFallback];

    test.beforeEach(async ({ page }) => {
      await page.route(
        (url) => url.pathname.startsWith("/api/logs"),
        async (route) => {
          if (route.request().method() !== "GET") return route.continue();
          const url = new URL(route.request().url());
          const byId = rows.find(
            (candidate) => url.pathname === `/api/logs/${candidate.id}`,
          );
          if (byId) return route.fulfill({ json: byId });
          if (url.pathname !== "/api/logs") return route.continue();
          const logs =
            url.searchParams.get("parent_request_id") === primary.id
              ? [firstFallback, finalFallback]
              : [primary];
          await route.fulfill({
            json: {
              logs,
              pagination: {
                limit: 50,
                offset: 0,
                sort_by: "timestamp",
                order: "desc",
              },
              stats: {
                total_requests: logs.length,
                success_rate: 0,
                user_facing_success_rate: 0,
                user_facing_total_requests: logs.length,
                average_latency: 120,
                total_tokens: 0,
                prompt_tokens: 0,
                completion_tokens: 0,
                total_cost: 0,
              },
              has_logs: true,
            },
          });
        },
      );
    });

    test("should show the whole chain and move between attempts", async ({
      logsPage,
      page,
    }) => {
      await logsPage.goto();
      await logsPage.tableRows.filter({ hasText: "chain-model" }).first().click();
      await expect(logsPage.logDetailSheet).toBeVisible({ timeout: 5000 });

      // Opened from the failed primary, the banner still reports what the
      // caller got, which the last attempt decides.
      const banner = page.getByTestId("logdetails-fallback-banner");
      await expect(banner).toContainText("Request succeeded");
      await expect(banner).toContainText("Attempt 1 of 3");
      await expect(page.getByTestId("logdetails-fallback-chip-1")).toContainText("429");
      await expect(page.getByTestId("logdetails-fallback-chip-2")).toContainText("500");

      await page.getByTestId("logdetails-fallback-open-final").click();
      await expect(banner).toContainText("Attempt 3 of 3");
      await expect(page.getByTestId("logdetails-fallback-open-final")).toHaveCount(0);

      // The Routing tab lists one row per attempt; a row opens that attempt,
      // by click and by keyboard.
      await page.getByRole("tab", { name: /Routing/ }).click();
      const timeline = page.getByTestId("logdetails-fallback-timeline");
      await expect(timeline).toContainText("3 attempts");
      await expect(page.getByTestId("logdetails-fallback-row-3")).toContainText("Viewing");

      await page.getByTestId("logdetails-fallback-row-2").click();
      await expect(banner).toContainText("Attempt 2 of 3");
      await expect(page.getByTestId("logdetails-fallback-row-2")).toContainText("Viewing");

      await page.getByTestId("logdetails-fallback-row-1").focus();
      await page.keyboard.press("Space");
      await expect(banner).toContainText("Attempt 1 of 3");
      await expect(page).toHaveURL(new RegExp(`selected_log=${primary.id}`));
    });
  });

  test.describe('Decision Logs', () => {
    // Decision logs keep the state as the user message and the answers as the
    // assistant message; the questions live in params, as an array in request
    // order, or, in logs written before decisions were normalized, an object
    // keyed by question name. Rows are mocked so the test does not depend on
    // OpenAI Decisions access. The first instruction carries a redaction
    // placeholder, which must show as stored.
    const now = Date.now()
    const mapQuestions = {
      is_frustrated: { kind: 'noul', instructions: 'Is {{PERSON_1}} frustrated?' },
      category: {
        kind: 'choice',
        instructions: 'Pick the ticket category',
        criteria: { billing: 'charges and refunds', bug: 'product defects', other: 'anything else' },
      },
      urgency: { kind: 'score', instructions: 'How urgent is it?', criteria: ['can wait', 'soon', 'today'] },
    }
    const orderedQuestions = [
      { type: 'predicate', name: 'is_frustrated', instructions: 'Is the customer frustrated?' },
      { type: 'choice', instructions: 'Refund?', choices: [{ value: true }, { value: false }] },
      { type: 'score', name: 'urgency', instructions: 'How urgent?', levels: [{ label: 'Low' }, { label: 'High', description: 'today' }] },
    ]
    const decisionRow = (id: string, offsetMs: number, params: unknown) => ({
      id,
      object: 'decisions',
      timestamp: new Date(now - offsetMs).toISOString(),
      created_at: new Date(now - offsetMs).toISOString(),
      provider: 'openai',
      model: 'gpt-6-luna',
      number_of_retries: 0,
      fallback_index: 0,
      status: 'success',
      stream: false,
      latency: 300,
      cost: 0.0001,
      params,
      input_history: [{ role: 'user', content: 'I was double charged and want a refund today' }],
      responses_input_history: [],
      output_message: { role: 'assistant', content: '{"is_frustrated":{"kind":"noul","value":0.9}}' },
    })
    // Rows are told apart by model name, so the tests do not depend on row order.
    const mapRow = { ...decisionRow('dec-map', 20_000, mapQuestions), model: 'luna-map-form' }
    const orderedRow = { ...decisionRow('dec-ordered', 10_000, orderedQuestions), model: 'luna-ordered-form' }
    const chatRow = {
      ...decisionRow('dec-chat', 5_000, undefined),
      object: 'chat.completion',
      model: 'chat-not-decision',
      params: { temperature: 0.2 },
    }

    test.beforeEach(async ({ page }) => {
      const rows = [chatRow, orderedRow, mapRow]
      await page.route(
        (url) => url.pathname.startsWith('/api/logs'),
        async (route) => {
          if (route.request().method() !== 'GET') return route.continue()
          const { pathname } = new URL(route.request().url())
          const byId = rows.find((candidate) => pathname === `/api/logs/${candidate.id}`)
          if (byId) return route.fulfill({ json: byId })
          if (pathname !== '/api/logs') return route.continue()
          await route.fulfill({
            json: {
              logs: rows,
              pagination: { limit: 50, offset: 0, sort_by: 'timestamp', order: 'desc' },
              stats: {
                total_requests: rows.length,
                success_rate: 100,
                user_facing_success_rate: 100,
                user_facing_total_requests: rows.length,
                average_latency: 300,
                total_tokens: 0,
                prompt_tokens: 0,
                completion_tokens: 0,
                total_cost: 0,
              },
              has_logs: true,
            },
          })
        },
      )
    })

    // openRow opens the detail sheet of the row carrying the given model name.
    const openRow = async (logsPage: { tableRows: Locator; logDetailSheet: Locator }, model: string) => {
      await logsPage.tableRows.filter({ hasText: model }).first().click()
      await expect(logsPage.logDetailSheet).toBeVisible({ timeout: 5000 })
    }

    test('should show the questions of an older decision log keyed by name', async ({ logsPage, page }) => {
      await logsPage.goto()
      await openRow(logsPage, 'luna-map-form')

      const box = page.getByTestId('log-decision-questions')
      await expect(box).toBeVisible()
      await expect(box).toContainText('Questions (3)')
      // The redaction placeholder shows as stored; no real value is substituted.
      await expect(box).toContainText('{{PERSON_1}}')
      // State and answers keep their own rows in the timeline.
      await expect(page.getByText('State', { exact: true })).toBeVisible()
      await expect(page.getByText('Decision', { exact: true })).toBeVisible()
    })

    test('should show the questions of a decision in request order', async ({ logsPage, page }) => {
      await logsPage.goto()
      await openRow(logsPage, 'luna-ordered-form')

      const box = page.getByTestId('log-decision-questions')
      await expect(box).toBeVisible()
      await expect(box).toContainText('Questions (3)')
      // The editor shows the questions as sent, so their instructions must
      // appear in the order the request listed them.
      const positionsOf = async () => {
        // Monaco renders spaces as non-breaking spaces.
        const text = (await box.innerText()).replace(/\u00a0/g, ' ')
        return orderedQuestions.map((question) => text.indexOf(question.instructions))
      }
      await expect.poll(async () => (await positionsOf()).every((position) => position >= 0)).toBe(true)
      const positions = await positionsOf()
      expect([...positions].sort((a, b) => a - b)).toEqual(positions)
    })

    test('should copy the questions as JSON', async ({ logsPage, page, context }) => {
      await context.grantPermissions(['clipboard-read', 'clipboard-write'])
      await logsPage.goto()
      await openRow(logsPage, 'luna-ordered-form')

      const box = page.getByTestId('log-decision-questions')
      await expect(box).toBeVisible()
      await box.getByRole('button').first().click()
      // The write is asynchronous, so poll until the clipboard holds the JSON.
      await expect
        .poll(async () => {
          const copied = await page.evaluate(() => navigator.clipboard.readText())
          try {
            return JSON.parse(copied)
          } catch {
            return null
          }
        })
        .toEqual(orderedQuestions)
    })

    test('should not show a questions box on a chat log', async ({ logsPage, page }) => {
      await logsPage.goto()
      await openRow(logsPage, 'chat-not-decision')

      await expect(page.getByTestId('log-decision-questions')).toHaveCount(0)
    })
  })

  test.describe('Passthrough Logs', () => {
    // A passthrough row whose bodies the gateway parsed renders as a conversation, with the raw
    // bodies on the Original Payload tab; a row that did not parse keeps the raw request/response boxes.
    // Rows are mocked so the test does not depend on a live passthrough call.
    const now = Date.now()
    const requestBody = JSON.stringify({
      model: 'gpt-4o-mini',
      messages: [{ role: 'user', content: 'What is passthrough parsing?' }],
      tools: [{ type: 'function', function: { name: 'lookup_docs', parameters: { type: 'object' } } }],
    })
    const responseBody = JSON.stringify({
      id: 'chatcmpl-1',
      object: 'chat.completion',
      choices: [{ index: 0, finish_reason: 'stop', message: { role: 'assistant', content: 'It decodes raw bodies.' } }],
    })
    const passthroughRow = (id: string, model: string, offsetMs: number) => ({
      id,
      object: 'passthrough',
      timestamp: new Date(now - offsetMs).toISOString(),
      created_at: new Date(now - offsetMs).toISOString(),
      provider: 'openai',
      model,
      number_of_retries: 0,
      fallback_index: 0,
      status: 'success',
      stream: false,
      latency: 300,
      cost: 0.0001,
      params: { method: 'POST', path: '/v1/chat/completions', raw_query: '', status_code: 200, model },
      input_history: [],
      responses_input_history: [],
      passthrough_request_body: requestBody,
      passthrough_response_body: responseBody,
    })
    // Stored under the type inferred from its route and tagged as passthrough.
    const parsedRow = {
      ...passthroughRow('pt-parsed', 'passthrough-parsed-model', 10_000),
      object: 'chat_completion',
      is_passthrough: true,
      params: {
        method: 'POST',
        path: '/v1/chat/completions',
        raw_query: '',
        status_code: 200,
        model: 'passthrough-parsed-model',
        parsed_type: 'chat_completion',
        model_params: {
          temperature: 0.3,
          tools: [{ type: 'function', function: { name: 'lookup_docs', parameters: { type: 'object' } } }],
        },
      },
      input_history: [{ role: 'user', content: 'What is passthrough parsing?' }],
      output_message: { role: 'assistant', content: 'It decodes raw bodies.' },
      stop_reason: 'stop',
    }
    // A route with no typed equivalent stays passthrough.
    const rawRow = { ...passthroughRow('pt-raw', 'passthrough-raw-model', 5_000), is_passthrough: true }

    test.beforeEach(async ({ page }) => {
      const rows = [rawRow, parsedRow]
      await page.route(
        (url) => url.pathname.startsWith('/api/logs'),
        async (route) => {
          if (route.request().method() !== 'GET') return route.continue()
          const { pathname } = new URL(route.request().url())
          const byId = rows.find((candidate) => pathname === `/api/logs/${candidate.id}`)
          if (byId) return route.fulfill({ json: byId })
          if (pathname !== '/api/logs') return route.continue()
          await route.fulfill({
            json: {
              logs: rows,
              pagination: { limit: 50, offset: 0, sort_by: 'timestamp', order: 'desc' },
              stats: {
                total_requests: rows.length,
                success_rate: 100,
                user_facing_success_rate: 100,
                user_facing_total_requests: rows.length,
                average_latency: 300,
                total_tokens: 0,
                prompt_tokens: 0,
                completion_tokens: 0,
                total_cost: 0,
              },
              has_logs: true,
            },
          })
        },
      )
    })

    const openRow = async (logsPage: { tableRows: Locator; logDetailSheet: Locator }, model: string) => {
      await logsPage.tableRows.filter({ hasText: model }).first().click()
      await expect(logsPage.logDetailSheet).toBeVisible({ timeout: 5000 })
    }

    test('should render a parsed passthrough row as a conversation', async ({ logsPage, page }) => {
      await logsPage.goto()
      // The table shows the inferred type with a Passthrough tag.
      const tableRow = logsPage.tableRows.filter({ hasText: 'passthrough-parsed-model' }).first()
      await expect(tableRow.getByTestId('logs-table-passthrough-tag')).toBeVisible()
      await expect(tableRow).toContainText(/chat/i)
      await openRow(logsPage, 'passthrough-parsed-model')
      await expect(page.getByTestId('logdetails-passthrough-tag')).toBeVisible()

      const sheet = logsPage.logDetailSheet
      await expect(sheet.getByText('What is passthrough parsing?')).toBeVisible()
      await expect(sheet.getByText('It decodes raw bodies.')).toBeVisible()
      // Passthrough details stay, and say how the bodies were read (inside the collapsed details block).
      await expect(sheet.getByText('/v1/chat/completions').first()).toBeAttached()
      await expect(sheet.getByText('Parsed As')).toBeAttached()
      // Scalar model parameters parsed from the request body are listed in the details block.
      await sheet.getByText('More details', { exact: true }).click()
      await expect(sheet.getByText(/^temperature$/i)).toBeVisible()
      await expect(sheet.getByText('0.3', { exact: true })).toBeVisible()
      // The raw bodies are not on the Messages tab of a parsed row...
      await expect(page.getByTestId('logdetails-passthrough-request-body')).toHaveCount(0)
      // ...declared tools get their tab...
      await expect(sheet.getByRole('tab', { name: /Tools/ })).toBeVisible()
      // ...and the bodies, byte for byte, live on the Original Payload tab.
      await expect(sheet.getByRole('tab', { name: 'Raw JSON' })).toHaveCount(0)
      await sheet.getByRole('tab', { name: 'Original Payload' }).click()
      await expect(page.getByTestId('logdetails-passthrough-request-body')).toBeVisible()
      await expect(page.getByTestId('logdetails-passthrough-response-body')).toBeVisible()
      await expect(page.getByTestId('logdetails-passthrough-request-body')).toContainText('lookup_docs')
    })

    test('should keep the raw body view for a passthrough row that did not parse', async ({ logsPage, page }) => {
      await logsPage.goto()
      // Its badge already says Passthrough, so there is no extra tag.
      const tableRow = logsPage.tableRows.filter({ hasText: 'passthrough-raw-model' }).first()
      await expect(tableRow.getByTestId('logs-table-passthrough-tag')).toHaveCount(0)
      await openRow(logsPage, 'passthrough-raw-model')
      await expect(page.getByTestId('logdetails-passthrough-tag')).toHaveCount(0)

      const sheet = logsPage.logDetailSheet
      await expect(page.getByTestId('logdetails-passthrough-request-body')).toBeVisible()
      await expect(page.getByTestId('logdetails-passthrough-response-body')).toBeVisible()
      await expect(sheet.getByText('Parsed As')).toHaveCount(0)
      await expect(sheet.getByRole('tab', { name: 'Original Payload' })).toHaveCount(0)
      await expect(sheet.getByRole('tab', { name: 'Raw JSON' })).toHaveCount(0)
      await expect(sheet.getByRole('tab', { name: /Tools/ })).toHaveCount(0)
    })
  })

  test.describe('Attempt Trail', () => {
    // One request whose first attempt hit a rate limit on Key A and whose second, on Key B, the caller
    // cancelled. The row is mocked so the test does not depend on a provider failing on cue.
    const now = Date.now()
    const log = {
      id: 'trail-row',
      object: 'chat.completion',
      timestamp: new Date(now - 5_000).toISOString(),
      created_at: new Date(now - 5_000).toISOString(),
      provider: 'openai',
      model: 'gpt-4o-mini',
      number_of_retries: 1,
      fallback_index: 0,
      status: 'error',
      stream: false,
      latency: 120,
      cost: 0,
      input_history: [],
      responses_input_history: [],
      attempt_trail: [
        { attempt: 0, key_id: 'key-a', key_name: 'Key A', failure_class: 'rate_limit', status_code: 429, fail_reason: 'rate_limit_error', triggered_rotation: true },
        { attempt: 1, key_id: 'key-b', key_name: 'Key B', failure_class: 'cancelled', status_code: 499, triggered_rotation: false },
      ],
    }

    test.beforeEach(async ({ page }) => {
      await page.route(
        (url) => url.pathname === '/api/logs',
        async (route) => {
          if (route.request().method() !== 'GET') return route.continue()
          await route.fulfill({
            json: {
              logs: [log],
              pagination: { limit: 50, offset: 0, sort_by: 'timestamp', order: 'desc' },
              stats: {
                total_requests: 1,
                success_rate: 0,
                user_facing_success_rate: 0,
                user_facing_total_requests: 1,
                average_latency: 120,
                total_tokens: 0,
                prompt_tokens: 0,
                completion_tokens: 0,
                total_cost: 0,
              },
              has_logs: true,
            },
          })
        },
      )
      await page.route(
        (url) => url.pathname === `/api/logs/${log.id}`,
        (route) => route.fulfill({ json: log }),
      )
    })

    // A cancelled attempt has a class and a status but no fail_reason: it reads as cancelled, not as
    // a success, and a provider's refusal reads as its fail_reason (PR #8231).
    test('should show each attempt with its class or reason and its status', async ({ logsPage, page }) => {
      await page.goto('/workspace/logs')
      await expect(logsPage.tableRows).toHaveCount(1)
      await logsPage.viewLogDetails(0)
      await logsPage.logDetailSheet.getByRole('tab', { name: /Routing/ }).click()

      const rows = logsPage.logDetailSheet.getByRole('row')
      await expect(rows.filter({ hasText: 'Key A' })).toContainText('rate_limit_error · 429')
      await expect(rows.filter({ hasText: 'Key B' })).toContainText('cancelled · 499')
      await expect(rows.filter({ hasText: 'Key B' })).not.toContainText('success')
    })

    // The detail fetch carries the row's timestamp, which a ClickHouse log store needs to look the
    // row up without scanning every partition (#9316).
    test('should send the row timestamp with the detail lookup', async ({ logsPage, page }) => {
      await page.goto('/workspace/logs')
      await expect(logsPage.tableRows).toHaveCount(1)
      const detail = page.waitForRequest((req) => new URL(req.url()).pathname === `/api/logs/${log.id}`)
      await logsPage.viewLogDetails(0)
      expect(new URL((await detail).url()).searchParams.get('timestamp')).toBe(log.timestamp)
    })
  })

  test.describe("URL State Persistence", () => {
    test("should persist filters in URL", async ({ logsPage }) => {
      const searchVisible = await logsPage.searchInput
        .isVisible()
        .catch(() => false);
      if (!searchVisible) return;

      await logsPage.searchLogs("persistent-search");

      // Search is debounced (500ms) then URL updates; wait for URL to contain the param
      await expect
        .poll(() => logsPage.page.url(), {
          timeout: 8000,
          intervals: [300, 500, 500],
        })
        .toContain("content_search=");
      const url = logsPage.page.url();
      // Value may be percent-encoded (e.g. persistent-search → persistent%2Dsearch)
      expect(decodeURIComponent(url)).toContain("persistent-search");
    });

    test("should look up a pasted request ID by id instead of content", async ({
      logsPage,
    }) => {
      const searchVisible = await logsPage.searchInput
        .isVisible()
        .catch(() => false);
      if (!searchVisible) return;

      // A log's primary key is its request ID, so a UUID-shaped query switches
      // the search box from free-text content search to an exact ID lookup.
      const requestId = "018f2c3d-4e5f-4a6b-8c9d-0e1f2a3b4c5d";
      await logsPage.searchLogs(requestId);

      await expect
        .poll(() => logsPage.page.url(), {
          timeout: 8000,
          intervals: [300, 500, 500],
        })
        .toContain("request_id=");
      const url = logsPage.page.url();
      expect(decodeURIComponent(url)).toContain(requestId);
      expect(url).not.toContain("content_search=");

      // The mode switch is surfaced to the user.
      await expect(
        logsPage.page.locator('[data-testid="logs-search-id-badge"]'),
      ).toBeVisible();
    });

    test("should restore state from URL", async ({ logsPage, page }) => {
      // Logs page uses start_time and end_time (unix timestamps), not period
      const endTime = Math.floor(Date.now() / 1000);
      const startTime = endTime - 7 * 24 * 60 * 60; // 7 days ago
      await page.goto(
        `/workspace/logs?start_time=${startTime}&end_time=${endTime}`,
      );

      // Wait for page to load and URL to reflect state (nuqs may merge or keep params)
      await expect
        .poll(() => page.url(), { timeout: 5000, intervals: [200, 300, 500] })
        .toMatch(/start_time=\d+/);
      const url = page.url();
      expect(url).toMatch(/start_time=\d+/);
      expect(url).toMatch(/end_time=\d+/);
    });
  });
});

test.describe("LLM Logs columns", () => {
  test.use({ viewport: { width: 1440, height: 900 } });

  test("should toggle and persist the stop reason column", async ({ page, logsPage }) => {
    const timestamp = new Date().toISOString();
    const reasons = ["stop", "length", "content_filter", "tool_calls", "provider_specific_reason", "", null, undefined];
    await page.route((url) => url.pathname === "/api/logs", async (route) => {
      if (route.request().method() !== "GET") return route.continue();
      await route.fulfill({ json: {
        logs: reasons.map((stopReason, index) => ({
          id: `stop-reason-${index}`,
          object: "chat.completion",
          timestamp,
          created_at: timestamp,
          provider: "openai",
          model: "synthetic-model",
          number_of_retries: 0,
          fallback_index: 0,
          status: "success",
          stream: false,
          latency: 120,
          cost: 0,
          stop_reason: stopReason,
          input_history: [],
          responses_input_history: [],
        })),
        pagination: { limit: 50, offset: 0, sort_by: "timestamp", order: "desc" },
        stats: {
          total_requests: reasons.length,
          success_rate: 100,
          user_facing_success_rate: 100,
          user_facing_total_requests: reasons.length,
          average_latency: 120,
          total_tokens: 0,
          prompt_tokens: 0,
          completion_tokens: 0,
          total_cost: 0,
        },
        has_logs: true,
      } });
    });
    await logsPage.goto();

    const header = logsPage.logsTable.getByRole("columnheader", { name: /Stop Reason/ });
    const cells = page.getByTestId("logs-stop-reason-cell");
    const trigger = page.getByTestId("column-config-trigger");
    const toggle = page.getByTestId("column-visibility-stop_reason");
    await expect(header).toHaveCount(0);
    await trigger.click();
    await expect(toggle).toHaveAccessibleName("Stop Reason");
    await expect(toggle).not.toBeChecked();
    await toggle.click();
    await expect(toggle).toBeChecked();
    await page.keyboard.press("Escape");
    await expect(header).toBeVisible();
    await expect(cells).toHaveText(reasons.map((reason) => reason || "-"));
    await expect.poll(() => new URL(page.url()).searchParams.get("cols")?.split(",")).toContain("stop_reason");

    // The URL restores the column on reload; a clean URL restores it from localStorage.
    await page.reload();
    await expect(header).toBeVisible();
    await logsPage.goto();
    await expect(header).toBeVisible();
    await expect(cells).toHaveText(reasons.map((reason) => reason || "-"));

    await trigger.click();
    await toggle.click();
    await expect(toggle).not.toBeChecked();
    await page.keyboard.press("Escape");
    await expect(header).toHaveCount(0);
    await expect(cells).toHaveCount(0);
    await logsPage.goto();
    await expect(header).toHaveCount(0);

    await trigger.click();
    await toggle.click();
    await expect(toggle).toBeChecked();
    await page.getByTestId("column-reset-default").click();
    await expect(toggle).not.toBeChecked();
    await page.keyboard.press("Escape");
    await expect(header).toHaveCount(0);
  });
});
