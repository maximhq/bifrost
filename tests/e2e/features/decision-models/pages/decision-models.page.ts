import { Locator, Page, expect } from "@playwright/test";
import { BasePage } from "../../../core/pages/base.page";
import { waitForNetworkIdle } from "../../../core/utils/test-helpers";

// DecisionModelsPage drives the decision-model pickers on the Complexity Router
// page, which render the shared DecisionProviderSelector and
// DecisionModelSelector. Every surface that picks a decision model runs through
// those components, so a flow checked here holds for the others too.
export class DecisionModelsPage extends BasePage {
  readonly decisionSettingsButton: Locator;
  readonly decisionSheet: Locator;
  readonly providerSelect: Locator;
  readonly modelSelect: Locator;

  constructor(page: Page) {
    super(page);
    this.decisionSettingsButton = page.getByTestId("complexity-router-decision-settings-button");
    this.decisionSheet = page.getByTestId("complexity-router-decision-sheet");
    this.providerSelect = page.getByTestId("complexity-router-decision-provider-select");
    this.modelSelect = page.getByTestId("complexity-router-decision-model-select");
  }

  async goto(): Promise<void> {
    await this.page.goto("/workspace/complexity-router");
    await waitForNetworkIdle(this.page);
  }

  async openDecisionSheet(): Promise<void> {
    await expect(this.decisionSettingsButton).toBeVisible({ timeout: 10000 });
    await this.decisionSettingsButton.click();
    await expect(this.decisionSheet).toBeVisible({ timeout: 5000 });
    await this.waitForSheetAnimation();
  }

  // selectProvider picks a provider in the decision provider picker. Only
  // decision providers appear in the list, so seeing the name there also proves
  // the picker treats the configured provider as one.
  async selectProvider(name: string): Promise<void> {
    await this.providerSelect.click();
    const option = this.page.getByRole("option", { name, exact: true });
    await expect(option).toBeVisible({ timeout: 5000 });
    await option.click();
    await expect(this.providerSelect).toContainText(name);
  }

  // openModelList opens the decision model picker and waits for its list.
  async openModelList(): Promise<void> {
    await this.modelSelect.click();
    await expect(this.page.getByRole("listbox")).toBeVisible({ timeout: 5000 });
  }

  async closeModelList(): Promise<void> {
    await this.page.keyboard.press("Escape");
    await expect(this.page.getByRole("listbox")).toHaveCount(0, { timeout: 5000 });
  }
}
