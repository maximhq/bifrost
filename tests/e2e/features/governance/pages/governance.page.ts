import { Locator, Page } from '@playwright/test'
import { expect } from '../../../core/fixtures/base.fixture'
import { BasePage } from '../../../core/pages/base.page'
import { waitForNetworkIdle } from '../../../core/utils/test-helpers'

export interface TeamConfig {
  name: string
  /** Links the new team into this customer from the detail sheet's Belongs to tab (enterprise builds only). */
  customerName?: string
  budget?: { maxLimit: number; resetDuration?: string }
  /** The team's content-logging choice; omit to leave the sheet's current choice. */
  contentLogging?: ContentLoggingChoice
}

export type ContentLoggingChoice = 'inherit' | 'disabled' | 'enabled'

export interface CustomerConfig {
  name: string
  budget?: { maxLimit: number; resetDuration?: string }
}

/** Built-in types keep their old test id prefixes (entityTestIdPrefix in the UI). */
type BuiltInType = 'team' | 'customer'
const PREFIX: Record<BuiltInType, string> = { team: 'team', customer: 'customer' }

/**
 * Teams and customers are both records on the shared entity list at
 * /workspace/governance/entities/{type}. Creating opens a name-only sheet; budgets and
 * parents are edited from the record's detail sheet. Enterprise builds compile a tabbed
 * detail sheet (Usage, Belongs to, ...); OSS builds a single form with budgets.
 */
export class GovernancePage extends BasePage {
  readonly teamsCreateBtn: Locator
  readonly teamsTable: Locator
  readonly teamCreateDialog: Locator
  readonly teamDetailSheet: Locator

  readonly customersCreateBtn: Locator
  readonly customersTable: Locator
  readonly customerCreateDialog: Locator
  readonly customerDetailSheet: Locator

  constructor(page: Page) {
    super(page)
    this.teamsCreateBtn = page.getByTestId('team-create-btn')
    this.teamsTable = page.getByTestId('team-table-container')
    this.teamCreateDialog = page.getByTestId('team-create-dialog')
    this.teamDetailSheet = page.getByTestId('team-detail-sheet')

    this.customersCreateBtn = page.getByTestId('customer-create-btn')
    this.customersTable = page.getByTestId('customer-table-container')
    this.customerCreateDialog = page.getByTestId('customer-create-dialog')
    this.customerDetailSheet = page.getByTestId('customer-detail-sheet')
  }

  async gotoEntities(type: BuiltInType): Promise<void> {
    await this.page.goto(`/workspace/governance/entities/${type}`)
    await waitForNetworkIdle(this.page)
    // The empty state and the list header both carry the create button once the list has loaded.
    await expect(this.page.getByTestId(`${PREFIX[type]}-create-btn`).first()).toBeVisible({ timeout: 15000 })
  }

  async gotoTeams(): Promise<void> {
    await this.gotoEntities('team')
  }

  async gotoCustomers(): Promise<void> {
    await this.gotoEntities('customer')
  }

  row(type: BuiltInType, name: string): Locator {
    return this.page.getByTestId(`${PREFIX[type]}-row-${name}`)
  }

  getTeamRow(name: string): Locator {
    return this.row('team', name)
  }

  getCustomerRow(name: string): Locator {
    return this.row('customer', name)
  }

  /** The team's row; its Belongs to column lists the customer badge. */
  getTeamRowCustomerCell(teamName: string): Locator {
    return this.getTeamRow(teamName)
  }

  async teamExists(name: string): Promise<boolean> {
    return (await this.getTeamRow(name).count()) > 0
  }

  async customerExists(name: string): Promise<boolean> {
    return (await this.getCustomerRow(name).count()) > 0
  }

  detailSheet(type: BuiltInType): Locator {
    return this.page.getByTestId(`${PREFIX[type]}-detail-sheet`)
  }

  /** Waits for the detail sheet's content and reports whether it is the enterprise tabbed sheet. */
  async isEnterpriseDetailSheet(type: BuiltInType): Promise<boolean> {
    const sheet = this.detailSheet(type)
    const enterpriseTab = sheet.getByTestId('entity-tab-usage')
    const ossSave = sheet.getByTestId(`${PREFIX[type]}-save-btn`)
    await expect(enterpriseTab.or(ossSave)).toBeVisible({ timeout: 15000 })
    return enterpriseTab.isVisible()
  }

  /** Creates a record through the name-only create sheet; the detail sheet opens on the new record. */
  async createRecord(type: BuiltInType, name: string): Promise<void> {
    const prefix = PREFIX[type]
    await this.page.getByTestId(`${prefix}-create-btn`).first().click()
    const dialog = this.page.getByTestId(`${prefix}-create-dialog`)
    await expect(dialog).toBeVisible({ timeout: 5000 })
    await this.waitForSheetAnimation()
    await dialog.getByTestId(`${prefix}-name-input`).fill(name)
    const submit = dialog.getByTestId(`${prefix}-create-submit-btn`)
    await expect(submit).toBeEnabled()
    await submit.click()
    await this.waitForSuccessToast()
    await expect(dialog).not.toBeVisible({ timeout: 10000 })
    await expect(this.detailSheet(type)).toBeVisible({ timeout: 10000 })
  }

