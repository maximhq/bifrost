import { Locator, Page, expect } from "@playwright/test";
import { BasePage } from "../../../core/pages/base.page";
import { waitForNetworkIdle } from "../../../core/utils/test-helpers";

export interface PluginConfig {
  name: string;
  path?: string;
  type?: string;
  enabled?: boolean;
  config?: Record<string, any>;
}

export class PluginsPage extends BasePage {
  readonly sidebar: Locator;
  readonly table: Locator; // Alias for sidebar (plugins page doesn't have a traditional table)
  readonly pluginList: Locator;
  readonly createBtn: Locator;
  readonly sheet: Locator;
  readonly nameInput: Locator;
  readonly pathInput: Locator;
  readonly enabledToggle: Locator;
  readonly saveBtn: Locator;
  readonly cancelBtn: Locator;

  constructor(page: Page) {
    super(page);
    // Plugins page has a sidebar with plugin buttons, not a table
    // The sidebar contains the "Plugins" label and plugin list
    this.sidebar = page
      .locator("div")
      .filter({ hasText: /^Plugins$/ })
      .locator("..")
      .first();
    this.table = this.sidebar; // Alias for backward compatibility
    this.pluginList = page
      .locator('button[type="button"]')
      .filter({ has: page.locator("svg.lucide-puzzle") });
    // Empty state shows "Install New Plugin"; once a plugin exists the sidebar shows "Add Plugin".
    this.createBtn = page
      .getByTestId("plugins-button-install-new")
      .or(page.getByTestId("plugins-create-button"));
    this.sheet = page.locator('[role="dialog"]');
    this.nameInput = page
      .getByLabel(/Name/i)
      .or(page.locator('input[name="name"]'));
    this.pathInput = page
      .getByLabel(/Path/i)
      .or(page.locator('input[name="path"]'));
    this.enabledToggle = page.locator('button[role="switch"]');
    this.saveBtn = page
      .getByRole("button", { name: /Install Plugin/i })
      .or(page.getByRole("button", { name: /Update Plugin/i }));
    this.cancelBtn = page.getByRole("button", { name: /Cancel/i }).filter({
      hasNot: page.locator("svg.lucide-trash-2"),
    });
  }

  /**
   * Navigate to the plugins page
   */
  async goto(): Promise<void> {
    await this.page.goto("/workspace/plugins");
    await waitForNetworkIdle(this.page);
    // Wait for create button or empty state to be visible (indicates page loaded).
    // Use .first() so the locator resolves to one element when both are visible (strict mode).
    await this.page
      .getByTestId("plugins-create-button")
      .or(this.page.getByTestId("plugins-empty-state"))
      .first()
      .waitFor({ state: "visible", timeout: 10000 });
    // Ensure sheet is closed (in case it was left open from previous test)
    await this.ensureSheetClosed();
  }

  /**
   * Ensure the plugin sheet is closed
   */
  async ensureSheetClosed(): Promise<void> {
    const isVisible = await this.sheet.isVisible().catch(() => false);
    if (isVisible) {
      // Try clicking cancel button first
      const cancelVisible = await this.cancelBtn.isVisible().catch(() => false);
      if (cancelVisible) {
        await this.cancelBtn.click();
        // Wait for sheet to close after cancel click
        await expect(this.sheet)
          .not.toBeVisible({ timeout: 5000 })
          .catch(() => {});
      }

      // Double-check: if still visible, try Escape key
      const stillVisible = await this.sheet.isVisible().catch(() => false);
      if (stillVisible) {
        await this.page.keyboard.press("Escape");
        // Wait for sheet to close after Escape
        await expect(this.sheet)
          .not.toBeVisible({ timeout: 5000 })
          .catch(() => {});
      }

      // Final check: wait for sheet to be detached or not visible
      await this.page
        .waitForFunction(
          () => {
            const sheet = document.querySelector('[role="dialog"]');
            return !sheet || window.getComputedStyle(sheet).display === "none";
          },
          { timeout: 3000 },
        )
        .catch(() => {});
    }
  }

  /**
   * Get plugin button locator by name (plugins are shown as buttons in sidebar)
   */
  getPluginButton(name: string): Locator {
    // Find button that contains the plugin name and has a Puzzle icon
    return this.page
      .locator('button[type="button"]')
      .filter({ hasText: name })
      .filter({ has: this.page.locator("svg.lucide-puzzle") })
      .first();
  }

