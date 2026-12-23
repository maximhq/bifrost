import type { Page } from '@playwright/test'
import { expect, test } from '../../core/fixtures/base.fixture'

const CARD_URL = 'https://agentcore.example.invalid/runtimes/research/invocations/.well-known/agent-card.json?qualifier=prod'

// Saving an agent fetches its card, which needs a live signed agent, so the agents API is
// mocked here. tests/agentgateway covers the same settings against a real gateway.
async function mockAgentsAPI(page: Page, cardReady?: Promise<void>) {
  const inspected: Record<string, any>[] = []
  const saved: Record<string, any>[] = []
  await page.route(/\/api\/agents(\/.*)?$/, async (route) => {
    const request = route.request()
    if (request.url().endsWith('/inspect')) {
      inspected.push(request.postDataJSON())
      await cardReady
      await route.fulfill({
        json: { name: 'Research', capabilities: {}, signature_count: 0, security_schemes: [], security_requirements: [] },
      })
      return
    }
    if (request.method() === 'GET') {
      await route.fulfill({ json: { agents: saved.slice(-1), count: Math.min(saved.length, 1) } })
      return
    }
    const now = new Date().toISOString()
    saved.push({ ...saved.at(-1), created_at: now, updated_at: now, ...request.postDataJSON() })
    await route.fulfill({ json: saved.at(-1) })
  })
  return { inspected, saved }
}

test.describe('Agent Gateway - AWS SigV4', () => {
  test('should sign the card fetch and requests, and keep both settings through edit and refetch', async ({ page }) => {
    const name = `agentcore-research-${Date.now()}`
    const { inspected, saved } = await mockAgentsAPI(page)
    await page.goto('/workspace/agent-gateway')
    await page.getByTestId('create-agent-btn').click()
    await page.getByTestId('agent-name-input').fill(name)
    await page.getByTestId('agent-card-url-input').fill(CARD_URL)

    // The card fetch is not sent until its region is valid.
    await page.getByTestId('agent-card-options-toggle').click()
    await page.getByTestId('agent-card-auth-type-select').click()
    await page.getByTestId('agent-card-auth-type-aws-sigv4').click()
    await page.getByTestId('agent-card-fetch-button').click()
    await expect(page.getByText('Region is required')).toBeVisible()
    expect(inspected).toHaveLength(0)
    await page.getByTestId('agent-card-auth-aws-sigv4-region-input').fill('us-east-1')
    await page.getByTestId('agent-card-fetch-button').click()
    await expect.poll(() => inspected.length).toBe(1)
    expect(inspected[0].discovery_auth.type).toBe('aws_sigv4')
    expect(inspected[0].discovery_auth.aws_sigv4.region.value).toBe('us-east-1')

    await page.getByTestId('agent-manual-auth-switch').click()
    await page.getByTestId('agent-runtime-auth-type-select').click()
    await page.getByTestId('agent-runtime-auth-type-aws-sigv4').click()
    await page.getByTestId('agent-runtime-auth-aws-sigv4-region-input').fill('us-east-1')
    await page.getByTestId('agent-runtime-auth-aws-sigv4-role-arn-input').fill('env.AGENTCORE_ROLE_ARN')

    // A signature owns the Authorization header, so the caller's cannot replace it.
    await page.getByTestId('agent-forward-credential-switch').click()
    await page.getByTestId('agent-forward-credential-policy').click()
    await expect(page.getByRole('option', { name: 'Use the incoming Bifrost' })).toBeDisabled()
    await page.keyboard.press('Escape')

    await page.getByTestId('agent-save-button').click()
    await expect(page.getByTestId('agent-save-button')).toHaveCount(0)

    await page.getByTestId(`agent-actions-${name}-btn`).click()
    await page.getByTestId(`agent-edit-${name}-menu-item`).click()
    await expect(page.getByTestId('agent-runtime-auth-aws-sigv4-fields')).toBeVisible()
    await expect(page.getByTestId('agent-card-auth-aws-sigv4-region-input')).toHaveValue('us-east-1')
    await page.getByTestId('agent-card-fetch-button').click()
    await expect.poll(() => inspected.length).toBe(2)
    expect(inspected[1].discovery_auth.aws_sigv4.region.value).toBe('us-east-1')
    await expect(page.getByTestId('agent-card-preview')).toBeVisible()
    await expect(page.getByTestId('agent-runtime-auth-aws-sigv4-fields')).toBeVisible()
    await page.getByTestId('agent-save-button').click()
    await expect(page.getByTestId('agent-save-button')).toHaveCount(0)

    expect(saved).toHaveLength(2)
    for (const agent of saved) {
      expect(agent.discovery_auth.type).toBe('aws_sigv4')
      expect(agent.discovery_auth.aws_sigv4.region.value).toBe('us-east-1')
      expect(agent.runtime_auth.type).toBe('aws_sigv4')
      expect(agent.runtime_auth.aws_sigv4.region.value).toBe('us-east-1')
      expect(agent.runtime_auth.aws_sigv4.role_arn.ref).toBe('env.AGENTCORE_ROLE_ARN')
      expect(agent.forward_accepted_credential_overrides_auth).toBe(false)
    }
  })

  test('should keep SigV4 chosen while the card is still loading', async ({ page }) => {
    let releaseCard = () => {}
    const { inspected } = await mockAgentsAPI(page, new Promise<void>((resolve) => (releaseCard = resolve)))
    await page.goto('/workspace/agent-gateway')
    await page.getByTestId('create-agent-btn').click()
    await page.getByTestId('agent-card-url-input').fill(CARD_URL)
    await page.getByTestId('agent-card-fetch-button').click()
    await expect.poll(() => inspected.length).toBe(1)

    await page.getByTestId('agent-manual-auth-switch').click()
    await page.getByTestId('agent-runtime-auth-type-select').click()
    await page.getByTestId('agent-runtime-auth-type-aws-sigv4').click()
    await page.getByTestId('agent-runtime-auth-aws-sigv4-region-input').fill('us-east-1')
    releaseCard()

    // The preview shows only once the late card has been applied.
    await expect(page.getByTestId('agent-card-preview')).toBeVisible()
    await expect(page.getByTestId('agent-runtime-auth-aws-sigv4-region-input')).toHaveValue('us-east-1')
  })
})
