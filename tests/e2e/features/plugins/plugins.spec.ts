import { expect, test } from '../../core/fixtures/base.fixture'
import { createPluginData } from './plugins.data'
import { ensureTestPluginExists } from './plugins-test-helper'
import { expectListLoadError } from '../../core/utils/test-helpers'
import type { PluginsPage } from './pages/plugins.page'

// Track created plugins for cleanup
const createdPlugins: string[] = []

test.describe('Plugins', () => {
  test.beforeEach(async ({ pluginsPage }) => {
    await pluginsPage.goto()
    // Ensure sheet is closed before each test (in case it was left open)
    await pluginsPage.ensureSheetClosed()
  })

  test.afterEach(async ({ pluginsPage }) => {
    // Clean up any plugins created during tests
    for (const pluginName of [...createdPlugins]) {
      try {
        const exists = await pluginsPage.pluginExists(pluginName)
        if (exists) {
          await pluginsPage.deletePlugin(pluginName)
        }
      } catch {
        // Ignore cleanup errors
      }
    }
    // Clear the array
    createdPlugins.length = 0
  })

  test.describe('Plugin Display', () => {
    test('should display plugins table', async ({ pluginsPage }) => {
      // Ensure at least one plugin exists so the table (sidebar) is shown
      const count = await pluginsPage.getPluginCount()
      if (count === 0) {
        const pluginData = createPluginData({ name: `e2e-display-table-${Date.now()}` })
        const created = await pluginsPage.createPlugin(pluginData)
        if (!created) {
          test.skip(true, 'Backend rejected plugin creation (failed to load .so)')
          return
        }
        createdPlugins.push(pluginData.name)
      }
      // Plugins page has a sidebar (aliased as table), not a traditional table
      await expect(pluginsPage.table).toBeVisible()
    })

    test('should display create plugin button', async ({ pluginsPage }) => {
      await expect(pluginsPage.createBtn).toBeVisible()
    })

    test('should show empty state or plugin list', async ({ pluginsPage }) => {
      const count = await pluginsPage.getPluginCount()
      const emptyState = pluginsPage.page.getByTestId('plugins-empty-state')
      const isEmptyStateVisible = await emptyState.isVisible().catch(() => false)

      if (count === 0) {
        expect(isEmptyStateVisible).toBe(true)
      } else {
        expect(count).toBeGreaterThan(0)
        expect(isEmptyStateVisible).toBe(false)
      }
    })
  })

  test.describe('CRUD Operations', () => {
    test('should create a basic plugin', async ({ pluginsPage }) => {
      const pluginData = createPluginData({
        name: `e2e-test-plugin-${Date.now()}`,
      })
      createdPlugins.push(pluginData.name) // Track for cleanup

      const created = await pluginsPage.createPlugin(pluginData)
      if (!created) {
        test.skip(true, 'Backend rejected plugin creation (failed to load .so)')
        return
      }

      const pluginExists = await pluginsPage.pluginExists(pluginData.name)
      expect(pluginExists).toBe(true)
    })

    test('should create a disabled plugin', async ({ pluginsPage }) => {
      const pluginData = createPluginData({
        name: `disabled-plugin-${Date.now()}`,
        enabled: false,
      })
      createdPlugins.push(pluginData.name) // Track for cleanup

      const created = await pluginsPage.createPlugin(pluginData)
      if (!created) {
        test.skip(true, 'Backend rejected plugin creation (failed to load .so)')
        return
      }

      const pluginExists = await pluginsPage.pluginExists(pluginData.name)
      expect(pluginExists).toBe(true)

      // Note: Plugins are created with enabled=true by default
      // We need to disable it after creation
      const initialState = await pluginsPage.getPluginEnabledState(pluginData.name)
      expect(initialState).toBe(true) // Created enabled by default

      // Now disable it
      await pluginsPage.togglePluginEnabled(pluginData.name)
      const isEnabled = await pluginsPage.getPluginEnabledState(pluginData.name)
      expect(isEnabled).toBe(false)
    })

    test('should toggle plugin enabled state', async ({ pluginsPage }) => {
      const originalName = `edit-test-plugin-${Date.now()}`
      const pluginData = createPluginData({ name: originalName })
      createdPlugins.push(originalName) // Track for cleanup

      const created = await pluginsPage.createPlugin(pluginData)
      if (!created) {
        test.skip(true, 'Backend rejected plugin creation (failed to load .so)')
        return
      }

      // Verify plugin exists; we verify editability via enabled-state toggling (name is read-only after creation)
      const pluginExists = await pluginsPage.pluginExists(originalName)
      expect(pluginExists).toBe(true)

      // Toggle enabled state to verify the plugin is editable
      const initialState = await pluginsPage.getPluginEnabledState(originalName)
      await pluginsPage.togglePluginEnabled(originalName)
      const newState = await pluginsPage.getPluginEnabledState(originalName)
      expect(newState).not.toBe(initialState)
    })

    test('should delete plugin', async ({ pluginsPage }) => {
      const pluginData = createPluginData({
        name: `delete-test-plugin-${Date.now()}`,
      })
      createdPlugins.push(pluginData.name) // Track for cleanup (in case test fails before delete)

      const created = await pluginsPage.createPlugin(pluginData)
      if (!created) {
        test.skip(true, 'Backend rejected plugin creation (failed to load .so)')
        return
      }

      // Verify it exists
      let pluginExists = await pluginsPage.pluginExists(pluginData.name)
      expect(pluginExists).toBe(true)

      // Delete it
      await pluginsPage.deletePlugin(pluginData.name)

      // Verify it's gone
      pluginExists = await pluginsPage.pluginExists(pluginData.name)
      expect(pluginExists).toBe(false)
    })

    test('should change plugin enabled state when toggled', async ({ pluginsPage }) => {
      const pluginData = createPluginData({
        name: `toggle-test-plugin-${Date.now()}`,
        enabled: true,
      })
      createdPlugins.push(pluginData.name) // Track for cleanup

      const created = await pluginsPage.createPlugin(pluginData)
      if (!created) {
        test.skip(true, 'Backend rejected plugin creation (failed to load .so)')
        return
      }

      // Get initial state
      const initialState = await pluginsPage.getPluginEnabledState(pluginData.name)

      // Toggle state
      await pluginsPage.togglePluginEnabled(pluginData.name)

      // Verify state changed
      const newState = await pluginsPage.getPluginEnabledState(pluginData.name)
      expect(newState).not.toBe(initialState)
    })
  })

  test.describe('Form Validation', () => {
    test('should require name for plugin', async ({ pluginsPage }) => {
      await pluginsPage.dismissToasts()
      await pluginsPage.createBtn.click()
      await expect(pluginsPage.sheet).toBeVisible()
      await pluginsPage.waitForSheetAnimation()

      // Save button should be disabled when name is empty
      await expect(pluginsPage.saveBtn).toBeDisabled()

      await pluginsPage.cancelPlugin()
    })

    test('should cancel plugin creation', async ({ pluginsPage }) => {
      await pluginsPage.createBtn.click()
      await expect(pluginsPage.sheet).toBeVisible()

      // Fill some data (scope to sheet to avoid matching background form)
      const testName = `cancelled-plugin-${Date.now()}`
      const sheetNameInput = pluginsPage.sheet.getByRole('textbox', { name: /Plugin Name/i })
      await sheetNameInput.fill(testName)

      // Cancel
      await pluginsPage.cancelPlugin()

      // Sheet should close
      await expect(pluginsPage.sheet).not.toBeVisible()

      // Plugin should not exist
      const pluginExists = await pluginsPage.pluginExists(testName)
      expect(pluginExists).toBe(false)
    })

    test('should open and close plugin sheet', async ({ pluginsPage }) => {
      // Open sheet
      await pluginsPage.createBtn.click()
      await expect(pluginsPage.sheet).toBeVisible()

      // Close sheet
      await pluginsPage.cancelPlugin()
      await expect(pluginsPage.sheet).not.toBeVisible()
    })
  })

  test.describe('Error Handling', () => {
    test('should handle duplicate plugin name gracefully', async ({ pluginsPage }) => {
      const pluginName = `duplicate-test-${Date.now()}`
      const pluginData = createPluginData({ name: pluginName })
      createdPlugins.push(pluginName) // Track for cleanup

      // Create first plugin
      const created = await pluginsPage.createPlugin(pluginData)
      if (!created) {
        test.skip(true, 'Backend rejected plugin creation (failed to load .so)')
        return
      }
      expect(await pluginsPage.pluginExists(pluginName)).toBe(true)

      // Try to create duplicate
      await pluginsPage.dismissToasts()
      await pluginsPage.createBtn.click()
      await expect(pluginsPage.sheet).toBeVisible()
      await pluginsPage.waitForSheetAnimation()
      // Scope to sheet to avoid matching background form
      const sheetNameInput = pluginsPage.sheet.getByRole('textbox', { name: /Plugin Name/i })
      const sheetPathInput = pluginsPage.sheet.getByRole('textbox', { name: /Plugin Path/i })
      await sheetNameInput.fill(pluginName)
      await sheetPathInput.fill(ensureTestPluginExists()) // Path is required; use same path as build
      await pluginsPage.saveBtn.click()

      // Duplicate creation should be rejected: either sheet stays open with error OR error toast appears
      const inlineError = pluginsPage.sheet.locator('[role="alert"], .text-destructive').first()
      const errorToast = pluginsPage.page.locator('[data-sonner-toast][data-type="error"]').first()
      await inlineError.or(errorToast).waitFor({ state: 'visible', timeout: 10000 })
      const hasInlineError = await inlineError.isVisible().catch(() => false)

      if (hasInlineError) {
        await expect(pluginsPage.sheet).toBeVisible()
        await expect(inlineError).toBeVisible()
        await pluginsPage.cancelPlugin()
      } else {
        await expect(errorToast).toBeVisible()
      }
    })

    test('should show the load error instead of the empty state when plugins fail to load', async ({ page }) => {
      await expectListLoadError(page, '/api/plugins', 'plugins-load-error', 'plugins-empty-state')
    })
  })

  test.describe('Plugin Configuration', () => {
    test('should view plugin details', async ({ pluginsPage }) => {
      const pluginData = createPluginData({
        name: `view-details-${Date.now()}`,
      })
      createdPlugins.push(pluginData.name)

      const created = await pluginsPage.createPlugin(pluginData)
      if (!created) {
        test.skip(true, 'Backend rejected plugin creation (failed to load .so)')
        return
      }

      // Click on the plugin to view details
      const pluginItem = pluginsPage.page.locator('button').filter({ hasText: pluginData.name })
      await pluginItem.click()

      // Should see plugin details/form
      const detailsVisible = await pluginsPage.page.locator('form, [role="tabpanel"]').isVisible().catch(() => false)
      expect(detailsVisible).toBe(true)
    })

    test('should edit plugin configuration', async ({ pluginsPage }) => {
      const pluginData = createPluginData({
        name: `edit-config-${Date.now()}`,
      })
      createdPlugins.push(pluginData.name)

      const created = await pluginsPage.createPlugin(pluginData)
      if (!created) {
        test.skip(true, 'Backend rejected plugin creation (failed to load .so)')
        return
      }

      // Get initial enabled state
      const initialState = await pluginsPage.getPluginEnabledState(pluginData.name)

      // Toggle enabled state (a form of editing)
      await pluginsPage.togglePluginEnabled(pluginData.name)

      // State should have changed
      const newState = await pluginsPage.getPluginEnabledState(pluginData.name)
      expect(newState).toBe(!initialState)
    })

    test('should validate plugin path', async ({ pluginsPage }) => {
      await pluginsPage.createBtn.click()
      await expect(pluginsPage.sheet).toBeVisible()
      await pluginsPage.waitForSheetAnimation()

      // Fill name
      const sheetNameInput = pluginsPage.sheet.getByRole('textbox', { name: /Plugin Name/i })
      await sheetNameInput.fill(`path-validation-${Date.now()}`)

      // Fill invalid path (doesn't start with / or http)
      const sheetPathInput = pluginsPage.sheet.getByRole('textbox', { name: /Plugin Path/i })
      await sheetPathInput.fill('invalid-path-no-extension')

      // Validation should disable the save button
      await expect(pluginsPage.saveBtn).toBeDisabled()

      // Validation message should be visible
      const validationMessage = pluginsPage.sheet.getByText(/valid absolute file path|valid path/i)
      await expect(validationMessage).toBeVisible()

      await pluginsPage.cancelPlugin()
    })

    test('should handle invalid plugin path', async ({ pluginsPage }) => {
      await pluginsPage.createBtn.click()
      await expect(pluginsPage.sheet).toBeVisible()
      await pluginsPage.waitForSheetAnimation()

      const sheetNameInput = pluginsPage.sheet.getByRole('textbox', { name: /Plugin Name/i })
      const sheetPathInput = pluginsPage.sheet.getByRole('textbox', { name: /Plugin Path/i })

      await sheetNameInput.fill(`invalid-plugin-${Date.now()}`)
      await sheetPathInput.fill('/nonexistent/path/to/plugin.so')

      // Try to save - this might succeed (path not validated until load) or fail
      await pluginsPage.saveBtn.click()

      // Wait for response
      await pluginsPage.page.waitForTimeout(1000)

      // Invalid path: sheet may close with error toast or stay open with error
      const inlineError = pluginsPage.sheet.locator('[role="alert"], .text-destructive').first()
      const errorToast = pluginsPage.page.locator('[data-sonner-toast][data-type="error"]').first()
      await inlineError.or(errorToast).waitFor({ state: 'visible', timeout: 10000 })
      const hasInlineError = await inlineError.isVisible().catch(() => false)

      if (hasInlineError) {
        await expect(pluginsPage.sheet).toBeVisible()
        await expect(inlineError).toBeVisible()
        await pluginsPage.cancelPlugin()
      } else {
        await expect(errorToast).toBeVisible()
      }
    })
  })

  test.describe('Starlark plugins', () => {
    const brokenScript = 'def pre_llm_hook(ctx, req)\n    pass\n'
    const editedScript =
      'def pre_llm_hook(ctx, req):\n    params = req.params\n    if params != None:\n        params.temperature = 0.3\n'

    async function getStoredPlugin(pluginsPage: PluginsPage, name: string) {
      return pluginsPage.page.request.get(`/api/plugins/${name}`)
    }

    async function installStarterPlugin(pluginsPage: PluginsPage, name: string) {
      await pluginsPage.openStarlarkInstallSheet(name)
      expect(await pluginsPage.getStarlarkScript()).toContain('def pre_llm_hook(ctx, req):')
      await pluginsPage.saveBtn.click()
      await pluginsPage.waitForSuccessToast()
      await pluginsPage.dismissToasts()
      await expect(pluginsPage.sheet).not.toBeVisible({ timeout: 10000 })
    }

    test('should install an inline Starlark plugin from the starter script', async ({ pluginsPage }) => {
      const name = `starlark-inline-${Date.now()}`
      createdPlugins.push(name)
      await installStarterPlugin(pluginsPage, name)

      const response = await getStoredPlugin(pluginsPage, name)
      expect(response.status(), await response.text()).toBe(200)
      const stored = await response.json()
      expect(stored.type).toBe('starlark')
      expect(stored.source).toContain('def pre_llm_hook(ctx, req):')
      expect(stored.path ?? null).toBeNull()

      await pluginsPage.selectPlugin(name)
      await expect(pluginsPage.page.getByTestId('plugin-kind-badge')).toHaveText('Starlark script')
      await expect(pluginsPage.starlarkEditor(pluginsPage.page.locator('form'))).toBeVisible()
    })

    test('should show a script that does not compile under the editor', async ({ pluginsPage }) => {
      const name = `starlark-broken-${Date.now()}`
      createdPlugins.push(name)
      await pluginsPage.openStarlarkInstallSheet(name)
      await pluginsPage.setStarlarkScript(brokenScript)
      await pluginsPage.saveBtn.click()

      const message = pluginsPage.sheet.getByText(/Invalid plugin: .*:2:/)
      await expect(message).toBeVisible({ timeout: 10000 })
      await expect(pluginsPage.sheet).toBeVisible()

      const response = await getStoredPlugin(pluginsPage, name)
      expect(response.status(), await response.text()).toBe(404)
      await pluginsPage.cancelPlugin()
    })

    test('should upload a .star file into the editor', async ({ pluginsPage }) => {
      await pluginsPage.openStarlarkInstallSheet(`starlark-upload-${Date.now()}`)
      await pluginsPage.uploadStarlarkFile('guard.star', editedScript)
      await expect.poll(() => pluginsPage.getStarlarkScript()).toBe(editedScript)

      await pluginsPage.uploadStarlarkFile('guard.py', 'x = 1\n')
      await expect(pluginsPage.getToast('error')).toContainText('Choose a .star file')
      expect(await pluginsPage.getStarlarkScript()).toBe(editedScript)
      await pluginsPage.cancelPlugin()
    })

    test('should not install while an uploaded file is still being read', async ({ pluginsPage }) => {
      await pluginsPage.openStarlarkInstallSheet(`starlark-upload-pending-${Date.now()}`)
      await expect(pluginsPage.saveBtn).toBeEnabled()
      await pluginsPage.holdFileReads()
      await pluginsPage.uploadStarlarkFile('guard.star', editedScript)
      await expect(pluginsPage.saveBtn).toBeDisabled()

      await pluginsPage.releaseFileReads()
      await expect.poll(() => pluginsPage.getStarlarkScript()).toBe(editedScript)
      await expect(pluginsPage.saveBtn).toBeEnabled()
      await pluginsPage.cancelPlugin()
    })

    test('should keep a script typed while an uploaded file is still being read', async ({ pluginsPage }) => {
      const typedScript = 'def pre_llm_hook(ctx, req):\n    req.model = "typed"\n'
      await pluginsPage.openStarlarkInstallSheet(`starlark-upload-typed-${Date.now()}`)
      await pluginsPage.holdFileReads()
      await pluginsPage.uploadStarlarkFile('guard.star', editedScript)
      await pluginsPage.setStarlarkScript(typedScript)

      await pluginsPage.releaseFileReads()
      // The read finishing after the edit must not replace it.
      await pluginsPage.page.waitForTimeout(500)
      expect(await pluginsPage.getStarlarkScript()).toBe(typedScript)
      await expect(pluginsPage.saveBtn).toBeEnabled()
      await pluginsPage.cancelPlugin()
    })

    test('should not put a file read for one plugin into another', async ({ pluginsPage }) => {
      const first = `starlark-upload-a-${Date.now()}`
      const second = `starlark-upload-b-${Date.now()}`
      createdPlugins.push(first, second)
      await installStarterPlugin(pluginsPage, first)
      await installStarterPlugin(pluginsPage, second)

      await pluginsPage.selectPlugin(first)
      const view = pluginsPage.page.locator('form')
      const saveBtn = pluginsPage.page.getByRole('button', { name: /Save Changes/i })
      await pluginsPage.holdFileReads()
      await pluginsPage.uploadStarlarkFile('guard.star', editedScript, view)
      await expect(saveBtn).toBeDisabled()

      await pluginsPage.selectPlugin(second)
      await pluginsPage.releaseFileReads()
      await pluginsPage.page.waitForTimeout(500)
      expect(await pluginsPage.getStarlarkScript(view)).toContain('def pre_llm_hook(ctx, req):')
      expect(await pluginsPage.getStarlarkScript(view)).not.toBe(editedScript)
      await expect(saveBtn).toBeDisabled() // nothing changed on the plugin now shown
      const response = await getStoredPlugin(pluginsPage, second)
      expect(response.status(), await response.text()).toBe(200)
      expect((await response.json()).source).not.toBe(editedScript)
    })

    test('should drop a file still being read when the form is reset', async ({ pluginsPage }) => {
      const name = `starlark-upload-reset-${Date.now()}`
      createdPlugins.push(name)
      await installStarterPlugin(pluginsPage, name)

      await pluginsPage.selectPlugin(name)
      const view = pluginsPage.page.locator('form')
      const saveBtn = pluginsPage.page.getByRole('button', { name: /Save Changes/i })
      const resetBtn = pluginsPage.page.getByRole('button', { name: /^Reset$/i })
      const stored = await pluginsPage.getStarlarkScript(view)
      await view.getByTestId('plugin-starlark-limit-max-steps-input').fill('5000')
      await pluginsPage.holdFileReads()
      await pluginsPage.uploadStarlarkFile('guard.star', editedScript, view)
      await expect(saveBtn).toBeDisabled()

      await resetBtn.click()
      await pluginsPage.releaseFileReads()
      // The read finishing after the reset must not bring the discarded file back.
      await pluginsPage.page.waitForTimeout(500)
      expect(await pluginsPage.getStarlarkScript(view)).toBe(stored)
      await expect(resetBtn).toBeDisabled()
      await expect(saveBtn).toBeDisabled()
    })

    test('should validate a Starlark script path and sha256', async ({ pluginsPage }) => {
      await pluginsPage.openStarlarkInstallSheet(`starlark-path-${Date.now()}`)
      await pluginsPage.sheet.getByTestId('plugin-source-mode-path').click()

      const pathInput = pluginsPage.sheet.getByTestId('plugin-source-path-input')
      await pathInput.fill('/opt/plugins/guard.py')
      await expect(pluginsPage.sheet.getByText(/absolute path to a \.star file/i)).toBeVisible()
      await expect(pluginsPage.saveBtn).toBeDisabled()

      await pathInput.fill('/opt/plugins/guard.star')
      await pluginsPage.sheet.getByTestId('plugin-source-sha256-input').fill('not-a-digest')
      await expect(pluginsPage.sheet.getByText(/64 hexadecimal characters/i).last()).toBeVisible()
      await expect(pluginsPage.saveBtn).toBeDisabled()

      await pluginsPage.sheet.getByTestId('plugin-source-sha256-input').fill('a'.repeat(64))
      await expect(pluginsPage.saveBtn).toBeEnabled()
      await pluginsPage.cancelPlugin()
    })

    test('should lock the Starlark script while a save is pending', async ({ pluginsPage }) => {
      const name = `starlark-saving-${Date.now()}`
      createdPlugins.push(name)
      await installStarterPlugin(pluginsPage, name)

      await pluginsPage.selectPlugin(name)
      const view = pluginsPage.page.locator('form')
      await pluginsPage.setStarlarkScript(editedScript, view)
      let release!: () => void
      const held = new Promise<void>((resolve) => (release = resolve))
      await pluginsPage.page.route(`**/api/plugins/${name}`, async (route) => {
        if (route.request().method() !== 'PUT') return route.fallback()
        await held
        await route.fallback()
      })
      await pluginsPage.page.getByRole('button', { name: /Save Changes/i }).click()

      // While the update is in flight, nothing typed into the editor could survive the reset that follows it.
      await expect.poll(() => pluginsPage.isStarlarkEditorReadOnly(view)).toBe(true)
      await expect(view.getByTestId('plugin-source-mode-path')).toBeDisabled()

      release()
      await pluginsPage.waitForSuccessToast()
      await pluginsPage.dismissToasts()
      await pluginsPage.page.unroute(`**/api/plugins/${name}`)
      await expect.poll(() => pluginsPage.isStarlarkEditorReadOnly(view)).toBe(false)
      const response = await getStoredPlugin(pluginsPage, name)
      expect(response.status(), await response.text()).toBe(200)
      expect((await response.json()).source).toBe(editedScript)
    })

    test('should edit a Starlark plugin script and keep it on a toggle', async ({ pluginsPage }) => {
      const name = `starlark-edit-${Date.now()}`
      createdPlugins.push(name)
      await installStarterPlugin(pluginsPage, name)

      await pluginsPage.selectPlugin(name)
      const view = pluginsPage.page.locator('form')
      await pluginsPage.setStarlarkScript(editedScript, view)
      const saveBtn = pluginsPage.page.getByRole('button', { name: /Save Changes/i })
      await expect(saveBtn).toBeEnabled({ timeout: 5000 })
      await saveBtn.click()
      await pluginsPage.waitForSuccessToast()
      await pluginsPage.dismissToasts()

      let response = await getStoredPlugin(pluginsPage, name)
      expect(response.status(), await response.text()).toBe(200)
      expect((await response.json()).source).toBe(editedScript)

      // Toggling the plugin sends no code fields; the stored script stays.
      await pluginsPage.togglePluginEnabled(name)
      response = await getStoredPlugin(pluginsPage, name)
      expect(response.status(), await response.text()).toBe(200)
      const stored = await response.json()
      expect(stored.enabled).toBe(false)
      expect(stored.type).toBe('starlark')
      expect(stored.source).toBe(editedScript)
    })
  })
})
