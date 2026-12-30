import { Locator, Page, expect } from '@playwright/test'
import { CustomProviderConfig, ProviderKeyConfig } from '../../../core/fixtures/test-data.fixture'
import { BasePage } from '../../../core/pages/base.page'
import { Selectors } from '../../../core/utils/selectors'
import { fillSelect, waitForNetworkIdle } from '../../../core/utils/test-helpers'

const resetPeriodLabels: Record<string, string> = {
  '1m': 'Every Minute',
  '5m': 'Every 5 Minutes',
  '15m': 'Every 15 Minutes',
  '30m': 'Every 30 Minutes',
  '1h': 'Hourly',
  '6h': 'Every 6 Hours',
  '1d': 'Daily',
  '1w': 'Weekly',
  '1M': 'Monthly',
}

export type { CustomProviderConfig, ProviderKeyConfig }

/**
 * Page object for the Providers page
 */
export class ProvidersPage extends BasePage {
  // Locators
  readonly providerList: Locator
  readonly addProviderBtn: Locator
  /** Add New Provider dropdown > "Custom provider..." menu item */
  readonly addProviderOptionCustom: Locator
  readonly addKeyBtn: Locator
  readonly keysTable: Locator
  /** Provider-level "Refresh model list" button in the keys table header */
  readonly refreshProviderModelsBtn: Locator

  // Custom provider sheet
  readonly customProviderSheet: Locator
  readonly customProviderNameInput: Locator
  readonly baseProviderSelect: Locator
  readonly baseUrlInput: Locator
  readonly customProviderSaveBtn: Locator
  readonly customProviderCancelBtn: Locator

  // Keys table empty state (when provider has no keys)
  readonly keysTableEmptyState: Locator

  // Key form
  readonly keyForm: Locator
  readonly keySaveBtn: Locator
  readonly keyCancelBtn: Locator

  constructor(page: Page) {
    super(page)

    // Provider list
    this.providerList = page.locator(Selectors.providers.providerList)
    this.addProviderBtn = page.getByTestId('add-provider-btn')
    this.addProviderOptionCustom = page.getByTestId('add-provider-option-custom')

    // Keys table
    this.addKeyBtn = page.getByTestId('add-key-btn')
    this.keysTable = page.getByTestId('keys-table')
    this.refreshProviderModelsBtn = page.getByTestId('provider-refresh-models')

    // Custom provider sheet
    this.customProviderSheet = page.getByTestId('custom-provider-sheet')
    this.customProviderNameInput = page.getByTestId('custom-provider-name')
    this.baseProviderSelect = page.getByTestId('base-provider-select')
    this.baseUrlInput = page.getByTestId('base-url-input')
    this.customProviderSaveBtn = page.getByTestId('custom-provider-save-btn')
    this.customProviderCancelBtn = page.getByTestId('custom-provider-cancel-btn')

    // Keys table empty state
    this.keysTableEmptyState = page.getByTestId('keys-table-empty-state')

    // Key form
    this.keyForm = page.getByTestId('key-form')
    this.keySaveBtn = page.getByTestId('key-save-btn')
    this.keyCancelBtn = page.getByTestId('key-cancel-btn')
  }

  /**
   * Navigate to the providers page
   */
  async goto(): Promise<void> {
    await this.page.goto('/workspace/providers')
    await waitForNetworkIdle(this.page)
  }

  /**
   * Select a provider from the sidebar list
   */
  async selectProvider(name: string): Promise<void> {
    const providerItem = this.page.getByTestId(`provider-item-${name.replace(/[^a-z0-9]+/gi, "-").toLowerCase()}`)
    await providerItem.click()
    await waitForNetworkIdle(this.page)
  }

  /**
   * Get provider item locator
   */
  getProviderItem(name: string): Locator {
    return this.page.getByTestId(`provider-item-${name.replace(/[^a-z0-9]+/gi, "-").toLowerCase()}`)
  }

  /**
   * Check if a provider exists in the list
   */
  async providerExists(name: string): Promise<boolean> {
    const providerItem = this.getProviderItem(name)
    return await providerItem.isVisible()
  }

  /**
   * Add a new key to the currently selected provider
   */
  async addKey(config: ProviderKeyConfig): Promise<void> {
    await this.dismissToasts()

    // Click add key button
    await this.addKeyBtn.click()

    // Wait for key form to appear
    await expect(this.keyForm).toBeVisible()

    // Fill in key details
    await this.page.getByLabel('Name').fill(config.name)
    await this.page.getByLabel('API Key').fill(config.value)

    // Fill weight if provided
    if (config.weight !== undefined) {
      const weightInput = this.page.getByLabel('Weight')
      if (await weightInput.isVisible()) {
        await weightInput.fill(String(config.weight))
      }
    }

    // Note: Model selection is skipped for now as it requires specific UI interaction
    // that may vary based on the provider type

    if (config.contentLogging && config.contentLogging !== 'inherit') {
      await this.setKeyContentLogging(config.contentLogging)
    }

    // Save the key
    await this.keySaveBtn.click()

    // Wait for success toast
    await this.waitForSuccessToast()

    // Wait for form to close and table to refresh
    await expect(this.keyForm).not.toBeVisible({ timeout: 5000 })
    await waitForNetworkIdle(this.page)
  }