  /**
   * Check if a plugin exists in the sidebar
   */
  async pluginExists(name: string): Promise<boolean> {
    return (await this.getPluginButton(name).count()) > 0;
  }

  /**
   * Get the count of plugins in the sidebar
   */
  async getPluginCount(): Promise<number> {
    // Check if it's empty state (no plugin list, only empty state is shown)
    const emptyState = this.page.getByTestId("plugins-empty-state");
    const isEmptyVisible = await emptyState.isVisible().catch(() => false);
    if (isEmptyVisible) {
      return 0;
    }

    const buttons = this.page.getByTestId("plugin-list-item");
    const count = await buttons.count();

    return count;
  }

  /**
   * Create a new plugin.
   * Returns true if the plugin was created successfully, false if the backend rejected it (e.g. .so load failure).
   */
  async createPlugin(config: PluginConfig): Promise<boolean> {
    await this.dismissToasts();
    // Ensure sheet is closed before starting
    await this.ensureSheetClosed();

    await this.createBtn.waitFor({ state: "visible" });
    await this.createBtn.click();
    await expect(this.sheet).toBeVisible({ timeout: 5000 });
    await this.waitForSheetAnimation();

    // Scope inputs to the dialog sheet to avoid matching background form inputs
    // (PluginsView shows existing plugin form in background with same field names)
    const sheetNameInput = this.sheet.getByRole("textbox", {
      name: /Plugin Name/i,
    });
    const sheetPathInput = this.sheet.getByRole("textbox", {
      name: /Plugin Path/i,
    });

    // Fill name (required)
    await sheetNameInput.waitFor({ state: "visible" });
    await sheetNameInput.fill(config.name);

    // Fill path (required) - use the path from config
    await sheetPathInput.waitFor({ state: "visible" });
    const pluginPath = config.path || "/tmp/bifrost-test-plugin.so";
    await sheetPathInput.fill(pluginPath);

    // Note: enabled state is set to true by default when creating,
    // and can't be changed during creation (only during edit)

    // Save
    await this.saveBtn.waitFor({ state: "visible" });
    await this.saveBtn.click();

    // Wait for either a success toast or an error toast (backend may fail to load .so)
    const successToast = this.getToast("success");
    const errorToast = this.getToast("error");
    await successToast
      .or(errorToast)
      .waitFor({ state: "visible", timeout: 15000 });

    const hasError = await errorToast.isVisible().catch(() => false);
    if (hasError) {
      // Backend rejected plugin creation (e.g. failed to load .so)
      console.warn(
        `[Plugin] Backend error on create "${config.name}" — plugin was not created`,
      );
      await this.dismissToasts();
      // Sheet may stay open on error — close it manually
      await this.ensureSheetClosed();
      await waitForNetworkIdle(this.page);
      return false;
    }

    await this.dismissToasts();

    // Wait for sheet to close with multiple checks
    await expect(this.sheet).not.toBeVisible({ timeout: 10000 });
    await this.ensureSheetClosed(); // Double-check it's closed
    await waitForNetworkIdle(this.page);
    return true;
  }

  /**
   * Edit an existing plugin
   * Note: Name cannot be changed after creation (it's read-only in edit mode)
   * Only enabled state, path, and config can be updated
   */
  async editPlugin(
    name: string,
    updates: Partial<PluginConfig>,
  ): Promise<void> {
    await this.dismissToasts();
    // Ensure sheet is closed before starting
    await this.ensureSheetClosed();

    // Click on the plugin button to select it (this opens the edit view)
    const pluginBtn = this.getPluginButton(name);
    await pluginBtn.waitFor({ state: "visible" });
    await pluginBtn.click();

    // Wait for the plugin details view to load
    await waitForNetworkIdle(this.page);

    // The form is in PluginsView - wait for it to be visible
    const form = this.page.locator("form");
    await form.waitFor({ state: "visible", timeout: 5000 });

    // Update enabled state if provided
    if (updates.enabled !== undefined) {
      const toggle = this.page.locator('button[role="switch"]').first();
      await toggle.waitFor({ state: "visible" });
      const isChecked = (await toggle.getAttribute("data-state")) === "checked";
      if (isChecked !== updates.enabled) {
        await toggle.click();
      }
    }

    // Update path if provided
    if (updates.path) {
      const pathInput = this.page
        .getByLabel(/Path/i)
        .or(this.page.locator('input[name="path"]'));
      await pathInput.waitFor({ state: "visible" });
      await pathInput.clear();
      await pathInput.fill(updates.path);
    }

    // Wait for Save Changes button to be enabled (form.isDirty must be true)
    const saveBtn = this.page.getByRole("button", { name: /Save Changes/i });
    await expect(saveBtn).toBeEnabled({ timeout: 5000 });
    await saveBtn.click();

    await this.waitForSuccessToast();
    await this.dismissToasts();
    await waitForNetworkIdle(this.page);
    // Ensure sheet is closed after edit
    await this.ensureSheetClosed();
  }