  /** Sets the first budget on the open detail sheet, through whichever sheet the build compiles. */
  async setBudgetInDetailSheet(type: BuiltInType, maxLimit: number): Promise<void> {
    const prefix = PREFIX[type]
    const sheet = this.detailSheet(type)
    if (await this.isEnterpriseDetailSheet(type)) {
      await sheet.getByTestId('entity-tab-usage').click()
      const add = sheet.getByTestId('entity-legacy-add-btn')
      const edit = sheet.getByTestId('entity-legacy-edit-btn')
      await expect(add.or(edit)).toBeVisible({ timeout: 10000 })
      await ((await add.isVisible()) ? add : edit).click()
      const dialog = this.page.getByTestId('entity-limits-dialog')
      await expect(dialog).toBeVisible()
      const amount = dialog.getByTestId('entity-limits-budgets-amount-0')
      if (!(await amount.isVisible())) await dialog.getByTestId('entity-limits-budgets-add-btn').click()
      await amount.fill(String(maxLimit))
      await dialog.getByTestId('entity-limits-save-btn').click()
      // A changed budget asks whether to reset its usage before saving.
      const preserve = this.page.getByTestId('entity-limits-reset-dialog-preserve-btn')
      await preserve.or(this.getToast('success')).first().waitFor()
      if (await preserve.isVisible()) await preserve.click()
      await this.waitForSuccessToast()
      await expect(dialog).not.toBeVisible({ timeout: 10000 })
      return
    }
    const amount = sheet.getByTestId(`${prefix}-budgets-amount-0`)
    if (!(await amount.isVisible())) await sheet.getByTestId(`${prefix}-budgets-add-btn`).click()
    await amount.fill(String(maxLimit))
    await this.saveOssDetailSheet(type)
  }

  /** Saves the OSS detail form, keeping usage when a changed budget asks about it. Saving closes the sheet. */
  private async saveOssDetailSheet(type: BuiltInType): Promise<void> {
    const prefix = PREFIX[type]
    const sheet = this.detailSheet(type)
    const save = sheet.getByTestId(`${prefix}-save-btn`)
    await expect(save).toBeEnabled()
    await save.click()
    const preserve = this.page.getByTestId(`${prefix}-budget-reset-dialog-preserve-btn`)
    await preserve.or(this.getToast('success')).first().waitFor()
    if (await preserve.isVisible()) await preserve.click()
    await this.waitForSuccessToast()
    await expect(sheet).not.toBeVisible({ timeout: 10000 })
  }

  /** Links the open team into a customer: from its Customers tab in enterprise, from the detail form otherwise. */
  async linkTeamToCustomer(customerName: string): Promise<void> {
    const sheet = this.teamDetailSheet
    if (!(await this.isEnterpriseDetailSheet('team'))) {
      const picker = sheet.getByTestId('team-parent-customer-selector').getByRole('combobox').first()
      await picker.click()
      await this.page.getByPlaceholder('Search customers...').fill(customerName)
      await this.page.getByRole('option').filter({ hasText: customerName }).first().click()
      await picker.click()
      await expect(picker).toHaveAttribute('aria-expanded', 'false')
      await this.saveOssDetailSheet('team')
      return
    }
    await sheet.getByTestId('entity-tab-in-customer').click()
    await sheet.getByTestId('entity-link-into-customer-btn').click()
    const search = this.page.getByPlaceholder('Search customers...')
    await search.waitFor({ state: 'visible', timeout: 5000 })
    await search.fill(customerName)
    const option = this.page.getByRole('option').filter({ hasText: customerName }).first()
    await option.waitFor({ state: 'visible', timeout: 10000 })
    await option.click()
    await expect(sheet.getByTestId(`entity-parent-row-${customerName}`)).toBeVisible({ timeout: 10000 })
  }

  async closeDetailSheet(type: BuiltInType): Promise<void> {
    const sheet = this.detailSheet(type)
    if (await sheet.isVisible().catch(() => false)) {
      // The header's close button; Escape is swallowed after a picker inside the sheet closes.
      await sheet.getByRole('button', { name: 'Close', exact: true }).click()
      await expect(sheet).not.toBeVisible({ timeout: 10000 })
    }
  }

  async createTeam(config: TeamConfig): Promise<void> {
    await this.createRecord('team', config.name)
    if (config.budget?.maxLimit !== undefined) {
      await this.setBudgetInDetailSheet('team', config.budget.maxLimit)
    }
    if (config.contentLogging && config.contentLogging !== 'inherit') {
      await this.reopenDetail('team', config.name)
      await this.setTeamContentLogging(config.contentLogging)
    }
    if (config.customerName !== undefined) {
      await this.reopenDetail('team', config.name)
      await this.linkTeamToCustomer(config.customerName)
    }
    await this.closeDetailSheet('team')
    await expect(this.getTeamRow(config.name)).toBeVisible({ timeout: 10000 })
  }

