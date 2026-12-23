import { expect, test } from '../../core/fixtures/base.fixture'

test('pricing override validation and submission use the same Unicode whitespace rules', async ({ page }) => {
  const override = {
    id: 'unicode', name: 'Unicode pricing', scope_kind: 'global', match_type: 'exact',
    pattern: 'gpt-4o', request_types: ['chat_completion'], pricing_patch: '{"input_cost_per_token":1}',
  }
  const endpoint = '**/api/governance/pricing-overrides'
  await page.route(`${endpoint}?*`, route => route.fulfill({ json: { pricing_overrides: [override], total_count: 1 } }))
  await page.route(`${endpoint}/unicode`, route => route.fulfill({ json: { pricing_override: override } }))
  await page.goto('/workspace/custom-pricing/overrides')
  await page.getByTestId('pricing-override-actions-btn-unicode').click()
  await page.getByTestId('pricing-override-edit-btn-unicode').click()

  const pattern = page.getByTestId('pricing-override-pattern-input')
  const save = page.getByTestId('pricing-override-save-btn')
  await pattern.fill('\u0085')
  await save.click()
  await expect(page.getByText('Pattern is required', { exact: true })).toBeVisible()

  await pattern.fill('\u0085\uFEFFgpt-4o\u0085')
  const update = page.waitForRequest(`${endpoint}/unicode`)
  await save.click()
  expect((await update).postDataJSON().pattern).toBe('\uFEFFgpt-4o')
})
