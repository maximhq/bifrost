import { Locator, Page } from '@playwright/test'
import { expect } from '../../../core/fixtures/base.fixture'
import { BasePage } from '../../../core/pages/base.page'
import { fillSelect, waitForNetworkIdle } from '../../../core/utils/test-helpers'

export interface TeamConfig {
  name: string
  /**
   * Only `''` is honoured, meaning "clear the assignment". The picker is an
   * async CustomerSelector that searches server-side and renders names, not
   * ids, so assigning must go through `customerName`.
   */
  customerId?: string
  /** Assign by customer name in the create-team customer picker (UI-only, no API). */
  customerName?: string
  budget?: { maxLimit: number; resetDuration?: string }
  rateLimit?: {
    tokenMaxLimit?: number
    tokenResetDuration?: string
    requestMaxLimit?: number
    requestResetDuration?: string
  }
  /** The team's content-logging choice; omit to leave the sheet's current choice. */
  contentLogging?: ContentLoggingChoice
  /** Leave cache read tokens out of the team's token limit; the switch shows once a token limit is set. */
  excludeCachedReadTokens?: boolean
}

export type ContentLoggingChoice = 'inherit' | 'disabled' | 'enabled'

export interface CustomerConfig {
  name: string
  budget?: { maxLimit: number; resetDuration?: string }
  rateLimit?: {
    tokenMaxLimit?: number
    tokenResetDuration?: string
    requestMaxLimit?: number
    requestResetDuration?: string
  }
}

export class GovernancePage extends BasePage {
  // Teams
  readonly teamsCreateBtn: Locator
  readonly teamsTable: Locator
  readonly teamDialog: Locator
  readonly teamNameInput: Locator

  // Customers
  readonly customersCreateBtn: Locator
  readonly customersTable: Locator
  readonly customerDialog: Locator
  readonly customerNameInput: Locator

  constructor(page: Page) {
    super(page)

    this.teamsCreateBtn = page.getByTestId('create-team-btn').or(page.getByTestId('team-button-add'))
    this.teamsTable = page.getByTestId('teams-table')
    this.teamDialog = page.getByTestId('team-sheet-content')
    this.teamNameInput = page.getByTestId('team-name-input')

    this.customersCreateBtn = page.getByTestId('customer-button-create')
    this.customersTable = page.getByTestId('customer-table-container')
    this.customerDialog = page.getByTestId('customer-dialog-content')
    this.customerNameInput = page.getByTestId('customer-name-input')
  }

  async gotoTeams(): Promise<void> {
    await this.page.goto('/workspace/governance/teams')
    await waitForNetworkIdle(this.page)
  }

  async gotoCustomers(): Promise<void> {
    await this.page.goto('/workspace/governance/customers')
    await waitForNetworkIdle(this.page)
  }

  getTeamRow(name: string): Locator {
    return this.page.getByTestId(`team-row-${name}`)
  }

  /** Customer cell for a team row (use for asserting assigned customer in UI). */
  getTeamRowCustomerCell(teamName: string): Locator {
    return this.page.getByTestId(`team-row-${teamName}-customer`)
  }

  async teamExists(name: string): Promise<boolean> {
    const row = this.getTeamRow(name)
    return (await row.count()) > 0
  }

  /**
   * Drives the team sheet's CustomerSelector. Search is server-side, so the
   * name is typed rather than picked from a preloaded option list.
   */
  private async selectTeamCustomer(customerName: string): Promise<void> {
    const selector = this.page.getByTestId('team-customer-selector')
    await selector.getByRole('combobox').click()

    const search = this.page.getByPlaceholder('Search customers...')
    await search.waitFor({ state: 'visible', timeout: 5000 })
    await search.fill(customerName)

    const option = this.page.getByRole('option').filter({ hasText: customerName }).first()
    await option.waitFor({ state: 'visible', timeout: 5000 })
    await option.click()
  }

  private async clearTeamCustomer(): Promise<void> {
    const clearBtn = this.page.getByTestId('team-customer-clear-btn')
    if (await clearBtn.isVisible().catch(() => false)) {
      await clearBtn.click()
    }
  }