  async createCustomer(config: CustomerConfig): Promise<void> {
    await this.createRecord('customer', config.name)
    if (config.budget?.maxLimit !== undefined) {
      await this.setBudgetInDetailSheet('customer', config.budget.maxLimit)
    }
    await this.closeDetailSheet('customer')
    await expect(this.getCustomerRow(config.name)).toBeVisible({ timeout: 10000 })
  }

  async deleteRecord(type: BuiltInType, name: string): Promise<void> {
    const prefix = PREFIX[type]
    await this.page.getByTestId(`${prefix}-actions-btn-${name}`).click()
    await this.page.getByTestId(`${prefix}-delete-btn-${name}`).click()
    const confirm = this.page.getByTestId(`${prefix}-delete-confirm-btn`)
    await confirm.waitFor({ state: 'visible', timeout: 5000 })
    await confirm.click()
    await this.waitForSuccessToast()
    await expect(this.row(type, name)).toHaveCount(0, { timeout: 10000 })
  }

  async deleteTeam(name: string): Promise<void> {
    await this.deleteRecord('team', name)
  }

  async deleteCustomer(name: string): Promise<void> {
    await this.deleteRecord('customer', name)
  }

  async closeTeamDialog(): Promise<void> {
    if (await this.teamCreateDialog.isVisible().catch(() => false)) {
      await this.page.getByTestId('team-create-cancel-btn').click()
      await expect(this.teamCreateDialog).not.toBeVisible({ timeout: 10000 })
    }
    await this.closeDetailSheet('team')
  }

  /** Opens the record's detail sheet by clicking its row. */
  async openDetail(type: BuiltInType, name: string): Promise<void> {
    await this.row(type, name).click()
    await expect(this.detailSheet(type)).toBeVisible({ timeout: 10000 })
  }

  /** Opens the detail sheet again when a save closed it. */
  private async reopenDetail(type: BuiltInType, name: string): Promise<void> {
    if (!(await this.detailSheet(type).isVisible())) await this.openDetail(type, name)
  }

  async editTeam(name: string, updates: Partial<TeamConfig>): Promise<void> {
    await this.openDetail('team', name)
    if (updates.budget?.maxLimit !== undefined) {
      await this.setBudgetInDetailSheet('team', updates.budget.maxLimit)
    }
    if (updates.contentLogging) {
      await this.reopenDetail('team', name)
      await this.setTeamContentLogging(updates.contentLogging)
    }
    if (updates.customerName !== undefined) {
      await this.reopenDetail('team', name)
      await this.linkTeamToCustomer(updates.customerName)
    }
    await this.closeDetailSheet('team')
  }

  /** Picks the team's content-logging choice on the open detail sheet and saves it. */
  async setTeamContentLogging(choice: ContentLoggingChoice): Promise<void> {
    await this.teamDetailSheet.getByTestId('team-content-logging-select').click()
    await this.page.getByTestId(`team-content-logging-option-${choice}`).click()
    await this.saveOssDetailSheet('team')
  }

  /** Reads the team's content-logging choice from its detail sheet. */
  async getTeamContentLogging(name: string): Promise<ContentLoggingChoice> {
    await this.openDetail('team', name)
    const text = (await this.teamDetailSheet.getByTestId('team-content-logging-select').textContent()) ?? ''
    await this.closeDetailSheet('team')
    // Map only the exact labels: an empty or unexpected label must fail, not read as inherit.
    const label = text.trim()
    if (label === 'Inherit') return 'inherit'
    if (label === 'Off for this team') return 'disabled'
    if (label === 'On for this team') return 'enabled'
    throw new Error(`unexpected team content-logging label: ${JSON.stringify(label)}`)
  }

  /** Renames a customer from its detail sheet; customers are renameable, teams are not. */
  async editCustomer(name: string, updates: Partial<CustomerConfig>): Promise<void> {
    await this.openDetail('customer', name)
    const sheet = this.customerDetailSheet
    const enterprise = await this.isEnterpriseDetailSheet('customer')
    if (updates.name) {
      if (enterprise) {
        await sheet.getByTestId('customer-detail-name-input').fill(updates.name)
        await sheet.getByTestId('customer-detail-name-save-btn').click()
        await this.waitForSuccessToast()
      } else {
        await sheet.getByTestId('customer-name-input').fill(updates.name)
        await this.saveOssDetailSheet('customer')
      }
    }
    if (updates.budget?.maxLimit !== undefined) {
      await this.setBudgetInDetailSheet('customer', updates.budget.maxLimit)
    }
    await this.closeDetailSheet('customer')
  }
}