  /**
   * Add an OAuth-minted key (client credentials) to the currently selected openai-based provider.
   * The token endpoint is never contacted at save time, so any https URL works here.
   */
  async addOAuthClientCredentialsKey(config: {
    name: string
    tokenUrl: string
    clientId: string
    clientSecret: string
    scopes?: string[]
    audience?: string
    credentialPlacement?: 'header' | 'body'
  }): Promise<void> {
    await this.dismissToasts()
    await this.addKeyBtn.click()
    await expect(this.keyForm).toBeVisible()

    await this.page.getByLabel('Name').fill(config.name)
    await this.page.getByTestId('apikey-openai-oauth-tab').click()
    await this.page.getByTestId('key-input-oauth-token-url').fill(config.tokenUrl)
    await this.page.getByTestId('key-input-oauth-client-id').fill(config.clientId)
    await this.page.getByTestId('key-input-oauth-client-secret').fill(config.clientSecret)
    if (config.credentialPlacement) {
      await this.page.getByTestId('key-select-oauth-auth-style').click()
      const label = config.credentialPlacement === 'body' ? /Form body/i : /Authorization header/i
      await this.page.getByRole('option', { name: label }).click()
    }
    await this.fillOAuthScopes(config.scopes)
    if (config.audience !== undefined) {
      await this.page.getByTestId('key-input-oauth-cc-audience').fill(config.audience)
    }

    await this.keySaveBtn.click()
    await this.waitForSuccessToast()
    await expect(this.keyForm).not.toBeVisible({ timeout: 5000 })
    await waitForNetworkIdle(this.page)
  }

  /**
   * Open a new GitHub Copilot key and start Sign in with GitHub. The caller mocks the gateway's
   * sign-in endpoints and saves the key.
   */
  async startCopilotSignIn(config: { name: string }): Promise<void> {
    await this.dismissToasts()
    await this.addKeyBtn.click()
    await expect(this.keyForm).toBeVisible()

    await this.page.getByLabel('Name').fill(config.name)
    await this.page.getByTestId('copilot-sign-in-button').click()
  }

  /**
   * Add a key that mints its bearer with the RFC 7523 JWT bearer grant.
   * Only fields the caller sets are filled, so the form's defaults (RS256, subject = issuer,
   * 300s lifetime) are exercised when they are left out.
   */
  async addOAuthJWTBearerKey(config: {
    name: string
    tokenUrl: string
    privateKeyPem: string
    issuer: string
    audience: string
    subject?: string
    keyId?: string
    signingAlgorithm?: string
    assertionLifetimeSeconds?: number
    scopes?: string[]
  }): Promise<void> {
    await this.dismissToasts()
    await this.addKeyBtn.click()
    await expect(this.keyForm).toBeVisible()

    await this.page.getByLabel('Name').fill(config.name)
    await this.page.getByTestId('apikey-openai-oauth-tab').click()
    await this.page.getByTestId('key-select-oauth-grant-type').click()
    await this.page.getByRole('option', { name: /JWT bearer/i }).click()
    await this.page.getByTestId('key-input-oauth-token-url').fill(config.tokenUrl)
    await this.page.getByTestId('key-input-oauth-private-key').fill(config.privateKeyPem)
    await this.page.getByTestId('key-input-oauth-issuer').fill(config.issuer)
    await this.page.getByTestId('key-input-oauth-audience').fill(config.audience)
    if (config.subject !== undefined) {
      await this.page.getByTestId('key-input-oauth-subject').fill(config.subject)
    }
    if (config.keyId !== undefined) {
      await this.page.getByTestId('key-input-oauth-key-id').fill(config.keyId)
    }
    if (config.signingAlgorithm) {
      await this.page.getByTestId('key-select-oauth-signing-algorithm').click()
      await this.page.getByRole('option', { name: config.signingAlgorithm, exact: true }).click()
    }
    if (config.assertionLifetimeSeconds !== undefined) {
      await this.page.getByTestId('key-input-oauth-assertion-lifetime').fill(String(config.assertionLifetimeSeconds))
    }
    await this.fillOAuthScopes(config.scopes)

    await this.keySaveBtn.click()
    await this.waitForSuccessToast()
    await expect(this.keyForm).not.toBeVisible({ timeout: 5000 })
    await waitForNetworkIdle(this.page)
  }

