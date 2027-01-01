import type { APIRequestContext, Page } from '@playwright/test'
import { customersApi, teamsApi, virtualKeysApi } from '../../core/actions/api'
import { expect, test } from '../../core/fixtures/base.fixture'
import {
  clickSortHeader,
  deleteEach,
  expectRowOrder,
  openSortMenu,
  pickUsageSort,
  rowNames,
  withCleanup,
} from '../../core/utils/sort-helpers'
import { expectListLoadError } from '../../core/utils/test-helpers'
import { createCustomerData, createTeamData } from './governance.data'

/**
 * Seeds three entities under one prefix, created in the order b, a, c: b with no limits and two
 * virtual keys, a with a $50 budget, a 5000-token rate limit and one key, c with a $10 budget, a
 * 1000-token rate limit and no keys.
 * Runs body over them, then deletes everything it created, including after a failed create.
 */
async function withSortRows(
  request: APIRequestContext,
  kind: 'team' | 'customer',
  prefix: string,
  body: () => Promise<void>,
): Promise<void> {
  const api = kind === 'team' ? teamsApi : customersApi
  const entityIds: string[] = []
  const keyIds: string[] = []
  const createEntity = async (data: unknown) => {
    const created = (await api.create(request, data)) as { entity: { id: string } }
    const id = created.entity.id
    entityIds.push(id)
    return id
  }
  const createKey = async (owner: string) => {
    const name = `${prefix} key ${keyIds.length}`
    const data = { name, owner: { type: kind, id: owner } }
    const created = (await virtualKeysApi.create(request, data)) as { virtual_key: { id: string } }
    keyIds.push(created.virtual_key.id)
  }
  await withCleanup(
    async () => {
      const b = await createEntity({ name: `${prefix} b` })
      const a = await createEntity({
        name: `${prefix} a`,
        budgets: [{ max_limit: 50, reset_duration: '1M' }],
        rate_limit: { token_max_limit: 5000, token_reset_duration: '1h' },
      })
      await createEntity({
        name: `${prefix} c`,
        budgets: [{ max_limit: 10, reset_duration: '1M' }],
        rate_limit: { token_max_limit: 1000, token_reset_duration: '1h' },
      })
      await createKey(b)
      await createKey(b)
      await createKey(a)
      await body()
    },
    async () => [
      ...(await deleteEach('virtual key', keyIds, (id) => virtualKeysApi.delete(request, id))),
      ...(await deleteEach(kind, entityIds, (id) => api.delete(request, id))),
    ],
  )
}

/**
 * Drives every sort header of a team or customer table over rows from withSortRows, checking the order
 * the server returns. Budget usage only grows with traffic, so the usage menus are checked for the
 * request they send, the header tag, and rows without the limit staying last.
 */
