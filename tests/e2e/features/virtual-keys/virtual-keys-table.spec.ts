import { expect, test } from '../../core/fixtures/base.fixture'
import type { VirtualKeysPage } from './pages/virtual-keys.page'
import { createVirtualKeyData } from './virtual-keys.data'
import { expectListLoadError } from '../../core/utils/test-helpers'
import { virtualKeysApi } from '../../core/actions/api'
import {
  clickSortHeader,
  deleteEach,
  expectRowOrder,
  openSortMenu,
  pickUsageSort,
  rowNames,
  withCleanup,
} from '../../core/utils/sort-helpers'

async function skipIfConfigStoreMissing(virtualKeysPage: VirtualKeysPage): Promise<void> {
  const missingConfigStore = await virtualKeysPage.page
    .getByText('Config store setup is missing.')
    .isVisible({ timeout: 1000 })
    .catch(() => false)

  test.skip(missingConfigStore, 'Config store setup is missing; virtual-key E2E tests require a configured config store.')
}

// Track VKs created in Virtual Keys Table tests for cleanup
const tableTestVKs: string[] = []

test.describe('Virtual Keys Table', () => {
  test.beforeEach(async ({ virtualKeysPage }) => {
    await virtualKeysPage.goto()
    await skipIfConfigStoreMissing(virtualKeysPage)
  })

  test.afterEach(async ({ virtualKeysPage }) => {
    await virtualKeysPage.closeSheet()
    if (tableTestVKs.length > 0) {
      await virtualKeysPage.cleanupVirtualKeys([...tableTestVKs])
      tableTestVKs.length = 0
    }
  })

  test('should display virtual keys table', async ({ virtualKeysPage }) => {
    await virtualKeysPage.page.getByRole('heading', { name: /Virtual Keys/i }).or(virtualKeysPage.emptyState).first().waitFor({ state: 'visible', timeout: 10000 })
    const hadTable = await virtualKeysPage.table.isVisible().catch(() => false)
    if (!hadTable) {
      await expect(virtualKeysPage.emptyState).toBeVisible({ timeout: 10000 })
    } else {
      await expect(virtualKeysPage.table).toBeVisible({ timeout: 10000 })
    }
    const vkData = createVirtualKeyData({ name: `Table test VK ${Date.now()}`, description: 'For table display test' })
    tableTestVKs.push(vkData.name)
    await virtualKeysPage.createVirtualKey(vkData)
    await expect(virtualKeysPage.table).toBeVisible({ timeout: 10000 })
    await expect(virtualKeysPage.table.locator('th', { hasText: 'Name' })).toBeVisible()
    await expect(virtualKeysPage.table.locator('th', { hasText: 'Key' })).toBeVisible()
  })

  test('should show empty state when no virtual keys', async ({ virtualKeysPage }) => {
    await virtualKeysPage.page.getByRole('heading', { name: /Virtual Keys/i }).or(virtualKeysPage.emptyState).first().waitFor({ state: 'visible', timeout: 10000 })
    const tableVisible = await virtualKeysPage.table.isVisible().catch(() => false)
    if (tableVisible) {
      test.skip(true, 'Pre-existing virtual keys found; empty-state assertion requires isolated data.')
      return
    }
    await expect(virtualKeysPage.emptyState).toBeVisible({ timeout: 10000 })
  })

  test('sorts by name, budget and rate limit', async ({ page, request }) => {
    // Created b, a, c: b has no limits, a a $50 budget and 5000 tokens, c a $10 budget and 1000 tokens. Budget
    // usage only grows with traffic, so the usage menus are checked for the request they send, the
    // header tag, and keys without the limit staying last.
    const prefix = `E2E VK Sort ${Date.now()}`
    const path = '/api/governance/virtual-keys'
    const names = (...suffixes: string[]) => suffixes.map((s) => `${prefix} ${s}`)
    const ids: string[] = []
    const createKey = async (data: unknown) => {
      const created = (await virtualKeysApi.create(request, data)) as { virtual_key: { id: string } }
      ids.push(created.virtual_key.id)
    }
    await withCleanup(async () => {
      await createKey({ name: `${prefix} b`, is_active: true })
      await createKey({
        name: `${prefix} a`,
        is_active: true,
        budgets: [{ max_limit: 50, reset_duration: '1M' }],
        rate_limit: { token_max_limit: 5000, token_reset_duration: '1h' },
      })
      await createKey({
        name: `${prefix} c`,
        is_active: true,
        budgets: [{ max_limit: 10, reset_duration: '1M' }],
        rate_limit: { token_max_limit: 1000, token_reset_duration: '1h' },
      })
      await page.goto(`/workspace/governance/virtual-keys?search=${encodeURIComponent(prefix)}`)
      await expectRowOrder(page, 'vk-row-', prefix, names('b', 'a', 'c'))

      expect((await clickSortHeader(page, 'vk-sort-name', path, 'name', 'asc')).ok()).toBe(true)
      await expectRowOrder(page, 'vk-row-', prefix, names('a', 'b', 'c'))
      await clickSortHeader(page, 'vk-sort-name', path, 'name', 'desc')
      await expectRowOrder(page, 'vk-row-', prefix, names('c', 'b', 'a'))

      for (const direction of ['desc', 'asc'] as const) {
        const res = await pickUsageSort(page, 'vk-sort-budget', path, 'budget_used', direction)
        expect(res.ok()).toBe(true)
        expect(new URL(res.url()).searchParams.get('order')).toBe(direction)
        await expect(page.getByTestId('vk-sort-budget')).toContainText('% used')
        await expect.poll(async () => (await rowNames(page, 'vk-row-', prefix)).at(-1)).toBe(`${prefix} b`)
      }

      expect((await pickUsageSort(page, 'vk-sort-budget', path, 'budget_spent', 'desc')).ok()).toBe(true)
      await expect(page.getByTestId('vk-sort-budget')).toContainText('spent')

      expect((await pickUsageSort(page, 'vk-sort-budget', path, 'budget_limit', 'desc')).ok()).toBe(true)
      await expect(page.getByTestId('vk-sort-budget')).toContainText('limit')
      await expectRowOrder(page, 'vk-row-', prefix, names('a', 'c', 'b'))

      // From a, c, b: the token limits (c 1000, a 5000) reverse the first two.
      expect((await pickUsageSort(page, 'vk-sort-rate-limit', path, 'rate_limit_token_limit', 'asc')).ok()).toBe(true)
      await expect(page.getByTestId('vk-sort-rate-limit')).toContainText('token limit')
      await expectRowOrder(page, 'vk-row-', prefix, names('c', 'a', 'b'))

      // Back to the default order, b first, so the token usage sort has to move b to the end.
      await openSortMenu(page, 'vk-sort-rate-limit')
      await page.getByTestId('vk-sort-rate-limit-clear').click()
      await expect(page).not.toHaveURL(/sort_by=/)
      await expectRowOrder(page, 'vk-row-', prefix, names('b', 'a', 'c'))

      expect((await pickUsageSort(page, 'vk-sort-rate-limit', path, 'rate_limit_tokens', 'desc')).ok()).toBe(true)
      await expect.poll(async () => (await rowNames(page, 'vk-row-', prefix)).at(-1)).toBe(`${prefix} b`)

      await openSortMenu(page, 'vk-sort-rate-limit')
      await page.getByTestId('vk-sort-rate-limit-clear').click()
      await expect(page).not.toHaveURL(/sort_by=/)
    }, () => deleteEach('virtual key', ids, (id) => virtualKeysApi.delete(request, id)))
  })

  test('a sort menu closed by mouse returns focus without a ring, and with one after a key press', async ({ page, request }) => {
    const name = `E2E VK Sort Focus ${Date.now()}`
    const created = (await virtualKeysApi.create(request, { name, is_active: true })) as { virtual_key: { id: string } }
    const header = page.getByTestId('vk-sort-budget')
    const headerFocus = () =>
      header.evaluate((el) => ({ focused: document.activeElement === el, ring: el.matches(':focus-visible') }))
    await withCleanup(async () => {
      await page.goto(`/workspace/governance/virtual-keys?search=${encodeURIComponent(name)}`)
      await expect(page.getByTestId(`vk-row-${name}`)).toBeVisible()

      // Opened by mouse, closed by clicking outside: focus returns to the header, without a ring.
      await openSortMenu(page, 'vk-sort-budget')
      await page.mouse.click(5, 5)
      await expect(page.getByRole('menu')).toHaveCount(0)
      await expect.poll(headerFocus).toEqual({ focused: true, ring: false })

      // Opened by mouse, then used from the keyboard: Escape returns focus to the header with its ring.
      await openSortMenu(page, 'vk-sort-budget')
      await page.keyboard.press('ArrowDown')
      await page.keyboard.press('Escape')
      await expect(page.getByRole('menu')).toHaveCount(0)
      await expect.poll(headerFocus).toEqual({ focused: true, ring: true })

      // Opened by keyboard: the ring stays when it closes.
      await page.keyboard.press('Enter')
      await expect(page.getByRole('menu')).toBeVisible()
      await page.keyboard.press('Escape')
      await expect(page.getByRole('menu')).toHaveCount(0)
      await expect.poll(headerFocus).toEqual({ focused: true, ring: true })
    }, () => deleteEach('virtual key', [created.virtual_key.id], (id) => virtualKeysApi.delete(request, id)))
  })

  test('a budget tooltip over the header does not swallow the header click', async ({ page, request }) => {
    // The first row's budget tooltip opens above its cell, over the Budget header. A click on the
    // header there must reach the header, not the tooltip and through it the row's sheet.
    const name = `E2E VK Tooltip ${Date.now()}`
    const created = (await virtualKeysApi.create(request, {
      name,
      is_active: true,
      budgets: [{ max_limit: 50, reset_duration: '1M' }],
    })) as { virtual_key: { id: string } }
    await withCleanup(async () => {
      await page.goto(`/workspace/governance/virtual-keys?search=${encodeURIComponent(name)}`)
      await page.getByTestId(`vk-row-${name}`).getByText('$50.00').hover()
      await expect(page.locator('[data-slot="tooltip-content"]').first()).toBeVisible()
      const box = (await page.getByTestId('vk-sort-budget').boundingBox())!
      await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2, { steps: 10 })
      await page.mouse.down()
      await page.mouse.up()
      await expect(page.getByRole('menu')).toBeVisible()
      await expect(page).not.toHaveURL(/selected_vk=/)
    }, () => deleteEach('virtual key', [created.virtual_key.id], (id) => virtualKeysApi.delete(request, id)))
  })

  test('should show the load error instead of the empty state when virtual keys fail to load', async ({ page }) => {
    await expectListLoadError(page, '/api/governance/virtual-keys', 'virtual-keys-load-error', 'virtual-keys-empty-state')
  })
})