  /**
   * Open the key editor for an existing key and leave it on screen.
   */
  async openKeyEditor(keyName: string): Promise<void> {
    const keyRow = this.getKeyRow(keyName)
    await keyRow.scrollIntoViewIfNeeded()
    const menuBtn = keyRow.locator('button').filter({ has: this.page.locator('svg') }).last()
    await menuBtn.waitFor({ state: 'visible', timeout: 5000 })
    await menuBtn.click()
    await this.page.getByRole('menuitem', { name: /Edit/i }).click()
    await expect(this.keyForm).toBeVisible()
  }

  /**
   * Edit an OAuth-minted key: the editor must reopen on the OAuth tab (detected from the
   * stored block) and the masked credentials are left untouched so the save sends them back.
   */
  async editOAuthKey(keyName: string, updates: { audience?: string; scopes?: string[] }): Promise<void> {
    await this.openKeyEditor(keyName)
    await expect(this.page.getByTestId('apikey-openai-oauth-tab')).toHaveAttribute('data-state', 'active')

    if (updates.audience !== undefined) {
      const audience = this.page.getByTestId('key-input-oauth-cc-audience')
      await audience.clear()
      await audience.fill(updates.audience)
    }
    await this.fillOAuthScopes(updates.scopes)

    await this.keySaveBtn.click()
    await this.waitForSuccessToast()
    await expect(this.keyForm).not.toBeVisible({ timeout: 5000 })
    await waitForNetworkIdle(this.page)
  }

  /**
   * Reopen an OAuth-minted key and move it back to a static API key.
   */
  async switchOAuthKeyToApiKey(keyName: string, apiKey: string): Promise<void> {
    await this.openKeyEditor(keyName)
    await expect(this.page.getByTestId('apikey-openai-oauth-tab')).toHaveAttribute('data-state', 'active')
    await this.page.getByTestId('apikey-openai-api-key-tab').click()
    await this.page.getByLabel('API Key').fill(apiKey)

    await this.keySaveBtn.click()
    await this.waitForSuccessToast()
    await expect(this.keyForm).not.toBeVisible({ timeout: 5000 })
    await waitForNetworkIdle(this.page)
  }

  /**
   * Add a key that federates through Anthropic Workload Identity Federation, reading its identity
   * token from a file, to the currently selected anthropic-based provider. No token exchange runs
   * at save time, so the IDs and the path only need to be present.
   */
  async addAnthropicWorkloadIdentityKey(config: {
    name: string
    federationRuleId: string
    organizationId: string
    serviceAccountId: string
    workspaceId?: string
    identityTokenFile: string
  }): Promise<void> {
    await this.dismissToasts()
    await this.addKeyBtn.click()
    await expect(this.keyForm).toBeVisible()

    await this.page.getByLabel('Name').fill(config.name)
    await this.page.getByTestId('apikey-anthropic-workload-identity-tab').click()
    await this.page.getByTestId('key-input-anthropic-wif-federation-rule-id').fill(config.federationRuleId)
    await this.page.getByTestId('key-input-anthropic-wif-organization-id').fill(config.organizationId)
    await this.page.getByTestId('key-input-anthropic-wif-service-account-id').fill(config.serviceAccountId)
    if (config.workspaceId !== undefined) {
      await this.page.getByTestId('key-input-anthropic-wif-workspace-id').fill(config.workspaceId)
    }
    // Token File is the default source, so its path input is already on screen.
    await expect(this.page.getByTestId('key-select-anthropic-wif-token-source')).toContainText('Token File')
    await this.page.getByTestId('key-input-anthropic-wif-identity-token-file').fill(config.identityTokenFile)

    await this.keySaveBtn.click()
    await this.waitForSuccessToast()
    await expect(this.keyForm).not.toBeVisible({ timeout: 5000 })
    await waitForNetworkIdle(this.page)
  }

  private async fillOAuthScopes(scopes: string[] | undefined): Promise<void> {
    for (const scope of scopes ?? []) {
      await this.page.getByTestId('key-input-oauth-scopes').fill(scope)
      await this.page.getByTestId('key-input-oauth-scopes').press('Enter')
    }
  }

