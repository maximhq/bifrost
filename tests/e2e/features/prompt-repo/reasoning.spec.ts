import { expect, test } from '../../core/fixtures/base.fixture'

test('uses the saved reasoning effort and keeps reasoning separate from the answer', async ({ page }) => {
  const prompt = { id: 'reasoning', name: 'Reasoning example' }
  const version = {
    id: 1,
    prompt_id: prompt.id,
    version_number: 1,
    created_at: '2026-01-01T00:00:00Z',
    provider: 'openai',
    model: 'test-model',
    model_params: { reasoning_effort: 'high', reasoning: { max_tokens: 512 } },
    messages: [],
  }
  await page.route('**/api/prompt-repo/folders', route => route.fulfill({ json: { folders: [] } }))
  await page.route('**/api/prompt-repo/prompts', route => route.fulfill({ json: { prompts: [prompt] } }))
  await page.route('**/api/prompt-repo/prompts/reasoning/sessions', route => route.fulfill({ json: { sessions: [] } }))
  await page.route('**/api/prompt-repo/prompts/reasoning/versions', route => route.fulfill({ json: { versions: [version] } }))
  await page.route('**/api/prompt-repo/versions/1', route => route.fulfill({ json: { version } }))
  await page.route('**/api/models/parameters?model=test-model', route => route.fulfill({
    json: { supports_reasoning: true, model_parameters: [{ id: 'reasoning_effort', type: 'text', label: 'Legacy effort' }] },
  }))
  await page.route('**/v1/responses', route => route.fulfill({
    json: {
      status: 'completed',
      output: [
        { type: 'reasoning', summary: [{ type: 'summary_text', text: 'Check the values' }] },
        { type: 'message', role: 'assistant', content: [{ type: 'output_text', text: 'The answer is four.' }] },
      ],
    },
  }))

  await page.goto('/workspace/prompt-repo?promptId=reasoning&versionId=1')
  await expect(page.getByTestId('settings-reasoning-effort')).toHaveText('High')
  await expect(page.getByText('Legacy effort')).toHaveCount(0)
  await page.getByTestId('settings-reasoning-summary').click()
  await page.getByTestId('settings-reasoning-summary-concise').click()
  await page.getByTestId('new-message-textarea').fill('What is two plus two?')
  const request = page.waitForRequest('**/v1/responses')
  await page.getByTestId('new-message-run').click()
  expect((await request).postDataJSON().reasoning).toEqual({ effort: 'high', summary: 'concise', max_tokens: 512 })
  await expect(page.getByText('The answer is four.')).toBeVisible()
  const toggle = page.getByTestId('assistant-reasoning-toggle')
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await toggle.click()
  await expect(page.getByText('Check the values')).toBeVisible()
})