  async createTeam(config: TeamConfig): Promise<void> {
    await this.teamsCreateBtn.click()
    await expect(this.teamDialog).toBeVisible({ timeout: 5000 })
    await this.waitForSheetAnimation()

    await this.teamNameInput.fill(config.name)

    if (config.customerId === '') {
      await this.clearTeamCustomer()
    } else if (config.customerName !== undefined) {
      await this.selectTeamCustomer(config.customerName)
    }

    if (config.budget?.maxLimit !== undefined) {
      await this.teamDialog.getByTestId('team-add-budget-btn').click()
      await this.teamDialog.getByTestId('budget-max-limit-input-0').fill(String(config.budget.maxLimit))
    }

    if (config.rateLimit?.tokenMaxLimit !== undefined) {
      await this.teamDialog.getByTestId('team-token-max-limit-input').fill(String(config.rateLimit.tokenMaxLimit))
    }

    if (config.excludeCachedReadTokens !== undefined) {
      await this.setTeamExcludeCachedReadTokens(config.excludeCachedReadTokens)
    }

    if (config.contentLogging && config.contentLogging !== 'inherit') {
      await this.setTeamContentLogging(config.contentLogging)
    }

    const saveBtn = this.teamDialog.getByRole('button', { name: /Create Team/i })
    await expect(saveBtn).toBeEnabled()
    await saveBtn.click()
    await this.waitForSuccessToast()
    await expect(this.teamDialog).not.toBeVisible({ timeout: 10000 })
  }

  async deleteTeam(name: string): Promise<void> {
    await this.page.getByTestId(`team-actions-btn-${name}`).click()
    await this.page.getByTestId(`team-delete-btn-${name}`).click()

    const confirmDialog = this.page.locator('[role="alertdialog"]')
    await confirmDialog.getByRole('button', { name: /Delete/i }).click()
    await this.waitForSuccessToast()
    await expect.poll(() => this.teamExists(name), { timeout: 10000 }).toBe(false)
  }

  async closeTeamDialog(): Promise<void> {
    if (await this.teamDialog.isVisible().catch(() => false)) {
      await this.teamDialog.getByRole('button', { name: /Cancel/i }).click()
      await expect(this.teamDialog).not.toBeVisible({ timeout: 10000 })
    }
  }

  getCustomerRow(name: string): Locator {
    return this.customersTable.getByTestId(`customer-row-${name}`)
  }

  async customerExists(name: string): Promise<boolean> {
    const row = this.getCustomerRow(name)
    return (await row.count()) > 0
  }

  async createCustomer(config: CustomerConfig): Promise<void> {
    await this.customersCreateBtn.click()
    await expect(this.customerDialog).toBeVisible({ timeout: 5000 })
    await this.waitForSheetAnimation()

    await this.customerNameInput.fill(config.name)

    if (config.budget?.maxLimit !== undefined) {
      await this.customerDialog.getByTestId('customer-budgets-add-btn').click()
      await this.customerDialog.getByTestId('customer-budgets-amount-0').fill(String(config.budget.maxLimit))
    }

    const saveBtn = this.customerDialog.getByRole('button', { name: /Create Customer/i })
    await expect(saveBtn).toBeEnabled()
    await saveBtn.click()
    await this.waitForSuccessToast()
    await expect(this.customerDialog).not.toBeVisible({ timeout: 10000 })
  }

  async deleteCustomer(name: string): Promise<void> {
    const row = this.getCustomerRow(name)
    // Row actions live in a menu portaled outside the row.
    await row.locator('[data-testid^="customer-actions-btn-"]').click()
    await this.page.locator('[data-testid^="customer-button-delete-"]').click()

    const confirmBtn = this.page.getByTestId('customer-button-delete-confirm')
    await confirmBtn.waitFor({ state: 'visible', timeout: 5000 })
    await confirmBtn.click()
    await this.waitForSuccessToast()
    await expect.poll(() => this.customerExists(name), { timeout: 10000 }).toBe(false)
  }