test.describe('Virtual key table with mocked API responses', () => {
  test.use({ skipAutoLogin: true })

  test.beforeEach(async ({ page }) => {
    await page.route('**/api/**', async route => {
      const url = new URL(route.request().url())
      if (url.pathname === '/api/session/is-auth-enabled') {
        await route.fulfill({ json: { is_auth_enabled: false, has_valid_token: false, auth_type: 'none', inference_auth_enforced: false } })
      } else if (url.pathname === '/api/version') {
        await route.fulfill({ json: '1.0.0' })
      } else if (url.pathname === '/api/config') {
        await route.fulfill({ json: { client_config: {}, auth_config: null, framework_config: {}, is_db_connected: true, metadata: { onboarding_dismissed: true } } })
      } else {
        await route.fulfill({ json: {} })
      }
    })
  })

  test('shows the effective active state in the table and when opening a key outside the current page', async ({ page }) => {
    const legacy = {
      id: 'legacy', name: 'Legacy key', value: 'test-value',
      created_at: '2025-01-01T00:00:00Z', updated_at: '2025-01-01T00:00:00Z',
    }
    const disabled = { ...legacy, id: 'disabled', name: 'Disabled key', is_active: false }
    const offPage = { ...legacy, id: 'off-page', name: 'Off-page key', is_active: null }
    await page.route(url => url.pathname === '/api/governance/virtual-keys', route =>
      route.fulfill({ json: { virtual_keys: [legacy, disabled], count: 2, total_count: 3, limit: 2, offset: 0 } }))
    await page.route('**/api/governance/virtual-keys/off-page', route =>
      route.fulfill({ json: { virtual_key: offPage, virtual_mcp_ids: [] } }))

    await page.goto('/workspace/governance/virtual-keys')
    await expect(page.getByTestId('vk-active-switch-Legacy key')).toBeChecked()
    await expect(page.getByTestId('vk-active-switch-Disabled key')).not.toBeChecked()

    await page.goto('/workspace/governance/virtual-keys?selected_vk=off-page')
    const details = page.getByRole('dialog')
    await expect(details.getByText('Off-page key', { exact: true })).toBeVisible()
    await expect(details.getByText('Active', { exact: true })).toBeVisible()
  })

  // A shared or hand-edited link can carry a metadata filter key the server refuses. The page must not
  // send it (every list and export request would fail with 400) and must offer to clear it.
  test('an invalid metadata_key in the link is not sent and can be cleared', async ({ page }) => {
    const listQueries: string[] = []
    await page.route(url => url.pathname === '/api/governance/virtual-keys', route => {
      listQueries.push(new URL(route.request().url()).search)
      return route.fulfill({ json: { virtual_keys: [], count: 0, total_count: 0, limit: 25, offset: 0 } })
    })

    await page.goto('/workspace/governance/virtual-keys?metadata_key=cost%20center&metadata_value=cc-42')
    await expect(page.getByTestId('vk-metadata-filter-invalid-alert')).toBeVisible()
    await expect.poll(() => listQueries.length).toBeGreaterThan(0)
    expect(listQueries.every(q => !q.includes('metadata_'))).toBe(true)

    await page.getByTestId('vk-metadata-filter-invalid-clear-btn').click()
    await expect(page.getByTestId('vk-metadata-filter-invalid-alert')).toHaveCount(0)
    await expect(page).not.toHaveURL(/metadata_key=/)
  })
})
