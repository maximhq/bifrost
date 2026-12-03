import { expect, test } from '../../core/fixtures/base.fixture'
import { createModelLimitData } from './model-limits.data'
import { expectListLoadError } from '../../core/utils/test-helpers'

const createdLimits: { modelName: string; provider: string }[] = []

test.describe('Model Limits', () => {
  test.beforeEach(async ({ modelLimitsPage }) => {
    await modelLimitsPage.goto()
  })

  test.afterEach(async ({ modelLimitsPage }) => {
    await modelLimitsPage.closeSheet()
    for (const { modelName, provider } of [...createdLimits]) {
      try {
        const exists = await modelLimitsPage.modelLimitExists(modelName, provider)
        if (exists) {
          await modelLimitsPage.deleteModelLimit(modelName, provider)
        }
      } catch (e) {
        console.error(`[CLEANUP] Failed to delete model limit ${modelName}:`, e)
      }
    }
    createdLimits.length = 0
  })

  test('should display create button or empty state', async ({ modelLimitsPage }) => {
    const createVisible = await modelLimitsPage.createBtn.isVisible().catch(() => false)
    expect(createVisible).toBe(true)
  })

  test('should show the load error instead of the empty state when model limits fail to load', async ({ page }) => {
    await expectListLoadError(page, '/api/governance/model-configs', 'model-limits-load-error', 'model-limits-button-read-more')
  })

  test('should create a model limit with budget and rate limit', async ({ modelLimitsPage }) => {
    const limitData = createModelLimitData({
      provider: 'openai',
      budget: { maxLimit: 5, resetDuration: '1M' },
      rateLimit: { tokenMaxLimit: 500, requestMaxLimit: 20 },
    })

    const modelName = await modelLimitsPage.createModelLimit(limitData)
    createdLimits.push({ modelName, provider: limitData.provider })

    const exists = await modelLimitsPage.modelLimitExists(modelName, limitData.provider)
    expect(exists).toBe(true)
  })

  test('should edit a model limit budget and rate limit', async ({ modelLimitsPage }) => {
    const limitData = createModelLimitData({ provider: 'openai' })

    const modelName = await modelLimitsPage.createModelLimit(limitData)
    createdLimits.push({ modelName, provider: limitData.provider })

    await modelLimitsPage.editModelLimit(modelName, limitData.provider, {
      budget: { maxLimit: 20 },
      rateLimit: { tokenMaxLimit: 2000, requestMaxLimit: 100 },
    })

    const exists = await modelLimitsPage.modelLimitExists(modelName, limitData.provider)
    expect(exists).toBe(true)
  })

  test('should delete a model limit', async ({ modelLimitsPage }) => {
    const limitData = createModelLimitData({
      provider: 'openai',
      budget: { maxLimit: 5 },
    })

    const modelName = await modelLimitsPage.createModelLimit(limitData)
    createdLimits.push({ modelName, provider: limitData.provider })

    let exists = await modelLimitsPage.modelLimitExists(modelName, limitData.provider)
    expect(exists).toBe(true)

    await modelLimitsPage.deleteModelLimit(modelName, limitData.provider)
    const idx = createdLimits.findIndex(
      (limit) => limit.modelName === modelName && limit.provider === limitData.provider
    )
    if (idx >= 0) createdLimits.splice(idx, 1)

    exists = await modelLimitsPage.modelLimitExists(modelName, limitData.provider)
    expect(exists).toBe(false)
  })

  test('model selector trigger shows full model name tooltip only when truncated and stays clickable', async ({
    page,
    modelLimitsPage,
  }) => {
    const shortModel = 'gpt-4o'
    const longModel =
      'accounts/fireworks/models/deepseek-v4-pro-0813-single-select-extremely-long-enterprise-deployment-model-name-v1'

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

    await modelLimitsPage.createBtn.click()
    await expect(modelLimitsPage.sheet).toBeVisible({ timeout: 5000 })
    await modelLimitsPage.waitForSheetAnimation()

    await page.getByTestId('model-limit-provider-select').click()
    await page.getByRole('option', { name: 'OpenAI', exact: true }).click()

    const modelTrigger = modelLimitsPage.sheet.getByTestId('model-limit-model-select').getByRole('combobox')
    await modelTrigger.click()
    const shortOption = page.getByRole('option', { name: shortModel, exact: true })
    await expect(shortOption).toBeVisible()
    await shortOption.click()

    const shortTriggerLabel = modelTrigger.getByText(shortModel, { exact: true })
    await expect(shortTriggerLabel).toBeVisible()
    await shortTriggerLabel.hover()
    await expect(page.getByRole('tooltip')).toHaveCount(0)
    await expect(shortTriggerLabel).not.toHaveAttribute('data-state', /.+/)

    await modelTrigger.click()
    const longOption = page.getByRole('option', { name: longModel, exact: true })
    await expect(longOption).toBeVisible()
    await longOption.click()

    const longTriggerLabel = modelTrigger.getByText(longModel, { exact: true })
    await expect(longTriggerLabel).toBeVisible()
    await longTriggerLabel.hover()

    const tooltip = page.getByRole('tooltip')
    await expect(tooltip).toBeVisible()
    await expect(tooltip).toHaveText(longModel)

    const triggerBox = (await longTriggerLabel.boundingBox())!
    await page.mouse.click(triggerBox.x + triggerBox.width / 2, triggerBox.y + triggerBox.height / 2)
    await expect(page.locator('[data-slot="popover-content"]')).toBeVisible()
  })
})
