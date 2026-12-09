import { expect, Page, Response } from '@playwright/test'

/**
 * The names of the rows whose `data-testid` is `${rowIdPrefix}${name}`, in the order the table shows
 * them, keeping only names that start with `namePrefix`.
 */
export async function rowNames(page: Page, rowIdPrefix: string, namePrefix: string): Promise<string[]> {
  const ids = await page
    .locator(`tr[data-testid^="${rowIdPrefix}${namePrefix}"]`)
    .evaluateAll((rows) => rows.map((row) => row.getAttribute('data-testid') ?? ''))
  return ids.map((id) => id.slice(rowIdPrefix.length))
}

/** Waits until the table shows exactly `expected`, in order. */
export async function expectRowOrder(page: Page, rowIdPrefix: string, namePrefix: string, expected: string[]): Promise<void> {
  await expect.poll(() => rowNames(page, rowIdPrefix, namePrefix), { timeout: 10000 }).toEqual(expected)
}

/**
 * Resolves with the next list response from `path` that carries `sort_by=<sortBy>` and `order=<order>`.
 * Matching the order keeps a background poll of the previous direction from answering for the new one.
 */
export function waitForSortedList(page: Page, path: string, sortBy: string, order: 'asc' | 'desc'): Promise<Response> {
  return page.waitForResponse((res) => {
    const url = new URL(res.url())
    return (
      url.pathname.endsWith(path) &&
      url.searchParams.get('sort_by') === sortBy &&
      (url.searchParams.get('order') ?? url.searchParams.get('sort_order')) === order &&
      res.request().method() === 'GET'
    )
  })
}

/**
 * Opens a usage sort menu and picks one mode and direction, returning the list response that follows.
 */
export async function pickUsageSort(
  page: Page,
  headerTestId: string,
  path: string,
  sortBy: string,
  direction: 'asc' | 'desc',
): Promise<Response> {
  await openSortMenu(page, headerTestId)
  const [response] = await Promise.all([
    waitForSortedList(page, path, sortBy, direction),
    page.getByTestId(`${headerTestId}-${sortBy}-${direction}`).click(),
  ])
  return response
}

/**
 * Opens a sort menu. A menu reopened while the last one is still animating closed shuts again, so
 * this waits for that one to go first.
 */
export async function openSortMenu(page: Page, headerTestId: string): Promise<void> {
  const menu = page.getByRole('menu')
  await expect(menu).toHaveCount(0)
  await page.getByTestId(headerTestId).click()
  await expect(menu).toBeVisible()
}

/** Clicks a plain sort header and returns the list response for the direction it moves to. */
export async function clickSortHeader(
  page: Page,
  headerTestId: string,
  path: string,
  sortBy: string,
  order: 'asc' | 'desc',
): Promise<Response> {
  const [response] = await Promise.all([waitForSortedList(page, path, sortBy, order), page.getByTestId(headerTestId).click()])
  return response
}

/** Deletes every id with del, carrying on past a failure, and describes each one that did not delete. */
export async function deleteEach(label: string, ids: string[], del: (id: string) => Promise<boolean>): Promise<string[]> {
  const failures: string[] = []
  for (const id of ids) {
    const deleted = await del(id).catch((e: unknown) => {
      failures.push(`${label} ${id}: ${e instanceof Error ? e.message : String(e)}`)
      return true
    })
    if (!deleted) failures.push(`${label} ${id}: the delete was refused`)
  }
  return failures
}

/**
 * Runs body, then cleanup, whatever body did. A cleanup that leaves rows behind fails a test that
 * otherwise passed; when the test already failed it is logged instead, so the original failure is the
 * one reported.
 */
export async function withCleanup(body: () => Promise<void>, cleanup: () => Promise<string[]>): Promise<void> {
  let failed = false
  try {
    await body()
  } catch (e) {
    failed = true
    throw e
  } finally {
    const failures = await cleanup()
    if (failures.length > 0) {
      const message = `cleanup left rows behind: ${failures.join('; ')}`
      if (failed) console.error(message)
      else throw new Error(message)
    }
  }
}