  /**
   * Add a SageMaker key with explicit AWS credentials to the currently selected sagemaker provider.
   * Bifrost mints the endpoint bearer token from these locally, so no AWS call is made at save time.
   */
  async addSageMakerKey(config: {
    name: string
    accessKey: string
    secretKey: string
    region: string
  }): Promise<void> {
    await this.dismissToasts()
    await this.addKeyBtn.click()
    await expect(this.keyForm).toBeVisible()

    await this.page.getByLabel('Name', { exact: true }).fill(config.name)
    await this.page.getByTestId('apikey-sagemaker-explicit-credentials-tab').click()
    await this.page.getByTestId('apikey-sagemaker-access-key-input').fill(config.accessKey)
    await this.page.getByTestId('apikey-sagemaker-secret-key-input').fill(config.secretKey)
    await this.page.getByTestId('apikey-sagemaker-region-input').fill(config.region)

    await this.keySaveBtn.click()
    await this.waitForSuccessToast()
    await expect(this.keyForm).not.toBeVisible({ timeout: 5000 })
    await waitForNetworkIdle(this.page)
  }

  /**
   * Add a known provider from the "Add provider" dropdown (e.g. Nebius, OpenAI).
   * Opens the dropdown and clicks the option with data-testid add-provider-option-{name}.
   */
  async addKnownProviderFromDropdown(providerName: string): Promise<void> {
    await this.addProviderBtn.click()
    const option = this.page.getByTestId(`add-provider-option-${providerName}`)
    await option.waitFor({ state: 'visible', timeout: 5000 })
    await option.click()
    await waitForNetworkIdle(this.page)
  }

  /**
   * Open the custom provider sheet via Add New Provider > Custom provider...
   */
  async openCustomProviderSheet(): Promise<void> {
    await this.addProviderBtn.click()
    await this.addProviderOptionCustom.waitFor({ state: 'visible', timeout: 5000 })
    await this.addProviderOptionCustom.click()
    await expect(this.customProviderSheet).toBeVisible({ timeout: 5000 })
  }

  /**
   * Create a custom provider
   */
  async createProvider(config: CustomProviderConfig): Promise<void> {
    await this.fillCustomProviderForm(config)
    await this.saveCustomProvider()
  }

  /**
   * Open the custom provider sheet and fill name, base format and base URL without saving
   */
  async fillCustomProviderForm(config: CustomProviderConfig): Promise<void> {
    await this.openCustomProviderSheet()

    // Fill in provider name
    await this.customProviderNameInput.fill(config.name)

    // Select base provider type
    await fillSelect(
      this.page,
      '[data-testid="base-provider-select"]',
      this.getBaseProviderLabel(config.baseProviderType)
    )

    // Fill in base URL
    if (config.baseUrl) {
      await this.baseUrlInput.fill(config.baseUrl)
    }
  }

  /**
   * Save the open custom provider sheet and wait for it to close
   */
  async saveCustomProvider(): Promise<void> {
    // Save the provider
    await this.customProviderSaveBtn.click()

    // Wait for sheet to close (indicates success)
    await expect(this.customProviderSheet).not.toBeVisible({ timeout: 10000 })

    // Wait for network to settle
    await waitForNetworkIdle(this.page)
  }

  /**
   * Delete a custom provider.
   * @param options.skipToastWait - If true, do not wait for success toast (e.g. for cleanup); avoids cleanup failures when toast is missing or already gone.
   */
  async deleteProvider(name: string, options?: { skipToastWait?: boolean }): Promise<void> {
    // First select the provider (config panel shows with delete button)
    await this.selectProvider(name)

    // Click the delete button in the config panel
    const deleteBtn = this.page.getByTestId('provider-delete-btn')
    await deleteBtn.waitFor({ state: 'visible', timeout: 5000 })
    await deleteBtn.click()

    // Confirm deletion in dialog
    await this.page.getByRole('button', { name: 'Delete' }).click()

    if (options?.skipToastWait) {
      // Wait for dialog to close; do not require toast so cleanup does not fail
      await this.page.locator('[role="alertdialog"]').waitFor({ state: 'hidden', timeout: 5000 }).catch(() => {})
      await waitForNetworkIdle(this.page)
      return
    }
    // Wait for success toast
    await this.waitForSuccessToast('deleted')
  }

  /**
   * Get key row locator
   */
  getKeyRow(name: string): Locator {
    // Try data-testid first, fall back to finding row by text content
    return this.page.getByTestId(`key-row-${name}`).or(
      this.page.locator('tr, [role="row"]').filter({ hasText: name })
    )
  }

  /**
   * Get the displayed weight for a key
   */
  async getKeyWeight(name: string): Promise<string> {
    const keyRow = this.getKeyRow(name)
    return (await keyRow.getByTestId('key-weight-value').textContent()) ?? ''
  }

  /**
   * Get the enabled state of a key (switch checked or not)
   */
  async getKeyEnabledState(name: string): Promise<boolean> {
    const keyRow = this.getKeyRow(name)
    const switchEl = keyRow.getByTestId('key-enabled-switch')
    const checked = await switchEl.getAttribute('data-state')
    return checked === 'checked'
  }