  /**
   * Delete a plugin
   */
  async deletePlugin(name: string): Promise<void> {
    await this.dismissToasts();
    // Ensure sheet is closed before starting
    await this.ensureSheetClosed();

    // Click on the plugin button to select it (this opens the details view)
    const pluginBtn = this.getPluginButton(name);
    await pluginBtn.waitFor({ state: "visible" });
    await pluginBtn.click();

    // Wait for the plugin details view to load
    await waitForNetworkIdle(this.page);

    // Find delete button in the PluginsView (has Trash2Icon)
    const deleteBtn = this.page.getByRole("button", { name: /Delete Plugin/i });
    await deleteBtn.waitFor({ state: "visible" });
    await deleteBtn.click();

    // Wait for the AlertDialog confirmation to appear (uses role="alertdialog")
    const alertDialog = this.page.locator('[role="alertdialog"]');
    await alertDialog.waitFor({ state: "visible", timeout: 5000 });

    // Click the confirm Delete button inside the AlertDialog
    const confirmBtn = alertDialog.getByRole("button", { name: /^Delete$/i });
    await confirmBtn.waitFor({ state: "visible" });
    await confirmBtn.click();

    await this.waitForSuccessToast("deleted");
    await this.dismissToasts();
    await waitForNetworkIdle(this.page);
    // Ensure sheet is closed after delete
    await this.ensureSheetClosed();
  }

  /**
   * Toggle plugin enabled state
   */
  async togglePluginEnabled(name: string): Promise<void> {
    await this.dismissToasts();
    // Ensure sheet is closed before starting
    await this.ensureSheetClosed();

    // Click on the plugin button to select it (this opens the details view)
    const pluginBtn = this.getPluginButton(name);
    await pluginBtn.waitFor({ state: "visible" });
    await pluginBtn.click();

    // Wait for the plugin details view to load
    await waitForNetworkIdle(this.page);

    // Find toggle switch in the PluginsView form
    const toggle = this.page.locator('button[role="switch"]').first();
    await toggle.waitFor({ state: "visible" });
    await toggle.click();

    // Wait for the Save Changes button to become enabled (form.isDirty must be true)
    const saveBtn = this.page.getByRole("button", { name: /Save Changes/i });
    await expect(saveBtn).toBeEnabled({ timeout: 5000 });
    await saveBtn.click();

    await this.waitForSuccessToast();
    await this.dismissToasts();
    await waitForNetworkIdle(this.page);
    // Ensure sheet is closed after toggle
    await this.ensureSheetClosed();
  }

  /**
   * Get plugin enabled state
   */
  async getPluginEnabledState(name: string): Promise<boolean> {
    // Ensure sheet is closed before starting
    await this.ensureSheetClosed();

    // Click on the plugin button to select it
    const pluginBtn = this.getPluginButton(name);
    await pluginBtn.waitFor({ state: "visible" });
    await pluginBtn.click();

    // Wait for the plugin details view to load
    await waitForNetworkIdle(this.page);

    // Find toggle switch in the PluginsView form
    const toggle = this.page.locator('button[role="switch"]').first();
    let result = false;
    if ((await toggle.count()) > 0) {
      const dataState = await toggle.getAttribute("data-state");
      result = dataState === "checked";
    }
    await this.ensureSheetClosed();
    return result;
  }

  /**
   * Open the install sheet and pick the Starlark plugin type
   */
  async openStarlarkInstallSheet(name: string): Promise<void> {
    await this.dismissToasts();
    await this.ensureSheetClosed();
    await this.createBtn.click();
    await expect(this.sheet).toBeVisible({ timeout: 5000 });
    await this.waitForSheetAnimation();
    await this.sheet.getByRole("textbox", { name: /Plugin Name/i }).fill(name);
    await this.sheet.getByTestId("plugin-type-select").click();
    await this.page.getByTestId("plugin-type-option-starlark").click();
    await expect(this.sheet.getByTestId("plugin-starlark-source")).toBeVisible();
  }