  async editTeam(name: string, updates: Partial<TeamConfig>): Promise<void> {
    await this.page.getByTestId(`team-actions-btn-${name}`).click()
    await this.page.getByTestId(`team-edit-btn-${name}`).click()
    await expect(this.teamDialog).toBeVisible({ timeout: 5000 })
    await this.waitForSheetAnimation()

    if (updates.name) {
      await this.teamNameInput.clear()
      await this.teamNameInput.fill(updates.name)
    }

    if (updates.customerId === '') {
      await this.clearTeamCustomer()
    } else if (updates.customerName !== undefined) {
      await this.selectTeamCustomer(updates.customerName)
    }

    if (updates.budget?.maxLimit !== undefined) {
      const budgetInput = this.teamDialog.getByTestId('budget-max-limit-input-0')
      if (!(await budgetInput.isVisible())) {
        await this.teamDialog.getByTestId('team-add-budget-btn').click()
      }
      await budgetInput.fill(String(updates.budget.maxLimit))
    }

    if (updates.contentLogging) {
      await this.setTeamContentLogging(updates.contentLogging)
    }

    if (updates.excludeCachedReadTokens !== undefined) {
      await this.setTeamExcludeCachedReadTokens(updates.excludeCachedReadTokens)
    }

    const saveBtn = this.teamDialog.getByRole('button', { name: /Save|Update/i })
    await expect(saveBtn).toBeEnabled()
    await saveBtn.click()
    // A changed budget asks whether to reset its usage before saving.
    const preserveUsage = this.page.getByTestId('team-budget-reset-dialog-preserve-btn')
    await preserveUsage.or(this.getToast('success')).first().waitFor()
    if (await preserveUsage.isVisible()) {
      await preserveUsage.click()
    }
    await this.waitForSuccessToast()
    await expect(this.teamDialog).not.toBeVisible({ timeout: 10000 })
  }

  /**
   * Pick the team's content-logging choice in the open sheet
   */
  async setTeamContentLogging(choice: ContentLoggingChoice): Promise<void> {
    await this.page.getByTestId('team-content-logging-select').click()
    await this.page.getByTestId(`team-content-logging-option-${choice}`).click()
  }

  /**
   * Open the team's editor, read its content-logging choice by the label it shows, and close it
   */
  async getTeamContentLogging(name: string): Promise<ContentLoggingChoice> {
    // The edit item lives inside the team's actions menu, so open the menu first, as editTeam does.
    await this.page.getByTestId(`team-actions-btn-${name}`).click()
    await this.page.getByTestId(`team-edit-btn-${name}`).click()
    await expect(this.teamDialog).toBeVisible({ timeout: 5000 })
    await this.waitForSheetAnimation()
    const text = (await this.page.getByTestId('team-content-logging-select').textContent()) ?? ''
    await this.closeTeamDialog()
    // Map only the exact labels: an empty or unexpected label must fail, not read as inherit.
    const label = text.trim()
    if (label === 'Inherit') return 'inherit'
    if (label === 'Off for this team') return 'disabled'
    if (label === 'On for this team') return 'enabled'
    throw new Error(`unexpected team content-logging label: ${JSON.stringify(label)}`)
  }

  /**
   * Set the team's "Exclude cache read tokens" switch in the open sheet; it shows once a token limit is set
   */
  async setTeamExcludeCachedReadTokens(exclude: boolean): Promise<void> {
    const toggle = this.teamDialog.getByTestId('team-exclude-cached-read-tokens-toggle')
    await expect(toggle).toBeVisible()
    if (((await toggle.getAttribute('data-state')) === 'checked') !== exclude) {
      await toggle.click()
    }
  }

  /**
   * Open the team's editor, read whether its token limit leaves cache read tokens out, and close it
   */
  async getTeamExcludeCachedReadTokens(name: string): Promise<boolean> {
    await this.page.getByTestId(`team-actions-btn-${name}`).click()
    await this.page.getByTestId(`team-edit-btn-${name}`).click()
    await expect(this.teamDialog).toBeVisible({ timeout: 5000 })
    await this.waitForSheetAnimation()
    const toggle = this.teamDialog.getByTestId('team-exclude-cached-read-tokens-toggle')
    await expect(toggle).toBeVisible()
    const state = await toggle.getAttribute('data-state')
    await this.closeTeamDialog()
    return state === 'checked'
  }

  async editCustomer(name: string, updates: Partial<CustomerConfig>): Promise<void> {
    const row = this.getCustomerRow(name)
    await row.locator('[data-testid^="customer-actions-btn-"]').click()
    await this.page.locator('[data-testid^="customer-button-edit-"]').click()
    await expect(this.customerDialog).toBeVisible({ timeout: 5000 })
    await this.waitForSheetAnimation()

    if (updates.name) {
      await this.customerNameInput.clear()
      await this.customerNameInput.fill(updates.name)
    }

    const saveBtn = this.customerDialog.getByRole('button', { name: /Save|Update/i })
    await expect(saveBtn).toBeEnabled()
    await saveBtn.click()
    await this.waitForSuccessToast()
    await expect(this.customerDialog).not.toBeVisible({ timeout: 10000 })
  }
}