  /**
   * Check if a key exists in the table (waits for it to appear)
   */
  async keyExists(name: string, timeout: number = 5000): Promise<boolean> {
    // Wait for network to settle first
    await waitForNetworkIdle(this.page)

    // Try to find the key with waiting
    const keyRow = this.getKeyRow(name)
    try {
      await keyRow.waitFor({ state: 'visible', timeout })
      return true
    } catch {
      return false
    }
  }

  /**
   * Edit an existing key
   */
  async editKey(keyName: string, updates: Partial<ProviderKeyConfig>): Promise<void> {
    // Find the key row and open the dropdown menu
    const keyRow = this.getKeyRow(keyName)
    await keyRow.scrollIntoViewIfNeeded()

    // The dropdown trigger - look for ellipsis/more button
    const menuBtn = keyRow.locator('button').filter({ has: this.page.locator('svg') }).last()
    await menuBtn.waitFor({ state: 'visible', timeout: 5000 })
    await menuBtn.click()

    // Wait for dropdown to appear and click Edit
    await this.page.getByRole('menuitem', { name: /Edit/i }).click()

    // Wait for form
    await expect(this.keyForm).toBeVisible()

    // Update fields
    if (updates.name) {
      await this.page.getByLabel('Name').clear()
      await this.page.getByLabel('Name').fill(updates.name)
    }

    if (updates.value) {
      await this.page.getByLabel('API Key').clear()
      await this.page.getByLabel('API Key').fill(updates.value)
    }

    if (updates.weight !== undefined) {
      const weightInput = this.page.getByLabel('Weight')
      if (await weightInput.isVisible()) {
        await weightInput.clear()
        await weightInput.fill(String(updates.weight))
      }
    }

    if (updates.contentLogging) {
      await this.setKeyContentLogging(updates.contentLogging)
    }

    // Save
    await this.keySaveBtn.click()
    await this.waitForSuccessToast()
  }

  /**
   * Pick the key's content-logging choice in the open key form
   */
  async setKeyContentLogging(choice: 'inherit' | 'disabled' | 'enabled'): Promise<void> {
    await this.page.getByTestId('apikey-content-logging-select').click()
    await this.page.getByTestId(`apikey-content-logging-option-${choice}`).click()
  }

  /**
   * Open the key's editor, read its content-logging choice by the label it shows, and cancel out
   */
  async getKeyContentLogging(keyName: string): Promise<'inherit' | 'disabled' | 'enabled'> {
    const keyRow = this.getKeyRow(keyName)
    await keyRow.scrollIntoViewIfNeeded()
    const menuBtn = keyRow.locator('button').filter({ has: this.page.locator('svg') }).last()
    await menuBtn.waitFor({ state: 'visible', timeout: 5000 })
    await menuBtn.click()
    await this.page.getByRole('menuitem', { name: /Edit/i }).click()
    await expect(this.keyForm).toBeVisible()
    const text = (await this.page.getByTestId('apikey-content-logging-select').textContent()) ?? ''
    await this.keyCancelBtn.click()
    await expect(this.keyForm).not.toBeVisible({ timeout: 5000 })
    // Map only the exact labels: an empty or unexpected label must fail, not read as inherit.
    const label = text.trim()
    if (label === 'Inherit') return 'inherit'
    if (label === 'Off for this key') return 'disabled'
    if (label === 'On for this key') return 'enabled'
    throw new Error(`unexpected key content-logging label: ${JSON.stringify(label)}`)
  }

  /**
   * Delete a key
   */
  async deleteKey(keyName: string): Promise<void> {
    await this.dismissToasts()

    // Find the key row
    const keyRow = this.getKeyRow(keyName)
    await keyRow.scrollIntoViewIfNeeded()

    // The dropdown trigger - look for ellipsis/more button (last button with svg icon)
    const menuBtn = keyRow.locator('button').filter({ has: this.page.locator('svg') }).last()
    await menuBtn.waitFor({ state: 'visible', timeout: 5000 })
    await menuBtn.click()

    // Click Delete in the dropdown
    await this.page.getByRole('menuitem', { name: /Delete/i }).click()

    // Confirm deletion in the alert dialog
    const confirmBtn = this.page.locator('[role="alertdialog"]').getByRole('button', { name: /Delete/i })
    await confirmBtn.waitFor({ state: 'visible', timeout: 5000 })
    await confirmBtn.click()

    // Wait for success toast
    await this.waitForSuccessToast('deleted')
  }

  /**
   * Toggle key enabled/disabled
   */
  async toggleKeyEnabled(keyName: string): Promise<void> {
    const keyRow = this.getKeyRow(keyName)
    const switchEl = keyRow.getByTestId('key-enabled-switch')
    await switchEl.click()
    await this.waitForSuccessToast()
  }