async function checkEntitySortHeaders(page: Page, kind: 'team' | 'customer', prefix: string): Promise<void> {
  const path = kind === 'team' ? '/api/governance/entities/team' : '/api/governance/entities/customer'
  const rowId = `${kind}-row-`
  const header = `${kind}-sort`
  const names = (...suffixes: string[]) => suffixes.map((s) => `${prefix} ${s}`)

  await expectRowOrder(page, rowId, prefix, names('b', 'a', 'c'))

  // Beside the org chart the sort options sit in a menu; the full table has them as column headers.
  const sortMenu = page.getByTestId('org-chart-list-sort')
  if (await sortMenu.isVisible()) await sortMenu.click()
  expect((await clickSortHeader(page, `${header}-name`, path, 'name', 'asc')).ok()).toBe(true)
  await expect(page).toHaveURL(/sort_by=name/)
  await expectRowOrder(page, rowId, prefix, names('a', 'b', 'c'))
  await clickSortHeader(page, `${header}-name`, path, 'name', 'desc')
  await expectRowOrder(page, rowId, prefix, names('c', 'b', 'a'))
  await page.getByTestId(`${header}-name`).click()
  await expect(page).not.toHaveURL(/sort_by=/)
  await expectRowOrder(page, rowId, prefix, names('b', 'a', 'c'))

  await clickSortHeader(page, `${header}-virtual-keys`, path, 'virtual_key_count', 'asc')
  await expectRowOrder(page, rowId, prefix, names('c', 'a', 'b'))

  for (const direction of ['desc', 'asc'] as const) {
    const res = await pickUsageSort(page, `${header}-budget`, path, 'budget_used', direction)
    expect(res.ok()).toBe(true)
    expect(new URL(res.url()).searchParams.get('order')).toBe(direction)
    await expect(page.getByTestId(`${header}-budget`)).toContainText('% used')
    await expect.poll(async () => (await rowNames(page, rowId, prefix)).at(-1)).toBe(`${prefix} b`)
  }

  expect((await pickUsageSort(page, `${header}-budget`, path, 'budget_limit', 'desc')).ok()).toBe(true)
  await expect(page.getByTestId(`${header}-budget`)).toContainText('limit')
  await expectRowOrder(page, rowId, prefix, names('a', 'c', 'b'))

  // From a, c, b: the token limits (c 1000, a 5000) reverse the first two.
  expect((await pickUsageSort(page, `${header}-rate-limit`, path, 'rate_limit_token_limit', 'asc')).ok()).toBe(true)
  await expect(page.getByTestId(`${header}-rate-limit`)).toContainText('token limit')
  await expectRowOrder(page, rowId, prefix, names('c', 'a', 'b'))

  // Back to the default order, b first, so the token usage sort has to move b to the end.
  await openSortMenu(page, `${header}-rate-limit`)
  await page.getByTestId(`${header}-rate-limit-clear`).click()
  await expect(page).not.toHaveURL(/sort_by=/)
  await expectRowOrder(page, rowId, prefix, names('b', 'a', 'c'))

  expect((await pickUsageSort(page, `${header}-rate-limit`, path, 'rate_limit_tokens', 'desc')).ok()).toBe(true)
  await expect(page.getByTestId(`${header}-rate-limit`)).toContainText('tokens')
  await expect.poll(async () => (await rowNames(page, rowId, prefix)).at(-1)).toBe(`${prefix} b`)

  await openSortMenu(page, `${header}-rate-limit`)
  await page.getByTestId(`${header}-rate-limit-clear`).click()
  await expect(page).not.toHaveURL(/sort_by=/)
}

const createdTeams: string[] = []

/**
 * Fails the list read and expects its error, not the empty state. The entity list's error
 * paragraph has no test id, so it is matched by the message.
 */
async function expectEntityListLoadError(page: Page, entityType: string, prefix: string) {
  const apiPath = `/api/governance/entities/${entityType}`
  await page.route(
    (url) => url.pathname === apiPath,
    (route) =>
      route.request().method() === 'GET'
        ? route.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ error: { message: 'database is down' } }) })
        : route.fallback(),
  )
  await page.reload()
  await expect(page.getByText(/database is down/i)).toBeVisible()
  await expect(page.getByTestId(`${prefix}-empty-state`)).toHaveCount(0)
}
const createdCustomers: string[] = []

