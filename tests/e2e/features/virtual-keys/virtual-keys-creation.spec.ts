import { expect, test } from '../../core/fixtures/base.fixture'
import { coreConfigApi, virtualKeysApi } from '../../core/actions/api'
import { fillRequestLimitLines } from '../../core/utils/test-helpers'
import type { VirtualKeysPage } from './pages/virtual-keys.page'
import {
    createVirtualKeyData,
    createVirtualKeyWithBudget,
    createVirtualKeyWithMultipleProviders,
    createVirtualKeyWithProvider,
    createVirtualKeyWithRateLimit,
    SAMPLE_BUDGETS,
    SAMPLE_RATE_LIMITS,
} from './virtual-keys.data'

type VirtualKeyApiResponse = {
  virtual_key: {
    id: string
    name: string
    value: string
  }
}

type VirtualKeyListApiResponse = {
  virtual_keys: Array<{
    id: string
    name: string
    expires_at?: string | null
    delete_after_expire?: boolean
    metadata?: Record<string, string>
  }>
}

async function findVirtualKeyByName(request: Parameters<typeof virtualKeysApi.getAll>[0], name: string) {
  const list = (await virtualKeysApi.getAll(request)) as VirtualKeyListApiResponse
  const vk = list.virtual_keys.find((candidate) => candidate.name === name)
  expect(vk, `virtual key ${name} should exist`).toBeDefined()
  return vk!
}

async function skipIfConfigStoreMissing(virtualKeysPage: VirtualKeysPage): Promise<void> {
  const missingConfigStore = await virtualKeysPage.page
    .getByText('Config store setup is missing.')
    .isVisible({ timeout: 1000 })
    .catch(() => false)

  test.skip(missingConfigStore, 'Config store setup is missing; virtual-key E2E tests require a configured config store.')
}

// Track created VKs for cleanup
const createdVKs: string[] = []