  /**
   * Get the per-key "Refresh model list" button for a key row.
   */
  getKeyRefreshModelsBtn(keyName: string): Locator {
    return this.getKeyRow(keyName).getByTestId(`key-refresh-models-${keyName}`)
  }

  /**
   * Trigger model discovery for every enabled key of the selected provider.
   */
  async refreshProviderModels(): Promise<void> {
    await this.dismissToasts()
    await this.refreshProviderModelsBtn.click()
    await this.waitForSuccessToast('refreshed')
  }

  /**
   * Trigger model discovery for a single key.
   */
  async refreshKeyModels(keyName: string): Promise<void> {
    await this.dismissToasts()
    const refreshBtn = this.getKeyRefreshModelsBtn(keyName)
    await refreshBtn.scrollIntoViewIfNeeded()
    await refreshBtn.click()
    await this.waitForSuccessToast('refreshed')
  }

  /**
   * Get the count of keys in the table
   */
  async getKeyCount(): Promise<number> {
    const rows = this.keysTable.locator('tbody tr')
    const count = await rows.count()

    if (count === 0) {
      return 0
    }

    // Check if it's the "No keys found" row
    const firstRowText = await rows.first().textContent()
    if (firstRowText?.includes('No keys found')) {
      return 0
    }

    return count
  }

  /**
   * Helper to get base provider label for select
   */
  private getBaseProviderLabel(type: string): string {
    const labels: Record<string, string> = {
      openai: 'OpenAI',
      anthropic: 'Anthropic',
      gemini: 'Gemini',
      cohere: 'Cohere',
      bedrock: 'AWS Bedrock',
      typesafe: 'TypeSafe',
    }
    return labels[type] || type
  }

  // ============================================
  // Provider Configuration Methods
  // ============================================

  /**
   * Open the provider configuration sheet
   */
  async openConfigSheet(): Promise<void> {
    // If the config sheet is already open, just return
    const dialog = this.page.locator('[role="dialog"]')
    if (await dialog.isVisible().catch(() => false)) {
      return
    }
    const editConfigBtn = this.page.getByRole('button', { name: /Edit Provider Config/i })
    await editConfigBtn.waitFor({ state: 'visible', timeout: 10000 })
    await editConfigBtn.click()
    // Wait for the sheet to appear (SheetContent renders with role="dialog")
    await dialog.waitFor({ state: 'visible' })
    await this.waitForSheetAnimation()
  }

  /**
   * Select a configuration tab
   */
  async selectConfigTab(tabName: 'network' | 'proxy' | 'performance' | 'governance' | 'debugging' | 'labels' | 'tools'): Promise<void> {
    await this.openConfigSheet()

    const tab = this.page.getByTestId(`provider-tab-${tabName}`)
    // Tabs that do not fit the sheet width are moved into the tab list's overflow menu.
    if (!(await tab.isVisible().catch(() => false))) {
      const overflow = this.page.getByTestId('tabs-overflow-trigger')
      if (await overflow.isVisible().catch(() => false)) {
        const labels: Record<string, string> = {
          network: 'Network',
          proxy: 'Proxy',
          performance: 'Performance',
          governance: 'Governance',
          debugging: 'Debugging',
          labels: 'Metadata & Tags',
        }
        await overflow.click()
        await this.page.getByRole('menuitem', { name: labels[tabName] }).click()
        await this.page.waitForTimeout(300)
        return
      }
    }
    await tab.click()
    await this.page.waitForTimeout(300)
  }

  // ============================================
  // Metadata & Tags
  // ============================================

  /**
   * Add tags in the open Metadata & Tags tab. Each tag is committed with Enter.
   */
  async addProviderTags(tags: string[]): Promise<void> {
    const input = this.page.getByTestId('provider-labels-tags-input')
    for (const tag of tags) {
      await input.fill(tag)
      await input.press('Enter')
    }
  }

  /**
   * Remove one tag in the open Metadata & Tags tab.
   */
  async removeProviderTag(tag: string): Promise<void> {
    await this.page.getByTestId('provider-config-labels-content').getByRole('button', { name: `Remove ${tag}` }).click()
  }

  /**
   * Set metadata entries in the open Metadata & Tags tab. An existing key gets its value
   * replaced; a new key is typed into the table's trailing empty row.
   */
  async setProviderMetadata(entries: Record<string, string>): Promise<void> {
    const section = this.page.getByTestId('provider-labels-metadata-section')
    const keyInputs = section.locator('input[data-column="key"]')
    for (const [key, value] of Object.entries(entries)) {
      let row = -1
      const count = await keyInputs.count()
      for (let i = 0; i < count; i++) {
        if ((await keyInputs.nth(i).inputValue()) === key) row = i
      }
      if (row === -1) {
        row = count - 1
        await keyInputs.nth(row).fill(key)
      }
      const valueInput = section.locator('input[data-column="value"]').nth(row)
      await valueInput.fill(value)
      await expect(valueInput).toHaveValue(value)
    }
  }