test.describe('Governance - Teams', () => {
  test.describe.configure({ mode: 'serial' })
  test.beforeEach(async ({ governancePage }) => {
    await governancePage.gotoTeams()
  })

  test.afterEach(async ({ governancePage }) => {
    await governancePage.closeTeamDialog()
    for (const name of [...createdTeams]) {
      try {
        const exists = await governancePage.teamExists(name)
        if (exists) {
          await governancePage.deleteTeam(name)
        }
      } catch (e) {
        console.error(`[CLEANUP] Failed to delete team ${name}:`, e)
      }
    }
    createdTeams.length = 0
    for (const name of [...createdCustomers]) {
      try {
        await governancePage.gotoCustomers()
        const exists = await governancePage.customerExists(name)
        if (exists) {
          await governancePage.deleteCustomer(name)
        }
      } catch (e) {
        console.error(`[CLEANUP] Failed to delete customer ${name}:`, e)
      }
    }
    createdCustomers.length = 0
  })

  test('should display create team button or empty state', async ({ governancePage }) => {
    // The list header and the empty state share one test id.
    await expect(governancePage.teamsCreateBtn.first()).toBeVisible()
  })

  test('old teams route redirects to the entity list', async ({ governancePage, page }) => {
    await page.goto('/workspace/governance/teams')
    await expect(page).toHaveURL(/\/workspace\/governance\/entities\/team/)
    await expect(governancePage.teamsCreateBtn.first()).toBeVisible()
  })

  test('should create a team', async ({ governancePage }) => {
    const teamData = createTeamData({ name: `E2E Test Team ${Date.now()}` })
    createdTeams.push(teamData.name)

    await governancePage.createTeam(teamData)

    const exists = await governancePage.teamExists(teamData.name)
    expect(exists).toBe(true)
  })

  test('should edit a team', async ({ governancePage }) => {
    const teamData = createTeamData({ name: `E2E Edit Team ${Date.now()}` })
    createdTeams.push(teamData.name)
    await governancePage.createTeam(teamData)

    await governancePage.editTeam(teamData.name, { budget: { maxLimit: 129 } })

    const exists = await governancePage.teamExists(teamData.name)
    expect(exists).toBe(true)
  })

  test('should set and clear content logging for a team', async ({ governancePage }) => {
    const teamData = createTeamData({ name: `E2E Content Logging Team ${Date.now()}`, contentLogging: 'disabled' })
    createdTeams.push(teamData.name)
    await governancePage.createTeam(teamData)

    // The choice made on create is what the editor shows when the team is reopened.
    expect(await governancePage.getTeamContentLogging(teamData.name)).toBe('disabled')

    // Back to inherit: the update sends null, and the editor must not read that as "off".
    await governancePage.editTeam(teamData.name, { contentLogging: 'inherit' })
    expect(await governancePage.getTeamContentLogging(teamData.name)).toBe('inherit')

    // And the third state is a decision of its own, distinct from inherit.
    await governancePage.editTeam(teamData.name, { contentLogging: 'enabled' })
    expect(await governancePage.getTeamContentLogging(teamData.name)).toBe('enabled')
  })

  test('should create team with customer assignment', async ({ governancePage }) => {
    await governancePage.gotoTeams()
    // 1. Create a customer (UI)
    const customerData = createCustomerData({ name: `E2E Customer For Team ${Date.now()}` })
    createdCustomers.push(customerData.name)
    await governancePage.gotoCustomers()
    await governancePage.createCustomer(customerData)

    // 2. Go to Teams and create a team, assign the customer from the create-team dropdown (UI)
    await governancePage.gotoTeams()
    const teamData = createTeamData({
      name: `E2E Team With Customer ${Date.now()}`,
      customerName: customerData.name,
    })
    createdTeams.push(teamData.name)
    // Only the enterprise detail sheet has a Belongs to tab; OSS builds link records over the API alone.
    await governancePage.createRecord('team', teamData.name)
    if (!(await governancePage.isEnterpriseDetailSheet('team'))) {
      test.skip(true, 'Linking a team into a customer from the UI needs the enterprise detail sheet')
    }
    await governancePage.linkTeamToCustomer(customerData.name)
    await governancePage.closeDetailSheet('team')

    // 3. Validate in UI that the customer was assigned (via data-testid)
    await expect(governancePage.getTeamRow(teamData.name)).toBeVisible({ timeout: 10000 })
    const customerCell = governancePage.getTeamRowCustomerCell(teamData.name)
    await expect(customerCell).toContainText(customerData.name)
  })

  test('customer picker reaches customers past the first page', async ({ governancePage, virtualKeysPage, request }) => {
    // The picker fetches 20 rows a page; seed more than that under one prefix. The VK owner
    // control is the customer picker every build has.
    const prefix = `E2E Pager ${Date.now()}`
    const ids: string[] = []
    try {
      for (let i = 0; i < 23; i++) {
        const created = await customersApi.create(request, { name: `${prefix} ${String(i).padStart(2, '0')}` })
        ids.push(created.entity.id)
      }

      await virtualKeysPage.goto()
      await virtualKeysPage.openOwnerRecordPicker('Customer')
      const search = governancePage.page.getByPlaceholder('Search customers...')
      await search.fill(prefix)

      const options = governancePage.page.getByRole('option').filter({ hasText: prefix })
      await expect(options).toHaveCount(20, { timeout: 10000 })

      // Scrolling to the bottom loads the next page.
      const list = governancePage.page.locator('[data-slot="search-select-list"]')
      await expect
        .poll(
          async () => {
            await list.evaluate((el) => el.scrollTo({ top: el.scrollHeight }))
            return options.count()
          },
          { timeout: 10000 },
        )
        .toBe(23)
    } finally {
      for (const id of ids) await customersApi.delete(request, id)
    }
  })

  test('should delete a team', async ({ governancePage }) => {
    const teamData = createTeamData({ name: `E2E Delete Team ${Date.now()}` })
    createdTeams.push(teamData.name)
    await governancePage.createTeam(teamData)

    let exists = await governancePage.teamExists(teamData.name)
    expect(exists).toBe(true)

    await governancePage.deleteTeam(teamData.name)
    const idx = createdTeams.indexOf(teamData.name)
    if (idx >= 0) createdTeams.splice(idx, 1)

    exists = await governancePage.teamExists(teamData.name)
    expect(exists).toBe(false)
  })

  test('sorts teams by name, virtual keys, budget and rate limit', async ({ page, request }) => {
    const prefix = `E2E Team Sort ${Date.now()}`
    await withSortRows(request, 'team', prefix, async () => {
      await page.goto(`/workspace/governance/teams?search=${encodeURIComponent(prefix)}`)
      await checkEntitySortHeaders(page, 'team', prefix)
    })
  })

  test('should show the load error instead of the empty state when teams fail to load', async ({ page }) => {
    await expectEntityListLoadError(page, 'team', 'team')
  })
})

