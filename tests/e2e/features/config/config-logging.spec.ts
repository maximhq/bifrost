import { expect, test } from '../../core/fixtures/base.fixture'
import type { Page } from '@playwright/test'
import { ConfigSettingsPage, ConfigSettingsState } from './pages/config-settings.page'

test.describe('Logging Settings', () => {
  // Run all config tests serially to avoid parallel writes to the same config/store
  test.describe.configure({ mode: 'serial' })

  let originalState: ConfigSettingsState

  test.beforeEach(async ({ configSettingsPage }) => {
    await configSettingsPage.goto('logging')
    // Capture original state for restoration
    originalState = await configSettingsPage.getCurrentSettings('logging')
  })

  test.afterEach(async ({ configSettingsPage }) => {
    // Restore original settings. Reload first, so the restore compares the
    // snapshot against what is saved, not against edits a failed test left on
    // the page, and puts back whatever the test did persist.
    if (originalState) {
      await configSettingsPage.goto('logging')
      await configSettingsPage.restoreSettings(originalState)
    }
  })

  test('should display logging settings controls', async ({ configSettingsPage }) => {
    // Check for main logging controls
    await expect(configSettingsPage.page.getByText(/Enable Logs/i)).toBeVisible()
    await expect(configSettingsPage.page.getByText('Log Retention Days', { exact: true })).toBeVisible()
    await expect(configSettingsPage.hideDeletedVirtualKeysInFiltersSwitch).toBeVisible()
  })

  test('should toggle hide deleted virtual keys in filters', async ({ configSettingsPage }) => {
    const initialState = await configSettingsPage.getSwitchState(configSettingsPage.hideDeletedVirtualKeysInFiltersSwitch)

    await configSettingsPage.toggleHideDeletedVirtualKeysInFilters()

    const newState = await configSettingsPage.getSwitchState(configSettingsPage.hideDeletedVirtualKeysInFiltersSwitch)
    expect(newState).toBe(!initialState)

    const hasChanges = await configSettingsPage.hasPendingChanges()
    expect(hasChanges).toBe(true)
  })

  test('should save and persist hide deleted virtual keys in filters toggle', async ({ configSettingsPage }) => {
    const initialState = await configSettingsPage.getSwitchState(configSettingsPage.hideDeletedVirtualKeysInFiltersSwitch)

    await configSettingsPage.toggleHideDeletedVirtualKeysInFilters()
    await configSettingsPage.saveSettings()
    await configSettingsPage.goto('logging')

    const expectedState = !initialState
    await expect(configSettingsPage.hideDeletedVirtualKeysInFiltersSwitch).toHaveAttribute(
      'data-state',
      expectedState ? 'checked' : 'unchecked'
    )
  })

  test('should display workspace logging headers textarea when available', async ({ configSettingsPage }) => {
    const isVisible = await configSettingsPage.workspaceLoggingHeadersTextarea.isVisible().catch(() => false)
    if (isVisible) {
      await expect(configSettingsPage.workspaceLoggingHeadersTextarea).toBeVisible()
    } else {
      test.skip(true, 'Workspace logging headers not available (depends on log connector)')
    }
  })

  test('should toggle content logging when available', async ({ configSettingsPage }) => {
    // Check if the switch is available (depends on logs being connected)
    const disableContentLoggingVisible = await configSettingsPage.disableContentLoggingSwitch.isVisible().catch(() => false)

    if (disableContentLoggingVisible) {
      const initialState = await configSettingsPage.getSwitchState(configSettingsPage.disableContentLoggingSwitch)

      await configSettingsPage.toggleDisableContentLogging()

      const newState = await configSettingsPage.getSwitchState(configSettingsPage.disableContentLoggingSwitch)
      expect(newState).toBe(!initialState)
    } else {
      // Skip if logging not available
      test.skip()
    }
  })

  test('should save and persist content logging toggle when available', async ({ configSettingsPage }) => {
    // Check if the switch is available (depends on logs being connected)
    const disableContentLoggingVisible = await configSettingsPage.disableContentLoggingSwitch.isVisible().catch(() => false)

    if (disableContentLoggingVisible) {
      const initialState = await configSettingsPage.getSwitchState(configSettingsPage.disableContentLoggingSwitch)

      // Toggle
      await configSettingsPage.toggleDisableContentLogging()

      // Save
      await configSettingsPage.saveSettings()

      // Reload the page
      await configSettingsPage.goto('logging')

      // Verify change persisted
      const savedState = await configSettingsPage.getSwitchState(configSettingsPage.disableContentLoggingSwitch)
      expect(savedState).toBe(!initialState)
    } else {
      // Skip if logging not available
      test.skip()
    }
  })

  test('should change log retention days', async ({ configSettingsPage }) => {
    const retentionInput = configSettingsPage.logRetentionDaysInput
    const isVisible = await retentionInput.isVisible().catch(() => false)

    if (isVisible) {
      const originalValue = await retentionInput.inputValue()
      const newValue = originalValue === '30' ? '60' : '30'

      await retentionInput.clear()
      await retentionInput.fill(newValue)

      const currentValue = await retentionInput.inputValue()
      expect(currentValue).toBe(newValue)

      // Verify changes are pending
      const hasChanges = await configSettingsPage.hasPendingChanges()
      expect(hasChanges).toBe(true)
    }
  })

  test('should save and persist log retention days', async ({ configSettingsPage }) => {
    const retentionInput = configSettingsPage.logRetentionDaysInput
    const isVisible = await retentionInput.isVisible().catch(() => false)

    if (isVisible) {
      const originalValue = await retentionInput.inputValue()
      const newValue = originalValue === '30' ? '60' : '30'

      // Change value
      await retentionInput.clear()
      await retentionInput.fill(newValue)

      // Save
      await configSettingsPage.saveSettings()

      // Reload the page
      await configSettingsPage.goto('logging')

      // Verify change persisted
      const savedValue = await retentionInput.inputValue()
      expect(savedValue).toBe(newValue)
    }
  })
  test.describe('object storage tags', () => {
    // The E2E server runs without object storage, which leaves the tag editor read-only. Saving tags needs no
    // object storage, so only the config reads report it as connected.
    test.beforeEach(async ({ configSettingsPage }) => {
      await configSettingsPage.page.route('**/api/config*', async route => {
        if (route.request().method() !== 'GET') {
          await route.fallback()
          return
        }
        const response = await route.fetch()
        const body = await response.json()
        await route.fulfill({ response, json: { ...body, is_object_storage_connected: true } })
      })
      await configSettingsPage.goto('logging')
      // The outer snapshot was taken before the mock, when the connectivity-gated switches read differently.
      // Recapture under the same conditions the restore will run in, so a test never saves an unrelated setting.
      originalState = await configSettingsPage.getCurrentSettings('logging')
    })

    const rowKeys = (page: Page, table: string) => page.locator(`[data-testid^="object-tags-${table}-key-"]`)

    // Tables a test may have saved tags on; reset in afterEach so cleanup gets the teardown budget even when
    // the test itself timed out after its save.
    let touchedTables: string[] = []

    // A table already customised on this server is left alone, so a run never overwrites real config.
    const openDefaultTable = async (page: Page, table: string) => {
      await expect(page.getByTestId('object-storage-tags-section')).toBeVisible()
      await page.getByTestId(`object-tags-tab-${table}`).click()
      test.skip(await page.getByTestId(`object-tags-${table}-reset`).isVisible(), `${table} tags are already customised on this server`)
      touchedTables.push(table)
    }

    // Cleanup logs its own failure, so it never replaces the error that failed the test.
    const resetTable = async (configSettingsPage: ConfigSettingsPage, table: string) => {
      try {
        await configSettingsPage.goto('logging')
        await configSettingsPage.page.getByTestId(`object-tags-tab-${table}`).click()
        const reset = configSettingsPage.page.getByTestId(`object-tags-${table}-reset`)
        if (await reset.isVisible()) {
          await reset.click()
          await configSettingsPage.saveSettings()
        }
      } catch (error) {
        console.error(`failed to reset ${table} object storage tags:`, error)
      }
    }

    test.afterEach(async ({ configSettingsPage }) => {
      const tables = touchedTables
      touchedTables = []
      for (const table of tables) {
        await resetTable(configSettingsPage, table)
      }
    })

    test('should save, reload and reset a custom tag', async ({ configSettingsPage }) => {
      const page = configSettingsPage.page
      await openDefaultTable(page, 'relay_logs')
      const index = await rowKeys(page, 'relay_logs').count()
      await page.getByTestId('object-tags-relay_logs-add').click()
      await page.getByTestId(`object-tags-relay_logs-key-${index}`).fill('e2e_team')
      await page.getByTestId(`object-tags-relay_logs-value-${index}`).fill('platform')
      await configSettingsPage.saveSettings()

      await configSettingsPage.goto('logging')
      await page.getByTestId('object-tags-tab-relay_logs').click()
      await expect(page.getByTestId(`object-tags-relay_logs-key-${index}`)).toHaveValue('e2e_team')
      await expect(page.getByTestId(`object-tags-relay_logs-value-${index}`)).toHaveValue('platform')

      await page.getByTestId('object-tags-relay_logs-reset').click()
      await expect(rowKeys(page, 'relay_logs')).toHaveCount(index)
      await configSettingsPage.saveSettings()
      await configSettingsPage.goto('logging')
      await page.getByTestId('object-tags-tab-relay_logs').click()
      await expect(page.getByTestId('object-tags-relay_logs-reset')).toBeHidden()
      await expect(rowKeys(page, 'relay_logs')).toHaveCount(index)
    })

    test('should keep an emptied table across a save', async ({ configSettingsPage }) => {
      const page = configSettingsPage.page
      await openDefaultTable(page, 'mcp_logs')
      while ((await rowKeys(page, 'mcp_logs').count()) > 0) {
        await page.getByTestId('object-tags-mcp_logs-remove-0').click()
      }
      await configSettingsPage.saveSettings()

      await configSettingsPage.goto('logging')
      await page.getByTestId('object-tags-tab-mcp_logs').click()
      await expect(rowKeys(page, 'mcp_logs')).toHaveCount(0)
      await expect(page.getByTestId('object-tags-mcp_logs-reset')).toBeVisible()
    })

    test('should block saving keys that share an Azure metadata name', async ({ configSettingsPage }) => {
      const page = configSettingsPage.page
      await openDefaultTable(page, 'agent_logs')
      const index = await rowKeys(page, 'agent_logs').count()
      await page.getByTestId('object-tags-agent_logs-add').click()
      await page.getByTestId(`object-tags-agent_logs-key-${index}`).fill('cost.center')
      await page.getByTestId(`object-tags-agent_logs-value-${index}`).fill('a')
      await page.getByTestId('object-tags-agent_logs-add').click()
      await page.getByTestId(`object-tags-agent_logs-key-${index + 1}`).fill('Cost_Center')
      await page.getByTestId(`object-tags-agent_logs-value-${index + 1}`).fill('b')

      await expect(page.getByTestId(`object-tags-agent_logs-key-${index}`)).toHaveAttribute('aria-invalid', 'true')
      await expect(page.getByTestId(`object-tags-agent_logs-key-${index + 1}`)).toHaveAttribute('aria-invalid', 'true')
      // The invalid input names its message, so assistive tech reads the error with the field.
      await expect(page.getByTestId(`object-tags-agent_logs-key-${index}`)).toHaveAttribute('aria-describedby', `object-tags-agent_logs-error-${index}`)
      await expect(page.locator(`#object-tags-agent_logs-error-${index}`)).toBeVisible()
      await expect(configSettingsPage.saveBtn).toBeDisabled()

      await page.getByTestId('object-tags-tab-logs').click()
      await expect(page.getByTestId('object-tags-tab-agent_logs-error')).toBeVisible()
      await expect(page.getByTestId('object-tags-tab-logs-error')).toHaveCount(0)
    })
  })

  test('should save, persist and clear vector retention days', async ({ configSettingsPage }) => {
    const vectorInput = configSettingsPage.vectorRetentionDaysInput
    await expect(vectorInput).toBeVisible()

    const newValue = (await vectorInput.inputValue()) === '7' ? '14' : '7'
    await vectorInput.fill(newValue)
    expect(await configSettingsPage.hasPendingChanges()).toBe(true)
    await configSettingsPage.saveSettings()

    await configSettingsPage.goto('logging')
    await expect(vectorInput).toHaveValue(newValue)

    // A fraction is not a day count: it is not read as its leading integer.
    await vectorInput.fill('7.5')
    await expect(vectorInput).toHaveValue('')

    // Longer than the server can hold: an inline error, and no save.
    await vectorInput.fill('106752')
    await expect(configSettingsPage.page.getByTestId('workspace-vector-retention-days-error')).toBeVisible()
    await expect(configSettingsPage.page.getByRole('button', { name: 'Save Changes' })).toBeDisabled()
    await vectorInput.fill('106751')
    await expect(configSettingsPage.page.getByTestId('workspace-vector-retention-days-error')).toHaveCount(0)

    // A blank field means "same as logs" and is stored as 0, which renders blank again.
    await vectorInput.fill('')
    await configSettingsPage.saveSettings()

    await configSettingsPage.goto('logging')
    await expect(vectorInput).toHaveValue('')
  })

  test('should save, persist and clear the vector storage limit', async ({ configSettingsPage }) => {
    const capInput = configSettingsPage.vectorMaxSizeInput
    await expect(capInput).toBeVisible()
    await expect(capInput).toHaveAttribute('placeholder', 'No limit')

    const newValue = (await capInput.inputValue()) === '2048' ? '4096' : '2048'
    await capInput.fill(newValue)
    expect(await configSettingsPage.hasPendingChanges()).toBe(true)
    await configSettingsPage.saveSettings()

    await configSettingsPage.goto('logging')
    await expect(capInput).toHaveValue(newValue)

    // A fraction is refused with an error, not stored as 0, which would turn
    // the limit off.
    await capInput.fill('1.5')
    await expect(configSettingsPage.page.getByTestId('workspace-vector-max-size-mb-error')).toBeVisible()
    await expect(configSettingsPage.page.getByRole('button', { name: 'Save Changes' })).toBeDisabled()
    await capInput.fill(newValue)
    await expect(configSettingsPage.page.getByTestId('workspace-vector-max-size-mb-error')).toHaveCount(0)

    // A blank field means no limit and is stored as 0, which renders blank again.
    await capInput.fill('')
    await configSettingsPage.saveSettings()

    await configSettingsPage.goto('logging')
    await expect(capInput).toHaveValue('')
  })
})
