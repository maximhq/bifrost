import { expect, test } from '../../core/fixtures/base.fixture'
import { virtualKeysApi } from '../../core/actions/api'
import type { VirtualKeysPage } from './pages/virtual-keys.page'
import { createVirtualKeyWithMultipleProviders, createVirtualKeyWithProvider, SAMPLE_BUDGETS } from './virtual-keys.data'

async function skipIfConfigStoreMissing(virtualKeysPage: VirtualKeysPage): Promise<void> {
  const missingConfigStore = await virtualKeysPage.page
    .getByText('Config store setup is missing.')
    .isVisible({ timeout: 1000 })
    .catch(() => false)

  test.skip(missingConfigStore, 'Config store setup is missing; virtual-key E2E tests require a configured config store.')
}

// Track created VKs for provider tests
const providerVKs: string[] = []

test.describe('Provider Management', () => {
  test.beforeEach(async ({ virtualKeysPage }) => {
    await virtualKeysPage.goto()
    await skipIfConfigStoreMissing(virtualKeysPage)
  })

  test.afterEach(async ({ virtualKeysPage }) => {
    // Close any open sheets first
    await virtualKeysPage.closeSheet()

    // Clean up all tracked VKs
    if (providerVKs.length > 0) {
      await virtualKeysPage.cleanupVirtualKeys([...providerVKs])
      providerVKs.length = 0
    }
  })

  test('should add provider to existing virtual key', async ({ virtualKeysPage }) => {
    // Create a virtual key first
    const vkName = `Add Provider VK ${Date.now()}`
    const vkData = createVirtualKeyWithProvider('openai', { name: vkName })

    providerVKs.push(vkName)
    await virtualKeysPage.createVirtualKey(vkData)

    // View the virtual key
    await virtualKeysPage.viewVirtualKey(vkName)

    // The provider configured on create shows as a card in the editor
    await expect(virtualKeysPage.page.getByTestId('vk-provider-header-0')).toBeVisible()

    // Close sheet (handled by afterEach as well)
    await virtualKeysPage.closeSheet()
  })

  test('should remove provider from virtual key', async ({ virtualKeysPage }) => {
    // Create a virtual key with multiple providers
    const vkName = `Remove Provider VK ${Date.now()}`
    const vkData = createVirtualKeyWithMultipleProviders(['openai', 'anthropic'], { name: vkName })

    providerVKs.push(vkName)
    await virtualKeysPage.createVirtualKey(vkData)

    // View the virtual key
    await virtualKeysPage.viewVirtualKey(vkName)

    // Removing the second provider drops its card
    await expect(virtualKeysPage.page.getByTestId('vk-provider-header-1')).toBeVisible()
    await virtualKeysPage.page.getByTestId('vk-delete-provider-1').click()
    await expect(virtualKeysPage.page.getByTestId('vk-provider-header-1')).toHaveCount(0)

    // Close sheet (handled by afterEach as well)
    await virtualKeysPage.closeSheet()
  })

  test('should reflect blocked models in the collapsed access summary', async ({ virtualKeysPage, request }) => {
    const vkName = `Blocked Models Summary VK ${Date.now()}`
    await virtualKeysApi.create(request, {
      name: vkName,
      is_active: true,
      provider_configs: [
        {
          provider: 'openai',
          allowed_models: ['*'],
          blacklisted_models: ['gpt-4o', 'gpt-4o-mini'],
          key_ids: ['*'],
        },
      ],
    })
    providerVKs.push(vkName)

    await virtualKeysPage.goto()
    await virtualKeysPage.viewVirtualKey(vkName)

    const summary = await virtualKeysPage.getProviderAccessSummary(0)
    await expect(summary).toContainText('All models · 2 models blocked')
  })

  test('should summarize a blocked wildcard as all models blocked', async ({ virtualKeysPage, request }) => {
    const vkName = `Blocked Wildcard Summary VK ${Date.now()}`
    await virtualKeysApi.create(request, {
      name: vkName,
      is_active: true,
      provider_configs: [
        {
          provider: 'openai',
          allowed_models: ['*'],
          blacklisted_models: ['*'],
          key_ids: ['*'],
        },
      ],
    })
    providerVKs.push(vkName)

    await virtualKeysPage.goto()
    await virtualKeysPage.viewVirtualKey(vkName)

    const summary = await virtualKeysPage.getProviderAccessSummary(0)
    await expect(summary).toContainText('All models blocked')
    await expect(summary).not.toContainText('All models ·')
  })

  test('should update provider-specific budget', async ({ virtualKeysPage }) => {
    // Create a virtual key with budget
    const vkName = `Provider Budget VK ${Date.now()}`
    const vkData = createVirtualKeyWithProvider('openai', {
      name: vkName,
      budgets: [SAMPLE_BUDGETS.small],
    })

    providerVKs.push(vkName)
    await virtualKeysPage.createVirtualKey(vkData)

    // Edit the virtual key
    await virtualKeysPage.editVirtualKey(vkName, {
      budgets: [SAMPLE_BUDGETS.large],
    })

    // Verify it still exists
    const vkExists = await virtualKeysPage.virtualKeyExists(vkName)
    expect(vkExists).toBe(true)
  })

  test.describe('Model access and budget tooltips', () => {
    const shortModel = 'gpt-4o'
    const longModel = 'accounts/fireworks/models/deepseek-v4-pro-0813'
    const secondLongModel = 'accounts/fireworks/models/deepseek-v4-pro-0813-secondary'

    test('plain model chips show full text only when truncated and stay clickable and removable', async ({
      virtualKeysPage,
      request,
    }) => {
      const page = virtualKeysPage.page
      const vkName = `Tooltip Chips VK ${Date.now()}`
      await virtualKeysApi.create(request, {
        name: vkName,
        is_active: true,
        provider_configs: [
          {
            provider: 'openai',
            allowed_models: [shortModel, secondLongModel, longModel],
            key_ids: ['*'],
          },
        ],
      })
      providerVKs.push(vkName)

      await virtualKeysPage.goto()
      await virtualKeysPage.viewVirtualKey(vkName)

      const accessSummary = await virtualKeysPage.getProviderAccessSummary(0)
      await accessSummary.click()

      const allowedTrigger = virtualKeysPage.sheet.getByTestId('vk-models-multiselect-0')
      await expect(allowedTrigger).toBeVisible()

      const shortChipLabel = allowedTrigger.getByText(shortModel, { exact: true })
      await expect(shortChipLabel).toBeVisible()
      await shortChipLabel.hover()
      await expect(page.getByRole('tooltip')).toHaveCount(0)
      await expect(shortChipLabel).not.toHaveAttribute('data-state', /.+/)

      // Hover the wrapped third chip so its top-positioned tooltip opens over the trigger,
      // then verify tooltip styling, click-to-open, and removal.
      const longChipLabel = allowedTrigger.getByText(longModel, { exact: true })
      await expect(longChipLabel).toBeVisible()
      await longChipLabel.hover()

      const tooltip = page.getByRole('tooltip')
      await expect(tooltip).toBeVisible()
      await expect(tooltip).toHaveText(longModel)

      const tooltipStyles = await page.locator('[data-slot="tooltip-content"]').first().evaluate((el) => {
        const wrapper = el.closest('[data-radix-popper-content-wrapper]')
        return {
          contentPointerEvents: getComputedStyle(el).pointerEvents,
          contentZIndex: getComputedStyle(el).zIndex,
          wrapperPointerEvents: wrapper ? getComputedStyle(wrapper).pointerEvents : null,
        }
      })
      expect(tooltipStyles.contentPointerEvents).toBe('none')
      expect(tooltipStyles.wrapperPointerEvents).toBe('none')
      expect(Number(tooltipStyles.contentZIndex)).toBe(110)

      // Clicking directly on the hovered chip opens the selector dropdown instead of being blocked by the tooltip.
      const chipBox = (await longChipLabel.boundingBox())!
      await page.mouse.click(chipBox.x + chipBox.width / 2, chipBox.y + chipBox.height / 2)
      await expect(page.locator('[data-slot="popover-content"]')).toBeVisible()

      // Dismiss the dropdown, move cursor off the chip so a fresh hover triggers pointerenter,
      // then verify the tooltip reopens and the chip can be removed.
      await page.keyboard.press('Escape')
      await expect(page.locator('[data-slot="popover-content"]')).toHaveCount(0)

      await shortChipLabel.hover()
      await expect(page.getByRole('tooltip')).toHaveCount(0)

      await longChipLabel.hover()
      await expect(page.getByRole('tooltip')).toHaveText(longModel)
      await allowedTrigger.getByRole('button', { name: `Remove ${longModel}`, exact: true }).click()

      await expect(allowedTrigger.getByText(longModel, { exact: true })).toHaveCount(0)
      await expect(shortChipLabel).toBeVisible()
    })

    test('model selector dropdown options show tooltips only when truncated and select on click', async ({
      virtualKeysPage,
      request,
    }) => {
      const page = virtualKeysPage.page
      const vkName = `Tooltip Options VK ${Date.now()}`
      await virtualKeysApi.create(request, {
        name: vkName,
        is_active: true,
        provider_configs: [
          {
            provider: 'openai',
            allowed_models: [],
            key_ids: ['*'],
          },
        ],
      })
      providerVKs.push(vkName)

      await page.route('**/api/models?*', async (route) => {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            models: [
              { name: shortModel, provider: 'openai' },
              { name: longModel, provider: 'openai' },
            ],
            total: 2,
          }),
        })
      })

      await virtualKeysPage.goto()
      await virtualKeysPage.viewVirtualKey(vkName)

      const accessSummary = await virtualKeysPage.getProviderAccessSummary(0)
      await accessSummary.click()

      const allowedTrigger = virtualKeysPage.sheet.getByTestId('vk-models-multiselect-0')
      await allowedTrigger.click()

      const popover = page.locator('[data-slot="popover-content"]')
      await expect(popover).toBeVisible()

      const shortOption = popover.getByRole('option', { name: shortModel, exact: true })
      const shortOptionLabel = shortOption.getByText(shortModel, { exact: true })
      await expect(shortOptionLabel).toBeVisible()
      await shortOptionLabel.hover()
      await expect(page.getByRole('tooltip')).toHaveCount(0)
      await expect(shortOptionLabel).not.toHaveAttribute('data-state', /.+/)

      const longOption = popover.getByRole('option', { name: longModel, exact: true })
      const longOptionLabel = longOption.getByText(longModel, { exact: true })
      await expect(longOptionLabel).toBeVisible()
      await longOptionLabel.hover()

      const tooltip = page.getByRole('tooltip')
      await expect(tooltip).toBeVisible()
      await expect(tooltip).toHaveText(longModel)

      const popoverZ = await popover.evaluate((el) => Number(getComputedStyle(el).zIndex))
      const tooltipZ = await page.locator('[data-slot="tooltip-content"]').first().evaluate((el) => Number(getComputedStyle(el).zIndex))
      expect(tooltipZ).toBeGreaterThan(popoverZ)

      // Clicking the hovered option while its tooltip is open selects it into the trigger.
      const optionBox = (await longOptionLabel.boundingBox())!
      await page.mouse.click(optionBox.x + optionBox.width / 2, optionBox.y + optionBox.height / 2)

      await expect(allowedTrigger.getByText(longModel, { exact: true })).toBeVisible()
    })

    test('regex pattern chips and details badges show full pattern tooltips and remain removable', async ({
      virtualKeysPage,
      request,
    }) => {
      const page = virtualKeysPage.page
      const vkName = `Tooltip Regex VK ${Date.now()}`
      const shortPattern = '^gpt-4o$'
      const longPattern = '^accounts/fireworks/models/deepseek-v4-pro-0813-long-regex-pattern-.*$'
      const detailsLongModel = 'accounts/fireworks/models/deepseek-v4-pro-0813-details-badge-overflow-long-model-name-v1'

      await virtualKeysApi.create(request, {
        name: vkName,
        is_active: true,
        provider_configs: [
          {
            provider: 'openai',
            allowed_models: [shortModel, detailsLongModel],
            blacklisted_models: [`regex:${shortPattern}`, `regex:${longPattern}`],
            key_ids: ['*'],
          },
        ],
      })
      providerVKs.push(vkName)

      await virtualKeysPage.goto()
      await virtualKeysPage.viewVirtualKey(vkName)

      const accessSummary = await virtualKeysPage.getProviderAccessSummary(0)
      await accessSummary.click()

      const regexEntries = virtualKeysPage.sheet.getByTestId('vk-blocked-models-multiselect-0-entries')
      await expect(regexEntries).toBeVisible()

      const shortRegexLabel = regexEntries.getByText(shortPattern, { exact: true })
      await expect(shortRegexLabel).toBeVisible()
      await shortRegexLabel.hover()
      await expect(page.getByRole('tooltip')).toHaveCount(0)
      await expect(shortRegexLabel).not.toHaveAttribute('data-state', /.+/)

      const longRegexLabel = regexEntries.getByText(longPattern, { exact: true })
      await expect(longRegexLabel).toBeVisible()
      await longRegexLabel.hover()

      const tooltip = page.getByRole('tooltip')
      await expect(tooltip).toBeVisible()
      await expect(tooltip).toContainText(longPattern)
      await expect(tooltip).toContainText('Regex pattern')

      await regexEntries.getByRole('button', { name: `Remove ${longPattern}` }).click()
      await expect(regexEntries.getByText(longPattern, { exact: true })).toHaveCount(0)
      await expect(shortRegexLabel).toBeVisible()

      await virtualKeysPage.closeSheet()

      // Also verify read-only ModelAccessBadges in the Virtual Key Details sheet.
      await virtualKeysPage.searchVirtualKeys(vkName)
      await virtualKeysPage.getVirtualKeyRow(vkName).getByText(vkName, { exact: true }).click()
      const detailsDialog = page.getByRole('dialog')
      await expect(detailsDialog).toBeVisible()

      const shortBadgeLabel = detailsDialog.getByText(shortModel, { exact: true })
      await expect(shortBadgeLabel).toBeVisible()
      await shortBadgeLabel.hover()
      await expect(page.getByRole('tooltip')).toHaveCount(0)
      await expect(shortBadgeLabel).not.toHaveAttribute('data-state', /.+/)

      const longBadgeLabel = detailsDialog.getByText(detailsLongModel, { exact: true })
      await expect(longBadgeLabel).toBeVisible()
      await longBadgeLabel.hover()
      await expect(page.getByRole('tooltip')).toBeVisible()
      await expect(page.getByRole('tooltip')).toHaveText(detailsLongModel)

      await detailsDialog.getByRole('button', { name: 'Close' }).click()
      await expect(detailsDialog).toHaveCount(0)
    })

    test('per-model budget rows show full model name tooltips only when truncated and stay expandable', async ({
      virtualKeysPage,
      request,
    }) => {
      const page = virtualKeysPage.page
      const vkName = `Tooltip Budget Row VK ${Date.now()}`
      const longBudgetModel = 'accounts/fireworks/models/deepseek-v4-pro-0813-dedicated-production-endpoint-long-name-v1'

      await virtualKeysApi.create(request, {
        name: vkName,
        is_active: true,
        provider_configs: [
          {
            provider: 'openai',
            allowed_models: ['*'],
            key_ids: ['*'],
            model_budgets: [
              { model_name: shortModel, budgets: [{ max_limit: 10, reset_duration: '1M' }] },
              { model_name: longBudgetModel, budgets: [{ max_limit: 25, reset_duration: '1M' }] },
            ],
          },
        ],
      })
      providerVKs.push(vkName)

      await virtualKeysPage.goto()
      await virtualKeysPage.viewVirtualKey(vkName)

      await virtualKeysPage.sheet.getByTestId('vk-provider-header-0').click()
      await virtualKeysPage.sheet.getByText('Model budgets', { exact: true }).click()

      const shortBudgetLabel = virtualKeysPage.sheet.getByText(shortModel, { exact: true })
      await expect(shortBudgetLabel).toBeVisible()
      await shortBudgetLabel.hover()
      await expect(page.getByRole('tooltip')).toHaveCount(0)
      await expect(shortBudgetLabel).not.toHaveAttribute('data-state', /.+/)

      const longBudgetLabel = virtualKeysPage.sheet.getByText(longBudgetModel, { exact: true })
      await expect(longBudgetLabel).toBeVisible()
      await longBudgetLabel.hover()

      const tooltip = page.getByRole('tooltip')
      await expect(tooltip).toBeVisible()
      await expect(tooltip).toHaveText(longBudgetModel)

      // Clicking the hovered row expands its per-model budget editor.
      // Backend returns model_budgets sorted by model_name, so the long model sits at index 0.
      const rowBox = (await longBudgetLabel.boundingBox())!
      await page.mouse.click(rowBox.x + rowBox.width / 2, rowBox.y + rowBox.height / 2)
      await expect(virtualKeysPage.sheet.getByTestId('vk-model-budget-lines-0-0')).toBeVisible()
    })
  })
})