test.describe('Virtual Keys', () => {
  test.beforeEach(async ({ virtualKeysPage }) => {
    await virtualKeysPage.goto()
    await skipIfConfigStoreMissing(virtualKeysPage)
  })

  test.afterEach(async ({ virtualKeysPage }) => {
    // Close any open sheets first
    await virtualKeysPage.closeSheet()

    // Clean up all tracked VKs
    if (createdVKs.length > 0) {
      await virtualKeysPage.cleanupVirtualKeys([...createdVKs])
      createdVKs.length = 0 // Clear the array
    }
  })

  test.describe('Virtual Key Creation', () => {
    test('should display create virtual key button', async ({ virtualKeysPage }) => {
      await expect(virtualKeysPage.createBtn).toBeVisible()
    })

    test('should open virtual key creation sheet', async ({ virtualKeysPage }) => {
      await virtualKeysPage.createBtn.click()

      // Verify sheet is visible
      await expect(virtualKeysPage.sheet).toBeVisible()

      // Verify form fields are present
      await expect(virtualKeysPage.nameInput).toBeVisible()
      await expect(virtualKeysPage.descriptionInput).toBeVisible()
    })

    test('should create a basic virtual key', async ({ virtualKeysPage }) => {
      const vkData = createVirtualKeyData({
        name: `Basic VK ${Date.now()}`,
        description: 'A basic virtual key for testing',
      })

      createdVKs.push(vkData.name)
      await virtualKeysPage.createVirtualKey(vkData)

      // Verify virtual key appears in table
      const vkExists = await virtualKeysPage.virtualKeyExists(vkData.name)
      expect(vkExists).toBe(true)
    })

    test('should create virtual key with single provider', async ({ virtualKeysPage }) => {
      const vkData = createVirtualKeyWithProvider('openai', {
        name: `OpenAI VK ${Date.now()}`,
      })

      createdVKs.push(vkData.name)
      await virtualKeysPage.createVirtualKey(vkData)

      const vkExists = await virtualKeysPage.virtualKeyExists(vkData.name)
      expect(vkExists).toBe(true)
    })

    test('should create inactive virtual key', async ({ virtualKeysPage }) => {
      const vkData = createVirtualKeyData({
        name: `Inactive VK ${Date.now()}`,
        isActive: false,
      })

      createdVKs.push(vkData.name)
      await virtualKeysPage.createVirtualKey(vkData)

      const vkExists = await virtualKeysPage.virtualKeyExists(vkData.name)
      expect(vkExists).toBe(true)
    })

    test('should cancel virtual key creation', async ({ virtualKeysPage }) => {
      await virtualKeysPage.createBtn.click()
      await expect(virtualKeysPage.sheet).toBeVisible()

      // Fill some data
      const testName = `Cancelled VK ${Date.now()}`
      await virtualKeysPage.nameInput.fill(testName)

      // Cancel
      await virtualKeysPage.cancelBtn.click()

      // Sheet should close
      await expect(virtualKeysPage.sheet).not.toBeVisible()

      // Virtual key should not exist
      const vkExists = await virtualKeysPage.virtualKeyExists(testName)
      expect(vkExists).toBe(false)
    })
  })

  test.describe('Virtual Key with Budget', () => {
    test('should create virtual key with daily budget', async ({ virtualKeysPage }) => {
      const vkData = createVirtualKeyWithBudget([SAMPLE_BUDGETS.daily], {
        name: `Daily Budget VK ${Date.now()}`,
      })

      createdVKs.push(vkData.name)
      await virtualKeysPage.createVirtualKey(vkData)

      const vkExists = await virtualKeysPage.virtualKeyExists(vkData.name)
      expect(vkExists).toBe(true)

      // Verify budget was saved correctly
      await virtualKeysPage.viewVirtualKey(vkData.name)
      await virtualKeysPage.waitForSheetAnimation()
      const amountInput = virtualKeysPage.page.getByTestId('vk-budget-lines-amount-0')
      await expect(amountInput).toHaveValue(String(SAMPLE_BUDGETS.daily.maxLimit))
      await virtualKeysPage.closeSheet()
    })

    test('should create virtual key with every-minute budget', async ({ virtualKeysPage }) => {
      const vkData = createVirtualKeyWithBudget([SAMPLE_BUDGETS.everyMinute], {
        name: `Minute Budget VK ${Date.now()}`,
      })

      createdVKs.push(vkData.name)
      await virtualKeysPage.createVirtualKey(vkData)

      const vkExists = await virtualKeysPage.virtualKeyExists(vkData.name)
      expect(vkExists).toBe(true)

      // Verify budget was saved correctly
      await virtualKeysPage.viewVirtualKey(vkData.name)
      await virtualKeysPage.waitForSheetAnimation()
      const amountInput = virtualKeysPage.page.getByTestId('vk-budget-lines-amount-0')
      await expect(amountInput).toHaveValue(String(SAMPLE_BUDGETS.everyMinute.maxLimit))
      await virtualKeysPage.closeSheet()
    })

    test('should create virtual key with multiple budgets', async ({ virtualKeysPage }) => {
      const vkData = createVirtualKeyWithBudget(
        [SAMPLE_BUDGETS.daily, SAMPLE_BUDGETS.everyMinute],
        { name: `Multi Budget VK ${Date.now()}` }
      )

      createdVKs.push(vkData.name)
      await virtualKeysPage.createVirtualKey(vkData)

      const vkExists = await virtualKeysPage.virtualKeyExists(vkData.name)
      expect(vkExists).toBe(true)

      await virtualKeysPage.viewVirtualKey(vkData.name)
      await virtualKeysPage.waitForSheetAnimation()
      await expect(virtualKeysPage.page.getByTestId('vk-budget-lines-amount-0')).toHaveValue(String(SAMPLE_BUDGETS.daily.maxLimit))
      await expect(virtualKeysPage.page.getByTestId('vk-budget-lines-amount-1')).toHaveValue(String(SAMPLE_BUDGETS.everyMinute.maxLimit))
      await virtualKeysPage.closeSheet()
    })

    test('should create virtual key with a shared and an MCP budget on the same reset period', async ({ virtualKeysPage }) => {
      const vkData = createVirtualKeyWithBudget(
        [SAMPLE_BUDGETS.daily, { ...SAMPLE_BUDGETS.daily, maxLimit: 5, scope: 'mcp' }],
        { name: `Scoped Budget VK ${Date.now()}` }
      )

      createdVKs.push(vkData.name)
      await virtualKeysPage.createVirtualKey(vkData)

      const vkExists = await virtualKeysPage.virtualKeyExists(vkData.name)
      expect(vkExists).toBe(true)

      await virtualKeysPage.viewVirtualKey(vkData.name)
      await virtualKeysPage.waitForSheetAnimation()
      const page = virtualKeysPage.page
      // Lines may come back in either order; one is the shared $daily, the other the $5 MCP budget.
      const amounts = [
        await page.getByTestId('vk-budget-lines-amount-0').inputValue(),
        await page.getByTestId('vk-budget-lines-amount-1').inputValue(),
      ]
      const mcpIndex = amounts.indexOf('5')
      expect(mcpIndex).toBeGreaterThanOrEqual(0)
      await expect(page.getByTestId(`vk-budget-lines-scope-${mcpIndex}-trigger`)).toHaveText('MCP')
      await expect(page.getByTestId(`vk-budget-lines-scope-${1 - mcpIndex}-trigger`)).toHaveText('Shared')
      // Both lines share a period, so each budget override entry names its scope.
      const overrides = page.getByTestId('vk-budget-overrides-section')
      await expect(overrides.getByTestId('budget-scope-badge-mcp')).toBeVisible()
      await expect(overrides.getByTestId('budget-scope-badge-shared')).toBeVisible()
      await virtualKeysPage.closeSheet()
    })

    test('should flag two budgets with the same reset period and scope', async ({ virtualKeysPage }) => {
      const page = virtualKeysPage.page
      await virtualKeysPage.createBtn.click()
      await expect(virtualKeysPage.sheet).toBeVisible()
      await virtualKeysPage.waitForSheetAnimation()
      for (const index of [0, 1]) {
        await page.getByTestId('vk-budget-lines-add-btn').click()
        await page.getByTestId(`vk-budget-lines-amount-${index}`).fill('5')
        await page.getByTestId(`vk-budget-lines-line-${index}`).getByRole('combobox').first().click()
        await page.getByRole('option', { name: 'Daily', exact: true }).click()
        await page.getByTestId(`vk-budget-lines-scope-${index}-trigger`).click()
        await page.getByTestId(`vk-budget-lines-scope-${index}-option-mcp`).click()
      }
      await expect(page.getByTestId('vk-budget-lines-line-0')).toContainText('Duplicate reset period for this scope')

      // Moving one of them to another scope clears the conflict.
      await page.getByTestId('vk-budget-lines-scope-1-trigger').click()
      await page.getByTestId('vk-budget-lines-scope-1-option-shared').click()
      await expect(page.getByTestId('vk-budget-lines-line-0')).not.toContainText('Duplicate reset period')
      await virtualKeysPage.closeSheet()
    })

    test('should keep provider and per-model budget scopes when an unrelated field is edited', async ({ virtualKeysPage, request }) => {
      // The sheet shows no scope on provider and per-model budgets, so a shared and a model budget on
      // one period come from the API. Saving the key must send each back with its scope.
      const scopedPair = [
        { max_limit: 100, reset_duration: '1d' },
        { max_limit: 10, reset_duration: '1d', scope: 'model' },
      ]
      const name = `Provider Scope VK ${Date.now()}`
      await virtualKeysApi.create(request, {
        name,
        provider_configs: [{
          provider: 'openai',
          weight: 1,
          allowed_models: ['*'],
          budgets: scopedPair,
          model_budgets: [{ model_name: 'gpt-4o-mini', budgets: scopedPair }],
        }],
      })
      createdVKs.push(name)

      await virtualKeysPage.editVirtualKey(name, { description: 'edited without touching budgets' })

      const { id } = await findVirtualKeyByName(request, name)
      const stored = (await virtualKeysApi.get(request, id)) as {
        virtual_key: {
          description?: string
          provider_configs: Array<{
            budgets?: Array<{ scope?: string }>
            model_budgets?: Array<{ budgets?: Array<{ scope?: string }> }>
          }>
        }
      }
      const config = stored.virtual_key.provider_configs[0]
      const scopesOf = (budgets?: Array<{ scope?: string }>) => (budgets ?? []).map((b) => b.scope ?? 'shared').sort()
      expect(stored.virtual_key.description).toBe('edited without touching budgets')
      expect(scopesOf(config.budgets)).toEqual(['model', 'shared'])
      expect(scopesOf(config.model_budgets?.[0]?.budgets)).toEqual(['model', 'shared'])
    })
  })

  test.describe('Virtual Key with Rate Limits', () => {
    test('should create virtual key with token rate limit', async ({ virtualKeysPage }) => {
      const vkData = createVirtualKeyWithRateLimit(SAMPLE_RATE_LIMITS.tokenOnly, {
        name: `Token Limit VK ${Date.now()}`,
      })

      createdVKs.push(vkData.name)
      await virtualKeysPage.createVirtualKey(vkData)

      const vkExists = await virtualKeysPage.virtualKeyExists(vkData.name)
      expect(vkExists).toBe(true)

      // Verify rate limit was saved correctly
      await virtualKeysPage.viewVirtualKey(vkData.name)
      await virtualKeysPage.waitForSheetAnimation()
      const tokenLimitInput = virtualKeysPage.page.locator('#tokenMaxLimit')
      await expect(tokenLimitInput).toHaveValue(String(SAMPLE_RATE_LIMITS.tokenOnly.tokenMaxLimit))
      await virtualKeysPage.closeSheet()
    })

    test('should create virtual key with request rate limit', async ({ virtualKeysPage }) => {
      const vkData = createVirtualKeyWithRateLimit(SAMPLE_RATE_LIMITS.requestOnly, {
        name: `Request Limit VK ${Date.now()}`,
      })

      createdVKs.push(vkData.name)
      await virtualKeysPage.createVirtualKey(vkData)

      const vkExists = await virtualKeysPage.virtualKeyExists(vkData.name)
      expect(vkExists).toBe(true)
    })

    test('should create virtual key with combined rate limits', async ({ virtualKeysPage }) => {
      const vkData = createVirtualKeyWithRateLimit(SAMPLE_RATE_LIMITS.conservative, {
        name: `Combined Limits VK ${Date.now()}`,
      })

      createdVKs.push(vkData.name)
      await virtualKeysPage.createVirtualKey(vkData)

      const vkExists = await virtualKeysPage.virtualKeyExists(vkData.name)
      expect(vkExists).toBe(true)
    })
  })

  test.describe('Virtual Key with Request Limits', () => {
    test('should save a shared and an MCP request limit on the same reset period', async ({ virtualKeysPage }) => {
      const vkData = createVirtualKeyData({
        name: `Scoped Request Limits VK ${Date.now()}`,
        requestLimits: [
          { maxLimit: 100, resetDuration: '1h' },
          { maxLimit: 7, resetDuration: '1h', scope: 'mcp' },
        ],
      })
      createdVKs.push(vkData.name)
      await virtualKeysPage.createVirtualKey(vkData)

      // Stored as two of the key's own request limits, one per scope.
      const page = virtualKeysPage.page
      const { id } = await findVirtualKeyByName(page.request, vkData.name)
      const stored = (await virtualKeysApi.get(page.request, id)) as {
        virtual_key: { request_limits?: Array<{ request_max_limit: number; request_reset_duration: string; scope: string }> }
      }
      const rules = (stored.virtual_key.request_limits ?? [])
        .map((rl) => `${rl.request_max_limit}/${rl.request_reset_duration}/${rl.scope}`)
        .sort()
      expect(rules).toEqual(['100/1h/shared', '7/1h/mcp'])

      // Reopening shows both lines with their scopes.
      await virtualKeysPage.viewVirtualKey(vkData.name)
      await virtualKeysPage.waitForSheetAnimation()
      const amounts = [
        await page.getByTestId('vk-request-limit-lines-amount-0').inputValue(),
        await page.getByTestId('vk-request-limit-lines-amount-1').inputValue(),
      ]
      const mcpIndex = amounts.indexOf('7')
      expect(mcpIndex).toBeGreaterThanOrEqual(0)
      expect(amounts[1 - mcpIndex]).toBe('100')
      await expect(page.getByTestId(`vk-request-limit-lines-scope-${mcpIndex}-trigger`)).toHaveText('MCP')
      await expect(page.getByTestId(`vk-request-limit-lines-scope-${1 - mcpIndex}-trigger`)).toHaveText('Shared')
      // Max Tokens says it only counts model requests.
      await expect(page.getByTestId('vk-token-limit-info')).toBeVisible()
      await virtualKeysPage.closeSheet()
    })

    test('should clear request limits and Max Tokens together with the rate limit reset', async ({ virtualKeysPage }) => {
      const page = virtualKeysPage.page
      const name = `Reset Rate Limits VK ${Date.now()}`
      const res = await page.request.post('/api/governance/virtual-keys', {
        data: {
          name,
          rate_limit: { token_max_limit: 5000, token_reset_duration: '1h' },
          request_limits: [{ max_limit: 100, reset_duration: '1h' }],
        },
      })
      expect(res.status(), await res.text()).toBe(200)
      createdVKs.push(name)
      await page.reload()

      await virtualKeysPage.viewVirtualKey(name)
      await virtualKeysPage.waitForSheetAnimation()
      // Request limits sit in the Rate Limiting block with Max Tokens, and its reset clears both.
      await expect(page.getByTestId('vk-request-limit-lines-line-0')).toBeVisible()
      await expect(page.locator('#tokenMaxLimit')).toHaveValue('5000')
      await page.getByTestId('vk-rate-limit-reset-button').click()
      await expect(page.locator('[data-testid^="vk-request-limit-lines-line-"]')).toHaveCount(0)
      await expect(page.locator('#tokenMaxLimit')).toHaveValue('')
      await virtualKeysPage.saveBtn.click()
      await expect(virtualKeysPage.sheet).not.toBeVisible({ timeout: 10000 })

      const { id } = await findVirtualKeyByName(page.request, name)
      const stored = (await virtualKeysApi.get(page.request, id)) as {
        virtual_key: { rate_limit?: { token_max_limit?: number } | null; request_limits?: unknown[] }
      }
      expect(stored.virtual_key.request_limits ?? []).toHaveLength(0)
      expect(stored.virtual_key.rate_limit?.token_max_limit ?? null).toBeNull()
    })

    test('keeps the scopes of provider and per-model request limits through an unrelated edit', async ({ virtualKeysPage }) => {
      const page = virtualKeysPage.page
      const name = `Provider Request Scopes VK ${Date.now()}`
      // A Shared and a Model limit may share a reset period on a provider tier; the sheet offers no
      // scope there, so it must carry each one through as stored.
      await virtualKeysApi.create(page.request, {
        name,
        is_active: true,
        provider_configs: [
          {
            provider: 'openai',
            allowed_models: ['*'],
            key_ids: ['*'],
            request_limits: [
              { max_limit: 10, reset_duration: '1h' },
              { max_limit: 20, reset_duration: '1h', scope: 'model' },
            ],
            model_budgets: [{ model_name: 'gpt-4o-mini', request_limits: [{ max_limit: 5, reset_duration: '1h', scope: 'model' }] }],
          },
        ],
      })
      createdVKs.push(name)
      await page.reload()

      await virtualKeysPage.viewVirtualKey(name)
      await virtualKeysPage.waitForSheetAnimation()
      const renamed = `${name} renamed`
      await virtualKeysPage.nameInput.fill(renamed)
      createdVKs.push(renamed)
      await virtualKeysPage.saveBtn.click()
      await expect(virtualKeysPage.sheet).not.toBeVisible({ timeout: 10000 })

      const { id } = await findVirtualKeyByName(page.request, renamed)
      type Rule = { request_max_limit: number; request_reset_duration: string; scope?: string }
      const stored = (await virtualKeysApi.get(page.request, id)) as {
        virtual_key: { provider_configs?: Array<{ request_limits?: Rule[]; model_budgets?: Array<{ model_name: string; request_limits?: Rule[] }> }> }
      }
      const rules = (list?: Rule[]) => (list ?? []).map((r) => `${r.request_max_limit}/${r.request_reset_duration}/${r.scope ?? 'shared'}`).sort()
      const provider = stored.virtual_key.provider_configs?.[0]
      expect(rules(provider?.request_limits)).toEqual(['10/1h/shared', '20/1h/model'])
      expect(rules(provider?.model_budgets?.find((mb) => mb.model_name === 'gpt-4o-mini')?.request_limits)).toEqual(['5/1h/model'])
    })

    test('should flag two request limits with the same reset period and scope and not save', async ({ virtualKeysPage }) => {
      const page = virtualKeysPage.page
      const name = `Duplicate Request Limits VK ${Date.now()}`
      await virtualKeysPage.createBtn.click()
      await expect(virtualKeysPage.sheet).toBeVisible()
      await virtualKeysPage.waitForSheetAnimation()
      await virtualKeysPage.nameInput.fill(name)
      await fillRequestLimitLines(page, 'vk-request-limit-lines', [
        { maxLimit: 5, resetDuration: '1h', scope: 'mcp' },
        { maxLimit: 9, resetDuration: '1h', scope: 'mcp' },
      ])
      await expect(page.getByTestId('vk-request-limit-lines-line-0')).toContainText('Duplicate reset period for this scope')

      // Saving is blocked: the sheet stays open and no key is created, so no POST is sent in the wait.
      const posted = page
        .waitForRequest((req) => req.method() === 'POST' && req.url().includes('/api/governance/virtual-keys'), { timeout: 2000 })
        .then(() => true, () => false)
      await virtualKeysPage.saveBtn.click()
      await expect(virtualKeysPage.sheet).toBeVisible()
      await expect(page.getByTestId('vk-request-limit-lines-line-0')).toContainText('Duplicate reset period for this scope')
      expect(await posted).toBe(false)

      // Moving one of them to another scope clears the conflict.
      await page.getByTestId('vk-request-limit-lines-scope-1-trigger').click()
      await page.getByTestId('vk-request-limit-lines-scope-1-option-shared').click()
      await expect(page.getByTestId('vk-request-limit-lines-line-0')).not.toContainText('Duplicate reset period')
      await virtualKeysPage.closeSheet()
    })
  })

  test.describe('Virtual Key with Multiple Providers', () => {
    test('should create virtual key with two providers', async ({ virtualKeysPage }) => {
      const vkData = createVirtualKeyWithMultipleProviders(['openai', 'anthropic'], {
        name: `Multi Provider VK ${Date.now()}`,
      })

      createdVKs.push(vkData.name)
      await virtualKeysPage.createVirtualKey(vkData)

      const vkExists = await virtualKeysPage.virtualKeyExists(vkData.name)
      expect(vkExists).toBe(true)
    })
  })

  test.describe('Virtual Key with Budget and Rate Limits', () => {
    test('should create virtual key with budget and rate limits', async ({ virtualKeysPage }) => {
      const vkData = createVirtualKeyData({
        name: `Full Config VK ${Date.now()}`,
        description: 'Virtual key with all configurations',
        isActive: true,
        budgets: [SAMPLE_BUDGETS.medium],
        rateLimit: SAMPLE_RATE_LIMITS.moderate,
      })

      createdVKs.push(vkData.name)
      await virtualKeysPage.createVirtualKey(vkData)

      const vkExists = await virtualKeysPage.virtualKeyExists(vkData.name)
      expect(vkExists).toBe(true)
    })
  })

  test.describe('Virtual Key Expiry', () => {
    test('should hide the delete-after-expire checkbox until an expiry is picked', async ({ virtualKeysPage }) => {
      await virtualKeysPage.createBtn.click()
      await expect(virtualKeysPage.sheet).toBeVisible()

      await expect(virtualKeysPage.deleteAfterExpireCheckbox).toHaveCount(0)
      await virtualKeysPage.page.getByTestId('vk-expiry-preset-24-hours').click()
      await expect(virtualKeysPage.deleteAfterExpireCheckbox).toBeVisible()
      await virtualKeysPage.page.getByTestId('vk-expiry-never').click()
      await expect(virtualKeysPage.deleteAfterExpireCheckbox).toHaveCount(0)
    })

    test('should persist delete-after-expire with the expiry and clear it with the expiry', async ({
      virtualKeysPage,
      request,
    }) => {
      // With the client default on, a ticked box matches it and stores no override,
      // so pin the default off for the explicit true assertions below.
      const initialDefault = (await coreConfigApi.get(request)).client_config.delete_expired_virtual_keys ?? false
      await coreConfigApi.updateClientConfig(request, { delete_expired_virtual_keys: false })
      try {
        // Reload so the sheet reads the pinned default.
        await virtualKeysPage.goto()

        const vkData = createVirtualKeyData({
          name: `Auto Delete VK ${Date.now()}`,
          expiryPreset: '24 hours',
          deleteAfterExpire: true,
        })

        createdVKs.push(vkData.name)
        await virtualKeysPage.createVirtualKey(vkData)

        const created = await findVirtualKeyByName(request, vkData.name)
        expect(created.expires_at).toBeTruthy()
        expect(created.delete_after_expire).toBe(true)

        // Unticking the box keeps the expiry but drops the flag.
        await virtualKeysPage.editVirtualKey(vkData.name, { deleteAfterExpire: false })
        const unticked = await findVirtualKeyByName(request, vkData.name)
        expect(unticked.expires_at).toBeTruthy()
        expect(unticked.delete_after_expire ?? false).toBe(false)

        // Re-tick, then clearing the expiry resets the flag server-side.
        await virtualKeysPage.editVirtualKey(vkData.name, { deleteAfterExpire: true })
        expect((await findVirtualKeyByName(request, vkData.name)).delete_after_expire).toBe(true)

        await virtualKeysPage.editVirtualKey(vkData.name, { expiryPreset: 'Never' })
        const cleared = await findVirtualKeyByName(request, vkData.name)
        expect(cleared.expires_at ?? null).toBeNull()
        expect(cleared.delete_after_expire ?? false).toBe(false)
      } finally {
        await coreConfigApi.updateClientConfig(request, { delete_expired_virtual_keys: initialDefault })
      }
    })

    test('should reject delete_after_expire without an expiry through the API', async ({ request }) => {
      // Tracked so a regression that accepts the request doesn't leave the key behind.
      const name = `API No Expiry VK ${Date.now()}`
      createdVKs.push(name)
      const response = await request.post('/api/governance/virtual-keys', {
        data: {
          name,
          delete_after_expire: true,
        },
      })
      expect(response.status()).toBe(400)
      expect(await response.text()).toContain('delete_after_expire requires expires_at')
    })

    test('should follow the client default and store only explicit overrides', async ({ virtualKeysPage, request }) => {
      const initialDefault = (await coreConfigApi.get(request)).client_config.delete_expired_virtual_keys ?? false
      await coreConfigApi.updateClientConfig(request, { delete_expired_virtual_keys: true })
      try {
        // Reload so the sheet reads the new default.
        await virtualKeysPage.goto()

        // With the default on, a fresh key with an expiry starts with the switch on.
        await virtualKeysPage.createBtn.click()
        await expect(virtualKeysPage.sheet).toBeVisible()
        await virtualKeysPage.page.getByTestId('vk-expiry-preset-24-hours').click()
        await expect(virtualKeysPage.deleteAfterExpireCheckbox).toHaveAttribute('data-state', 'checked')
        await virtualKeysPage.cancelBtn.click()

        // Leaving the switch at the default stores no per-key value: the key inherits.
        const inherits = createVirtualKeyData({ name: `Inherit Delete VK ${Date.now()}`, expiryPreset: '24 hours' })
        createdVKs.push(inherits.name)
        await virtualKeysPage.createVirtualKey(inherits)
        const inheritsVK = await findVirtualKeyByName(request, inherits.name)
        expect(inheritsVK.expires_at).toBeTruthy()
        expect(inheritsVK.delete_after_expire ?? null).toBeNull()

        // Turning the switch off against the default stores an explicit false.
        await virtualKeysPage.editVirtualKey(inherits.name, { deleteAfterExpire: false })
        expect((await findVirtualKeyByName(request, inherits.name)).delete_after_expire).toBe(false)

        // Turning it back on matches the default again, so the override is cleared.
        await virtualKeysPage.editVirtualKey(inherits.name, { deleteAfterExpire: true })
        expect((await findVirtualKeyByName(request, inherits.name)).delete_after_expire ?? null).toBeNull()
      } finally {
        await coreConfigApi.updateClientConfig(request, { delete_expired_virtual_keys: initialDefault })
      }
    })

    test('should accept null to reset delete_after_expire to inherit through the API', async ({ request }) => {
      const expiresAt = new Date(Date.now() + 60 * 60 * 1000).toISOString()
      const name = `API Inherit Reset VK ${Date.now()}`
      const created = (await virtualKeysApi.create(request, {
        name,
        expires_at: expiresAt,
        delete_after_expire: false,
      })) as VirtualKeyApiResponse
      createdVKs.push(name)
      expect((await findVirtualKeyByName(request, name)).delete_after_expire).toBe(false)

      await virtualKeysApi.update(request, created.virtual_key.id, { delete_after_expire: null })
      expect((await findVirtualKeyByName(request, name)).delete_after_expire ?? null).toBeNull()

      const response = await request.put(`/api/governance/virtual-keys/${created.virtual_key.id}`, {
        data: { expires_at: '', delete_after_expire: true },
      })
      expect(response.status()).toBe(400)
      expect(await response.text()).toContain('delete_after_expire requires expires_at')
    })
  })

  test.describe('Virtual Key Metadata', () => {
    test('should create, edit and remove virtual key metadata', async ({ virtualKeysPage, request }) => {
      const vkName = `Metadata VK ${Date.now()}`
      createdVKs.push(vkName)
      await virtualKeysPage.createVirtualKey(
        createVirtualKeyData({
          name: vkName,
          metadata: { cost_center: 'cc-42', owner: 'team-a@example.com' },
        }),
      )

      const metadataOf = async () => (await findVirtualKeyByName(request, vkName)).metadata ?? {}
      expect(await metadataOf()).toEqual({ cost_center: 'cc-42', owner: 'team-a@example.com' })

      // Reopened, the editor shows what was saved.
      await virtualKeysPage.viewVirtualKey(vkName)
      expect(await virtualKeysPage.getMetadata()).toEqual({ cost_center: 'cc-42', owner: 'team-a@example.com' })
      await virtualKeysPage.closeSheet()

      // Edit one value, remove one entry and add another in a single save.
      await virtualKeysPage.editVirtualKey(vkName, {
        removeMetadataKeys: ['owner'],
        metadata: { cost_center: 'cc-7', env: 'prod' },
      })
      expect(await metadataOf()).toEqual({ cost_center: 'cc-7', env: 'prod' })

      // Removing every entry clears the metadata.
      await virtualKeysPage.editVirtualKey(vkName, { removeMetadataKeys: ['cost_center', 'env'] })
      expect(await metadataOf()).toEqual({})
    })

    test('should reject an invalid metadata key before saving', async ({ virtualKeysPage }) => {
      await virtualKeysPage.createBtn.click()
      await expect(virtualKeysPage.sheet).toBeVisible()
      await virtualKeysPage.nameInput.fill(`Bad Metadata VK ${Date.now()}`)
      await virtualKeysPage.setMetadata({ 'cost center': 'cc-42' })
      await virtualKeysPage.saveBtn.click()

      await expect(virtualKeysPage.metadataSection.getByText('Invalid key "cost center"')).toBeVisible()
      await expect(virtualKeysPage.sheet).toBeVisible()
    })
  })
})