  /**
   * Save the Metadata & Tags tab and wait for the success toast.
   */
  async saveProviderLabels(): Promise<void> {
    await this.page.getByTestId('provider-labels-save-button').click()
    await this.waitForSuccessToast()
  }

  /**
   * Get the save button for the current config tab
   */
  getConfigSaveBtn(configType: 'network' | 'proxy' | 'performance' | 'governance' | 'debugging'): Locator {
    const buttonNames: Record<string, string> = {
      network: 'Save Network Configuration',
      proxy: 'Save Proxy Configuration',
      performance: 'Save Performance Configuration',
      governance: 'Save Governance Configuration',
      debugging: 'Save Debugging Configuration',
    }
    return this.page.getByRole('button', { name: buttonNames[configType] })
  }

  // ============================================
  // Performance Configuration
  // ============================================

  /**
   * Get concurrency input
   */
  getConcurrencyInput(): Locator {
    return this.page.getByLabel('Concurrency')
  }

  /**
   * Get buffer size input
   */
  getBufferSizeInput(): Locator {
    return this.page.getByLabel('Buffer Size')
  }

  /**
   * Get raw request switch (Debugging tab: "Send Back Raw Request")
   */
  getRawRequestSwitch(): Locator {
    return this.page.getByLabel('Send Back Raw Request').locator('..').locator('button[role="switch"]')
  }

  /**
   * Get raw response switch (Debugging tab: "Send Back Raw Response")
   */
  getRawResponseSwitch(): Locator {
    return this.page.getByLabel('Send Back Raw Response').locator('..').locator('button[role="switch"]')
  }

  /**
   * Fill a React controlled number input by using the native value setter
   * and dispatching an input event. This bypasses React's value tracker
   * to reliably update controlled input components.
   */
  async fillNumberInput(input: Locator, value: string): Promise<void> {
    await input.click()
    await input.press('ControlOrMeta+a')
    await input.pressSequentially(value)
    await input.blur()
  }

  /**
   * Save performance configuration and wait for success toast
   */
  async savePerformanceConfig(): Promise<void> {
    const saveBtn = this.getConfigSaveBtn('performance')
    await saveBtn.click()
    await this.waitForSuccessToast()
  }


  /**
   * Save network configuration and wait for success toast
   */
  async saveNetworkConfig(): Promise<void> {
    const saveBtn = this.getConfigSaveBtn('network')
    await saveBtn.click()
    await this.waitForSuccessToast()
  }

  /**
   * Save debugging configuration and wait for success toast
   */
  async saveDebuggingConfig(): Promise<void> {
    const saveBtn = this.getConfigSaveBtn('debugging')
    await saveBtn.click()
    await this.waitForSuccessToast()
  }

  /**
   * Set performance configuration (concurrency, buffer size only).
   * For raw request/response toggles use setDebuggingConfig.
   */
  async setPerformanceConfig(config: {
    concurrency?: number
    bufferSize?: number
  }): Promise<void> {
    await this.selectConfigTab('performance')

    if (config.concurrency !== undefined) {
      const input = this.getConcurrencyInput()
      await this.fillNumberInput(input, String(config.concurrency))
    }

    if (config.bufferSize !== undefined) {
      const input = this.getBufferSizeInput()
      await this.fillNumberInput(input, String(config.bufferSize))
    }
  }

  /**
   * Set debugging configuration (raw request/response toggles).
   */
  async setDebuggingConfig(config: { rawRequest?: boolean; rawResponse?: boolean }): Promise<void> {
    await this.selectConfigTab('debugging')

    if (config.rawRequest !== undefined) {
      const switchEl = this.getRawRequestSwitch()
      const isChecked = (await switchEl.getAttribute('data-state')) === 'checked'
      if (isChecked !== config.rawRequest) {
        await switchEl.click()
      }
    }

    if (config.rawResponse !== undefined) {
      const switchEl = this.getRawResponseSwitch()
      const isChecked = (await switchEl.getAttribute('data-state')) === 'checked'
      if (isChecked !== config.rawResponse) {
        await switchEl.click()
      }
    }
  }

  // ============================================
  // Proxy Configuration
  // ============================================

  /**
   * Get proxy type select
   */
  getProxyTypeSelect(): Locator {
    return this.page.getByLabel('Proxy Type').locator('..').locator('button[role="combobox"]')
  }