test.describe('Governance - Customers', () => {
  test.describe.configure({ mode: 'serial' })
  test.beforeEach(async ({ governancePage }) => {
    await governancePage.gotoCustomers()
  })

  test.afterEach(async ({ governancePage }) => {
    for (const name of [...createdCustomers]) {
      try {
        const exists = await governancePage.customerExists(name)
        if (exists) {
          await governancePage.deleteCustomer(name)
        }
      } catch (e) {
        console.error(`[CLEANUP] Failed to delete customer ${name}:`, e)
      }
    }
    createdCustomers.length = 0
  })

  test('should display create customer button or empty state', async ({ governancePage }) => {
    await expect(governancePage.customersCreateBtn.first()).toBeVisible()
  })

  test('sorts customers by name, virtual keys, budget and rate limit', async ({ page, request }) => {
    const prefix = `E2E Customer Sort ${Date.now()}`
    await withSortRows(request, 'customer', prefix, async () => {
      await page.goto(`/workspace/governance/customers?search=${encodeURIComponent(prefix)}`)
      await checkEntitySortHeaders(page, 'customer', prefix)
    })
  })

  test('should show the load error instead of the empty state when customers fail to load', async ({ page }) => {
    await expectEntityListLoadError(page, 'customer', 'customer')
  })

  test('the create sheet asks for a name only', async ({ governancePage }) => {
    await governancePage.customersCreateBtn.first().click()
    await expect(governancePage.customerCreateDialog).toBeVisible({ timeout: 5000 })
    await expect(governancePage.customerCreateDialog.getByTestId('customer-name-input')).toBeVisible()
    // Limits are set afterwards from the record's detail sheet.
    await expect(governancePage.customerCreateDialog.getByTestId('customer-budgets')).toHaveCount(0)
    await expect(governancePage.customerCreateDialog.getByTestId('customer-create-submit-btn')).toBeDisabled()

    await governancePage.page.getByTestId('customer-create-cancel-btn').click()
    await expect(governancePage.customerCreateDialog).not.toBeVisible({ timeout: 5000 })
  })

  test('should create a customer', async ({ governancePage }) => {
    const customerData = createCustomerData({ name: `E2E Test Customer ${Date.now()}` })
    createdCustomers.push(customerData.name)

    await governancePage.createCustomer(customerData)

    const exists = await governancePage.customerExists(customerData.name)
    expect(exists).toBe(true)
  })

  test('should edit a customer', async ({ governancePage }) => {
    const customerData = createCustomerData({ name: `E2E Edit Customer ${Date.now()}` })
    createdCustomers.push(customerData.name)
    await governancePage.createCustomer(customerData)

    const newName = `E2E Edited Customer ${Date.now()}`
    createdCustomers[createdCustomers.length - 1] = newName
    await governancePage.editCustomer(customerData.name, { name: newName })

    const oldExists = await governancePage.customerExists(customerData.name)
    const newExists = await governancePage.customerExists(newName)
    expect(oldExists).toBe(false)
    expect(newExists).toBe(true)
  })

  test('should delete a customer', async ({ governancePage }) => {
    const customerData = createCustomerData({ name: `E2E Delete Customer ${Date.now()}` })
    createdCustomers.push(customerData.name)
    await governancePage.createCustomer(customerData)

    let exists = await governancePage.customerExists(customerData.name)
    expect(exists).toBe(true)

    await governancePage.deleteCustomer(customerData.name)
    const idx = createdCustomers.indexOf(customerData.name)
    if (idx >= 0) createdCustomers.splice(idx, 1)

    exists = await governancePage.customerExists(customerData.name)
    expect(exists).toBe(false)
  })
})