  /** The Starlark script editor (Monaco) under `root` */
  starlarkEditor(root: Locator = this.sheet): Locator {
    return root.getByTestId("plugin-source-editor");
  }

  /** Replace the Starlark script editor's document under `root` */
  async setStarlarkScript(text: string, root: Locator = this.sheet): Promise<void> {
    const editor = this.starlarkEditor(root);
    await expect(editor).toBeVisible({ timeout: 10000 });
    await editor.locator("textarea.inputarea").waitFor({ state: "attached", timeout: 10000 });
    // Typing goes through Monaco's auto-indent, which rewrites Python-style indentation, so the model is set directly.
    await editor.evaluate(async (el, value) => {
      await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
      const monaco = (window as any).monaco;
      const target = monaco.editor.getEditors().find((e: any) => el.contains(e.getContainerDomNode()));
      target.setValue(value);
    }, text);
  }

  /** Read the Starlark script editor's document under `root` */
  async getStarlarkScript(root: Locator = this.sheet): Promise<string> {
    const editor = this.starlarkEditor(root);
    await editor.locator("textarea.inputarea").waitFor({ state: "attached", timeout: 10000 });
    return editor.evaluate((el) => {
      const monaco = (window as any).monaco;
      const target = monaco.editor.getEditors().find((e: any) => el.contains(e.getContainerDomNode()));
      return target.getValue() as string;
    });
  }

  /** Whether the Starlark script editor under `root` refuses edits */
  async isStarlarkEditorReadOnly(root: Locator = this.sheet): Promise<boolean> {
    const editor = this.starlarkEditor(root);
    await editor.locator("textarea.inputarea").waitFor({ state: "attached", timeout: 10000 });
    return editor.evaluate((el) => {
      const monaco = (window as any).monaco;
      const target = monaco.editor.getEditors().find((e: any) => el.contains(e.getContainerDomNode()));
      return target.getOption(monaco.editor.EditorOption.readOnly) as boolean;
    });
  }

  /** Pick a .star file with the upload button's file input under `root` */
  async uploadStarlarkFile(name: string, content: string, root: Locator = this.sheet): Promise<void> {
    await root.getByTestId("plugin-source-upload-input").setInputFiles({
      name,
      mimeType: "text/plain",
      buffer: Buffer.from(content),
    });
  }

  /** Hold every File.text() read in the page until releaseFileReads, so a test can act while an upload is pending */
  async holdFileReads(): Promise<void> {
    await this.page.evaluate(() => {
      const w = window as any;
      const original = File.prototype.text;
      w.__heldFileReads = [];
      w.__restoreFileReads = () => {
        File.prototype.text = original;
      };
      File.prototype.text = function (this: File) {
        return new Promise<string>((resolve, reject) =>
          w.__heldFileReads.push(() => {
            const read = original.call(this);
            read.then(resolve, reject);
            return read;
          }),
        );
      };
    });
  }

  /**
   * Let every held File.text() read finish, stop holding new ones, and wait until the code that
   * awaited those reads has run: it continues in microtasks, which all run before the next task,
   * and a render it schedules runs before the frame after that task.
   */
  async releaseFileReads(): Promise<void> {
    await this.page.evaluate(async () => {
      const w = window as any;
      w.__restoreFileReads();
      const reads = w.__heldFileReads.splice(0).map((release: () => Promise<string>) => release());
      await Promise.allSettled(reads);
      await new Promise((resolve) => setTimeout(resolve, 0));
      await new Promise((resolve) => requestAnimationFrame(() => setTimeout(resolve, 0)));
    });
  }

  /** Select a plugin in the sidebar and wait for its detail form */
  async selectPlugin(name: string): Promise<void> {
    await this.ensureSheetClosed();
    const pluginBtn = this.getPluginButton(name);
    await pluginBtn.waitFor({ state: "visible" });
    await pluginBtn.click();
    await waitForNetworkIdle(this.page);
    await this.page.locator("form").waitFor({ state: "visible", timeout: 5000 });
  }

  /**
   * Cancel plugin creation/edit
   */
  async cancelPlugin(): Promise<void> {
    if (await this.sheet.isVisible()) {
      await this.cancelBtn.click();
      await expect(this.sheet).not.toBeVisible({ timeout: 5000 });
      await this.page.waitForTimeout(300); // Small delay for animation
    }
    // Double-check it's closed
    await this.ensureSheetClosed();
  }
}