  /**
   * Set proxy configuration
   */
  async setProxyConfig(config: {
    type: 'http' | 'socks5' | 'environment' | 'none'
    url?: string
    username?: string
    password?: string
  }): Promise<void> {
    await this.selectConfigTab('proxy')

    // Select proxy type
    const proxySelect = this.getProxyTypeSelect()
    await proxySelect.click()
    await this.page.getByRole('option', { name: new RegExp(config.type, 'i') }).click()

    // Fill additional fields if not 'none' or 'environment'
    if (config.type === 'http' || config.type === 'socks5') {
      if (config.url) {
        await this.page.getByLabel('Proxy URL').fill(config.url)
      }
      if (config.username) {
        await this.page.getByLabel('Username').fill(config.username)
      }
      if (config.password) {
        await this.page.getByLabel('Password').fill(config.password)
      }
    }
  }

  // ============================================
  // Network Configuration
  // ============================================

  /**
   * Set network configuration
   */
  async setNetworkConfig(config: {
    baseUrl?: string
    timeout?: number
    maxRetries?: number
    initialBackoff?: number
    maxBackoff?: number
  }): Promise<void> {
    await this.selectConfigTab('network')

    if (config.baseUrl !== undefined) {
      const input = this.page.getByLabel(/Base URL/i)
      await input.clear()
      await input.fill(config.baseUrl)
    }

    if (config.timeout !== undefined) {
      const input = this.page.getByLabel(/Timeout/i)
      await input.clear()
      await input.fill(String(config.timeout))
    }

    if (config.maxRetries !== undefined) {
      const input = this.page.getByLabel(/Max Retries/i)
      await input.clear()
      await input.fill(String(config.maxRetries))
    }

    if (config.initialBackoff !== undefined) {
      const input = this.page.getByLabel(/Initial Backoff/i)
      await input.clear()
      await input.fill(String(config.initialBackoff))
    }

    if (config.maxBackoff !== undefined) {
      const input = this.page.getByLabel(/Max Backoff/i)
      await input.clear()
      await input.fill(String(config.maxBackoff))
    }
  }

  // ============================================
  // Governance Configuration (Budget/Rate Limits)
  // ============================================

  /**
   * Set governance configuration (budget and rate limits)
   */
  async setGovernanceConfig(config: {
    aligned?: boolean
    budgets?: Array<{
      amount?: number
      resetPeriod?: string
    }>
    tokenLimit?: number
    requestLimit?: number
  }): Promise<void> {
    await this.selectConfigTab('governance')

    if (config.budgets) {
      const budgetLines = this.page.locator('[data-testid^="provider-governance-budgets-line-"]')
      let existingCount = await budgetLines.count()

      while (existingCount < config.budgets.length) {
        await this.page.getByTestId('provider-governance-budgets-add-btn').click()
        existingCount += 1
      }

      while (existingCount > config.budgets.length) {
        existingCount -= 1
        await this.page.getByTestId(`provider-governance-budgets-remove-${existingCount}`).click()
      }

      for (const [index, budget] of config.budgets.entries()) {
        const amountInput = this.page.getByTestId(`provider-governance-budgets-amount-${index}`)
        await amountInput.click()
        await amountInput.fill('')
        if (budget.amount !== undefined) {
          await amountInput.pressSequentially(String(budget.amount))
        }

        if (budget.resetPeriod) {
          const budgetLine = this.page.getByTestId(`provider-governance-budgets-line-${index}`)
          const resetPeriodLabel = resetPeriodLabels[budget.resetPeriod] ?? budget.resetPeriod
          await budgetLine.getByRole('combobox').click()
          await this.page.getByRole('option', { name: resetPeriodLabel }).click()
        }
      }

      if (config.aligned !== undefined && config.budgets.length > 0) {
        const switchEl = this.page.getByTestId('provider-governance-calendar-aligned-switch')
        const isChecked = (await switchEl.getAttribute('data-state')) === 'checked'
        if (isChecked !== config.aligned) {
          await switchEl.click()
        }
      }
    }

    if (config.tokenLimit !== undefined) {
      const input = this.page.locator('#providerTokenMaxLimit')
      await input.clear()
      await input.fill(String(config.tokenLimit))
    }

    if (config.requestLimit !== undefined) {
      const input = this.page.locator('#providerRequestMaxLimit')
      await input.clear()
      await input.fill(String(config.requestLimit))
    }
  }

  /**
   * Check if governance tab is visible (depends on permissions)
   */
  async isGovernanceTabVisible(): Promise<boolean> {
    await this.openConfigSheet()
    const tab = this.page.getByTestId('provider-tab-governance')
    return await tab.isVisible().catch(() => false)
  }

}
