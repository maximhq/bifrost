import type { Page } from '@playwright/test'
import { expect, test } from '../../core/fixtures/base.fixture'
import { assertToast } from '../../core/utils/test-helpers'

// openRouterSheet opens a router's page and, from its actions menu, the sheet the router is edited in.
async function openRouterSheet(page: Page, id: string) {
  await page.goto(`/workspace/model-routers?router=${id}`)
  await page.getByTestId('model-router-actions-btn').click()
  await page.getByTestId('model-router-edit-button').click()
  const sheet = page.getByTestId('model-router-sheet')
  await expect(sheet).toBeVisible()
  return sheet
}

// setPhraseSuggestionsFlag answers the dashboard's flag list with the phrase
// suggestions flag set as asked, whatever the gateway's own value is. The
// suggestions dashboard ships behind it, off by default.
async function setPhraseSuggestionsFlag(page: Page, enabled: boolean) {
  await page.route('**/api/feature-flags', async (route) => {
    if (route.request().method() !== 'GET') return route.continue()
    const response = await route.fetch()
    const body = (await response.json()) as { flags: { id: string; enabled: boolean }[] }
    const others = body.flags.filter((flag) => flag.id !== 'phrase-suggestions')
    body.flags = [...others, { id: 'phrase-suggestions', enabled }]
    await route.fulfill({ response, json: body })
  })
}

// The routers, their status and defaults, the logs rankings and the providers
// are mocked, so these tests depend neither on an embedding provider nor on
// what the gateway holds.
test.describe('Routers', () => {
  const KEYWORDS = { simple_keywords: ['hello'], medium_keywords: ['summarize this thread'], complex_keywords: ['design a system'] }
  const EVERY_TIER = ['SIMPLE', 'MEDIUM', 'COMPLEX'].map((tier) => ({ tier, provider: 'openai', model: 'gpt-4o-mini', weight: 1 }))
  const ROUTERS = [
    {
      id: 'general',
      name: 'General',
      classifier: 'semantic',
      keywords: KEYWORDS,
      semantic: { provider: 'openai', embedding_model: 'text-embedding-3-small', timeout: '2000ms', min_similarity: 0.4, vector_store: 'embedded', fallback: 'none' },
      routing: { enabled: false, scope: 'global', priority: 0 },
    },
    {
      id: 'support',
      name: 'Support',
      description: 'Help desk traffic',
      classifier: 'decision',
      keywords: KEYWORDS,
      decision: { provider: 'openai', model: 'gpt-4o-mini', previous_message_count: 1, timeout: '3000ms', min_confidence: 0.7 },
      targets: EVERY_TIER,
      routing: { enabled: true, scope: 'team', scope_id: 'team-support', cel_expression: 'model == "support-assistant"', priority: 2 },
    },
    {
      id: 'billing',
      name: 'Billing',
      classifier: 'llm',
      keywords: KEYWORDS,
      llm: { provider: 'openai', model: 'gpt-4o-mini', timeout: '4000ms', message_history_count: 1 },
      routing: { enabled: false, scope: 'global', priority: 1 },
    },
    // What a routing rule became: a conditional router with weighted targets and one fallback chain.
    {
      id: 'eu-azure',
      name: 'EU to Azure',
      mode: 'conditional',
      migrated_from_routing_rules: true,
      keywords: KEYWORDS,
      targets: [
        { provider: 'openai', model: 'gpt-4o', key_id: 'openai-key', weight: 0.7, ttft_timeout_ms: 1500, fallbacks: ['openai/gpt-4o-mini'] },
        { provider: 'openai', model: 'gpt-4o-mini', weight: 0.3, ttft_timeout_ms: 1500, fallbacks: ['openai/gpt-4o-mini'] },
      ],
      routing: { enabled: true, chain: true, scope: 'global', priority: 4, cel_expression: 'headers["x-env"] == "prod"' },
    },
  ]
  type MockRouter = Record<string, unknown> & { id: string; routing: Record<string, unknown> }
  // What the gateway holds during one test: a create, a save or a delete
  // changes it, so the reads after it see the change as the gateway's would.
  let routers: MockRouter[] = []
  let createdBodies: Record<string, unknown>[] = []
  let targetBodies: Record<string, unknown>[] = []
  let routingBodies: Record<string, unknown>[] = []
  let updateBodies: Record<string, unknown>[] = []
  let deleted: string[] = []

  test.beforeEach(async ({ page }) => {
    routers = structuredClone(ROUTERS)
    createdBodies = []
    targetBodies = []
    routingBodies = []
    updateBodies = []
    deleted = []
    await page.route(
      (url) => url.pathname === '/api/routing/model-routers',
      async (route) => {
        if (route.request().method() === 'POST') {
          const body = route.request().postDataJSON() as Record<string, unknown>
          createdBodies.push(body)
          // As the gateway saves it: the routing sent, or the default after the other global routers.
          const routing = { enabled: body.mode === 'conditional', scope: 'global', priority: 5, ...(body.routing as object | undefined) }
          const created: MockRouter = { ...body, id: 'engineering', routing }
          routers.push(created)
          return route.fulfill({ json: created })
        }
        // Search, the status filter (enabled=true or false) and paging are applied on the gateway.
        const params = new URL(route.request().url()).searchParams
        const enabled = params.get('enabled')
        const search = (params.get('search') ?? '').toLowerCase()
        const offset = Number(params.get('offset') ?? 0)
        const limit = Number(params.get('limit') ?? 25)
        const matching = routers.filter(
          (router) =>
            (enabled === null || String(router.routing.enabled) === enabled) &&
            [router.id, router.name, router.description].some((field) => String(field ?? '').toLowerCase().includes(search)),
        )
        const listed = matching.slice(offset, offset + limit)
        return route.fulfill({ json: { routers: listed, count: listed.length, total_count: matching.length, limit, offset } })
      },
    )
    await page.route(
      (url) => url.pathname === '/api/routing/model-routers/defaults',
      (route) =>
        route.fulfill({
          json: {
            config: { classifier: 'semantic', keywords: KEYWORDS },
            // As the gateway returns it: shipped guidance for every tier.
            decision_defaults: {
              criteria: {
                SIMPLE: { definition: 'Short, direct answers.', signals: ['a lookup'], examples: [] },
                MEDIUM: { definition: 'Routine work.', signals: ['a draft'], examples: [] },
                COMPLEX: { definition: 'Design and reasoning.', signals: ['trade-offs'], examples: [] },
              },
            },
            llm_default_prompt: 'Classify the request.',
          },
        }),
    )
    await page.route(
      (url) => /^\/api\/routing\/model-routers\/[^/]+\/status$/.test(url.pathname),
      (route) => route.fulfill({ json: { state: 'ready', loaded: 3, total: 3, cached_phrases: 3 } }),
    )
    await page.route(
      (url) => /^\/api\/routing\/model-routers\/[^/]+\/(targets|routing)$/.test(url.pathname),
      (route) => {
        const body = route.request().postDataJSON() as Record<string, unknown>
        const [, , , , id, endpoint] = new URL(route.request().url()).pathname.split('/')
        const router = routers.find((candidate) => candidate.id === id)
        if (!router) return route.fulfill({ status: 404, json: { error: { message: 'model router not found' } } })
        if (endpoint === 'targets') {
          targetBodies.push(body)
          router.targets = body.targets
          return route.fulfill({ json: router })
        }
        routingBodies.push(body)
        // The gateway changes only the fields a routing update sends.
        router.routing = { ...router.routing, ...body }
        return route.fulfill({ json: router })
      },
    )
    await page.route(
      (url) => /^\/api\/routing\/model-routers\/[^/]+$/.test(url.pathname) && !url.pathname.endsWith('/defaults'),
      async (route) => {
        const id = new URL(route.request().url()).pathname.split('/').pop() ?? ''
        const router = routers.find((candidate) => candidate.id === id)
        if (!router) return route.fulfill({ status: 404, json: { error: { message: 'model router not found' } } })
        if (route.request().method() === 'DELETE') {
          deleted.push(id)
          routers = routers.filter((candidate) => candidate.id !== id)
          return route.fulfill({ json: { message: 'Model router deleted successfully' } })
        }
        if (route.request().method() === 'PUT') {
          const body = route.request().postDataJSON() as Record<string, unknown>
          updateBodies.push(body)
          // The gateway keeps a name or description the body leaves out.
          Object.assign(router, body)
        }
        return route.fulfill({ json: router })
      },
    )
    // By router for the figures, and by tier, filtered to one router, for the split.
    await page.route(
      (url) => url.pathname === '/api/logs/rankings/by-dimension',
      (route) => {
        const url = new URL(route.request().url())
        if (url.searchParams.get('dimension') === 'complexity_tier') {
          const tiers = url.searchParams.get('model_router_ids') === 'support'
            ? [{ id: 'SIMPLE', total_requests: 30000 }, { id: 'MEDIUM', total_requests: 9000 }, { id: 'COMPLEX', total_requests: 2960 }]
            : []
          return route.fulfill({ json: { rankings: tiers.map((tier) => ({ ...tier, total_tokens: 0, total_cost: 0 })), dimension: 'complexity_tier' } })
        }
        return route.fulfill({
          json: {
            rankings: [
              {
                id: 'support',
                name: 'Support',
                total_requests: 41960,
                total_tokens: 0,
                total_cost: 12.5,
                trend: { has_previous_period: true, requests_trend: 4, tokens_trend: null, cost_trend: 18 },
              },
              { id: 'eu-azure', name: 'EU on Azure', total_requests: 100, total_tokens: 0, total_cost: 0.4 },
            ],
            dimension: 'model_router',
          },
        })
      },
    )
    // By provider and model, filtered to one router, for a conditional router's split.
    await page.route(
      (url) => url.pathname === '/api/logs/rankings',
      (route) => {
        const forRouter = new URL(route.request().url()).searchParams.get('model_router_ids')
        const rankings = forRouter === 'eu-azure'
          ? [
              { provider: 'openai', model: 'gpt-4o-mini', total_requests: 30 },
              { provider: 'openai', model: 'gpt-4o', total_requests: 70 },
            ]
          : []
        return route.fulfill({ json: { rankings } })
      },
    )
    await page.route(
      (url) => url.pathname === '/api/governance/teams/team-support',
      (route) => route.fulfill({ json: { team: { id: 'team-support', name: 'Help desk' } } }),
    )
    await page.route(
      (url) => url.pathname === '/api/providers',
      (route) => route.fulfill({ json: { providers: [{ name: 'openai', provider_status: 'active', keys: [] }] } }),
    )
    await page.route(
      (url) => url.pathname === '/api/keys',
      (route) => route.fulfill({ json: [{ key_id: 'openai-key', name: 'OpenAI', provider: 'openai', enabled: true }] }),
    )
  })

  test.afterEach(async ({ page }) => {
    await page.unrouteAll({ behavior: 'ignoreErrors' })
  })

  test('should list routers with their classifier, scope, priority and switch, leaving traffic to each router page', async ({ page }) => {
    await page.goto('/workspace/model-routers')
    const support = page.getByTestId('model-router-row-support')
    await expect(support).toContainText('Decision model')
    await expect(support).toContainText('Team')
    await expect(support).toContainText('2')
    await expect(support).not.toContainText('41,960')
    await expect(page.getByTestId('model-routers-filter-daterange')).toHaveCount(0)
    await expect(page.getByTestId('model-router-enabled-support-switch')).toBeChecked()

    const billing = page.getByTestId('model-router-row-billing')
    await expect(billing).toContainText('LLM classifier')
    await expect(page.getByTestId('model-router-enabled-billing-switch')).not.toBeChecked()
  })

  test('should page through the routers 25 at a time, read from the gateway a page at a time', async ({ page }) => {
    for (let i = routers.length; i < 30; i++) {
      routers.push({ ...structuredClone(routers[0]), id: `bulk-${String(i).padStart(2, '0')}`, name: `Bulk ${i}` })
    }
    await page.goto('/workspace/model-routers')
    await expect(page.getByTestId('model-routers-pagination')).toContainText('1-25 of 30')
    await expect(page.getByTestId('model-routers-pagination-prev-btn')).toBeDisabled()

    const secondPage = page.waitForRequest(
      (request) => new URL(request.url()).pathname === '/api/routing/model-routers' && new URL(request.url()).searchParams.get('offset') === '25',
    )
    await page.getByTestId('model-routers-pagination-next-btn').click()
    await secondPage
    await expect(page.getByTestId('model-routers-pagination')).toContainText('26-30 of 30')
    await expect(page.getByTestId(`model-router-row-${routers[29].id}-targets`)).toBeVisible()
    await expect(page.getByTestId(`model-router-row-${routers[0].id}-targets`)).toHaveCount(0)
    await expect(page.getByTestId('model-routers-pagination-next-btn')).toBeDisabled()

    await page.getByTestId('model-routers-pagination-prev-btn').click()
    await expect(page.getByTestId(`model-router-row-${routers[0].id}-targets`)).toBeVisible()
  })

  test('should turn a router on from the list, sending only the switch', async ({ page }) => {
    await page.goto('/workspace/model-routers')
    const billingSwitch = page.getByTestId('model-router-enabled-billing-switch')
    await billingSwitch.click()
    await expect.poll(() => routingBodies.length).toBe(1)
    expect(routingBodies[0]).toEqual({ enabled: true })
    // The list is read again after the save and keeps the router on.
    await expect(billingSwitch).toBeChecked()
    await page.reload()
    await expect(billingSwitch).toBeChecked()
  })

  test('should delete a router from its row menu, and edit one in its sheet over the list', async ({ page }) => {
    await page.goto('/workspace/model-routers')
    await page.getByTestId('model-router-actions-general-btn').click()
    await page.getByTestId('model-router-delete-general-btn').click()
    await page.getByRole('alertdialog').getByRole('button', { name: 'Delete' }).click()
    await assertToast(page, 'Router deleted', 'success')
    expect(deleted).toEqual(['general'])
    await expect(page.getByTestId('model-router-row-general')).toHaveCount(0)
    await expect(page.getByTestId('model-router-row-support')).toBeVisible()

    // Edit opens the router's sheet over the list, with its routing and where it sends requests.
    await page.getByTestId('model-router-actions-support-btn').click()
    await page.getByTestId('model-router-edit-support-btn').click()
    const sheet = page.getByTestId('model-router-sheet')
    await expect(sheet).toBeVisible()
    await expect(page).not.toHaveURL(/router=support/)
    await expect(sheet.getByTestId('model-router-routing-priority-input')).toHaveValue('2')
    await expect(sheet.getByTestId('model-router-targets')).toBeVisible()
  })

  test('should open a router on its overview, with what it still needs and its traffic', async ({ page }) => {
    await page.goto('/workspace/model-routers')
    await page.getByTestId('model-router-row-billing').click()
    await expect(page).toHaveURL(/router=billing/)
    await expect(page.getByTestId('model-router-tab-overview')).toHaveAttribute('data-state', 'active')

    await expect(page.getByTestId('model-router-setup-classifier')).toHaveAttribute('data-done', 'true')
    await expect(page.getByTestId('model-router-setup-models')).toHaveAttribute('data-done', 'false')
    await expect(page.getByTestId('model-router-fact-models')).toContainText('0 models · 0 of 3 tiers')
    await expect(page.getByTestId('model-router-fact-routing')).toContainText('Priority 1')
    await expect(page.getByTestId('model-router-metric-requests')).toContainText('No requests yet')
    await expect(page.getByTestId('model-router-status')).toContainText('This router is disabled')
    await page.getByTestId('model-router-actions-btn').click()
    await expect(page.getByTestId('model-router-view-logs-btn')).toHaveAttribute('href', /model_router_ids=.*billing/)
    await page.keyboard.press('Escape')

    await page.getByTestId('model-router-setup-models-action').click()
    await expect(page.getByTestId('model-router-sheet').getByTestId('model-router-targets')).toBeVisible()
  })

  test('should show a busy router its requests split by tier as shares and their cost against the week before', async ({ page }) => {
    await page.goto('/workspace/model-routers?router=support')
    await expect(page.getByTestId('model-router-setup')).toHaveCount(0)
    // The period is the picker's alone; the figures do not repeat it.
    await expect(page.getByTestId('model-router-metric-requests')).not.toContainText('Last 7 days')
    await expect(page.getByTestId('model-router-metric-tiers')).toHaveText('Simple 72% · Medium 21% · Complex 7%')
    await expect(page.getByTestId('model-router-metric-cost-trend')).toContainText('18.0% vs previous period')
    await page.getByTestId('model-router-metric-cost-info').hover()
    await expect(page.getByRole('tooltip')).toContainText('Total cost of the requests this router took in this period')
    // The model each tier gets, its fallbacks and cutoff, and the condition it takes requests on, with its team by name.
    await expect(page.getByTestId('model-router-fact-classifier')).toContainText('Session-aware routing off')
    await expect(page.getByTestId('model-router-fact-models')).toContainText('Simple gpt-4o-mini · Medium gpt-4o-mini · Complex gpt-4o-mini')
    await expect(page.getByTestId('model-router-fact-fallbacks')).toContainText('0 of 3 tiers')
    await expect(page.getByTestId('model-router-fact-fallbacks')).toContainText('No first-token cutoff')
    await expect(page.getByTestId('model-router-fact-condition')).toHaveText('model == "support-assistant"')
    await expect(page.getByTestId('model-router-fact-routing')).toContainText('Team: Help desk · Priority 2')
    await expect(page.getByTestId('model-router-status')).toContainText('Taking requests')
    // The figures are not links; the actions menu is the way into the logs.
    await expect(page.getByTestId('model-router-metric-cost')).not.toHaveAttribute('role', 'button')
    await page.getByTestId('model-router-actions-btn').click()
    await page.getByTestId('model-router-view-logs-btn').click()
    await expect(page).toHaveURL(/\/workspace\/logs.*model_router_ids/)
  })

  test('should not mark routers as beta on the list, a router page or the wizard', async ({ page }) => {
    await page.goto('/workspace/model-routers')
    await expect(page.getByTestId('model-router-row-support')).toBeVisible()
    await expect(page.getByLabel(/is in beta/)).toHaveCount(0)
    await page.goto('/workspace/model-routers?router=support')
    await expect(page.getByTestId('model-router-detail')).toBeVisible()
    await expect(page.getByLabel(/is in beta/)).toHaveCount(0)
    await page.goto('/workspace/model-routers')
    await page.getByTestId('model-router-create-button').click()
    await expect(page.getByTestId('model-router-name-input')).toBeVisible()
    await expect(page.getByLabel(/is in beta/)).toHaveCount(0)
  })

  test('browser Back follows the router wizard steps and keeps the LLM draft', async ({ page }) => {
    await page.goto('/workspace/model-routers')
    await page.getByTestId('model-router-create-button').click()
    const name = page.getByTestId('model-router-name-input')
    const next = page.getByTestId('model-router-wizard-next')
    const llm = page.getByTestId('complexity-router-classifier-option-llm')
    const prompt = page.getByTestId('complexity-router-llm-prompt-input')
    await name.fill('Engineering assistant')
    await next.click()
    await page.getByTestId('model-router-mode-option-classifier').click()
    await llm.click()
    await next.click()
    await prompt.fill('Choose a tier for this request.')

    await page.goBack()
    await expect(llm).toHaveAttribute('aria-checked', 'true')
    await page.goBack()
    await expect(name).toHaveValue('Engineering assistant')

    await next.click()
    await next.click()
    await expect(prompt).toHaveValue('Choose a tier for this request.')
    await page.getByTestId('model-router-wizard-back').click()
    await expect(llm).toHaveAttribute('aria-checked', 'true')
    await page.goBack()
    await expect(name).toHaveValue('Engineering assistant')
    await page.goBack()
    await expect(page.getByTestId('model-router-create-button')).toBeVisible()
    expect(createdBodies).toHaveLength(0)
  })

  test('browser Back preserves conditional settings when opening the wizard directly', async ({ page }) => {
    await page.goto('/workspace/model-routers?action=create')
    const name = page.getByTestId('model-router-name-input')
    const next = page.getByTestId('model-router-wizard-next')
    await name.fill('Premium plan')
    await next.click()
    await next.click()
    const cutoff = page.getByTestId('conditional-router-ttft-input')
    await cutoff.fill('1200')
    await page.goBack()
    await expect(page.getByTestId('model-router-mode-option-conditional')).toHaveAttribute('aria-checked', 'true')
    await next.click()
    await expect(cutoff).toHaveValue('1200')
    await page.getByTestId('model-router-wizard-step-general').click()
    await expect(name).toHaveValue('Premium plan')
    await page.goBack()
    await expect(page.getByTestId('model-router-create-button')).toBeVisible()
  })

  test('action=create cancellation does not reopen the wizard on browser Back', async ({ page }) => {
    await page.goto('/workspace/model-routers?action=create')
    await expect(page).toHaveURL(/create=true/)
    await page.getByTestId('model-router-wizard-back').click()
    await expect(page.getByTestId('model-router-create-button')).toBeVisible()
    await page.goBack()
    await expect(page).toHaveURL(/\/workspace\/model-routers$/)
    await expect(page.getByTestId('model-router-create-button')).toBeVisible()
  })

  test('should create a router in the wizard and open it', async ({ page }) => {
    await page.goto('/workspace/model-routers')
    await page.getByTestId('model-router-create-button').click()
    await expect(page.getByTestId('model-router-wizard')).toBeVisible()

    // A name is required before the next step.
    await page.getByTestId('model-router-wizard-next').click()
    await expect(page.getByTestId('model-router-wizard-step-mode')).toBeDisabled()
    await page.getByTestId('model-router-name-input').fill('Engineering assistant')
    await page.getByTestId('model-router-description-input').fill('Coding agents and IDE traffic.')
    await page.getByTestId('model-router-wizard-next').click()

    // Picking a classifier router shows its classifiers on the same step.
    await expect(page.getByTestId('model-router-wizard-classifier-choice')).toHaveCount(0)
    await page.getByTestId('model-router-mode-option-classifier').click()
    await expect(page.getByTestId('complexity-router-classifier-option-llm')).toBeVisible()
    await page.getByTestId('complexity-router-classifier-option-semantic').click()
    await page.getByTestId('model-router-wizard-next').click()
    // The configuration step opens on the phrases; the embedding model is set
    // from its status card, and the router can be created before it is.
    await expect(page.getByTestId('model-router-starter-phrases-notice')).toBeVisible()
    await expect(page.getByTestId('complexity-router-embedding-sheet')).toHaveCount(0)

    await page.getByTestId('model-router-wizard-create').click()
    await expect.poll(() => createdBodies.length).toBe(1)
    expect(createdBodies[0]).toMatchObject({
      name: 'Engineering assistant',
      description: 'Coding agents and IDE traffic.',
      classifier: 'semantic',
      keywords: KEYWORDS,
    })
    expect(createdBodies[0]).not.toHaveProperty('suggestions')
    await expect(page).toHaveURL(/router=engineering/)
    // The new router opens on its overview, read back as the gateway saved it.
    await expect(page.getByTestId('model-router-detail')).toBeVisible()
    await expect(page.getByTestId('model-router-tab-overview')).toHaveAttribute('data-state', 'active')
    await expect(page.getByTestId('model-router-status')).toContainText('This router is disabled')
    await page.goBack()
    await expect(page.getByTestId('model-router-create-button')).toBeVisible()
  })

  test('should keep the classifier folded on the Classifier tab until asked', async ({ page }) => {
    await page.goto('/workspace/model-routers?router=general&tab=configuration')
    await expect(page.getByTestId('model-router-tab-configuration')).toContainText('Classifier')
    await expect(page.getByTestId('model-router-classifier-summary')).toContainText('text-embedding-3-small')
    await expect(page.getByTestId('complexity-router-classifier-option-semantic')).toHaveCount(0)
    await page.getByTestId('model-router-classifier-change-button').click()
    await expect(page.getByTestId('complexity-router-classifier-option-llm')).toBeVisible()
  })

  test('should save the model each tier gets from the router sheet', async ({ page }) => {
    await openRouterSheet(page, 'billing')
    await expect(page.getByTestId('model-router-tier-simple')).toContainText("Keeps the request's model")
    await expect(page.getByTestId('model-router-sheet-save-button')).toBeDisabled()

    await page.getByTestId('model-router-tier-simple-add-button').click()
    // With a provider it saves and the sheet closes; opened again, it reads the saved target back.
    await page.getByTestId('model-routing-target-simple-0-provider-select').click()
    await page.getByRole('option', { name: 'OpenAI' }).click()
    await page.getByTestId('model-router-sheet-save-button').click()
    await expect.poll(() => targetBodies.length).toBe(1)
    expect(targetBodies[0].targets).toEqual([expect.objectContaining({ tier: 'SIMPLE', provider: 'openai' })])
    // The save is done once the sheet closes; the routing and the details did not change, so they are not sent.
    await expect(page.getByTestId('model-router-sheet')).toHaveCount(0)
    expect(routingBodies).toHaveLength(0)
    expect(updateBodies).toHaveLength(0)
    await openRouterSheet(page, 'billing')
    await expect(page.getByTestId('model-router-tier-simple')).not.toContainText("Keeps the request's model")
  })

  test('should suggest key aliases as fallback models', async ({ page }) => {
    const listings: URLSearchParams[] = []
    await page.route(
      (url) => url.pathname === '/api/models',
      (route) => {
        const params = new URL(route.request().url()).searchParams
        listings.push(params)
        // As the gateway answers: an unfiltered listing has aliases only when asked for them.
        const names = params.get('include_aliases') === 'true' ? ['gpt-4o-mini', 'team-gpt'] : ['gpt-4o-mini']
        return route.fulfill({ json: { models: names.map((name) => ({ name, provider: 'openai' })), total: names.length } })
      },
    )
    await openRouterSheet(page, 'support')
    await page.getByTestId('model-router-tier-simple-add-fallback-button').click()
    const fallback = page.getByTestId('model-router-tier-simple-fallback-0')
    await fallback.getByTestId('model-router-tier-simple-fallback-0-provider-select').click()
    await page.getByRole('option', { name: 'OpenAI' }).click()
    const modelTrigger = fallback.getByTestId('model-router-tier-simple-fallback-0-model-select').getByRole('combobox')
    await modelTrigger.click()
    await page.getByRole('option', { name: 'team-gpt', exact: true }).click()
    await expect(modelTrigger).toContainText('team-gpt')
    expect(listings.at(-1)?.get('unfiltered')).toBe('true')

    await page.getByTestId('model-router-sheet-save-button').click()
    await expect.poll(() => targetBodies.length).toBe(1)
    const simple = (targetBodies[0].targets as { tier: string; fallbacks?: string[] }[]).find((target) => target.tier === 'SIMPLE')
    expect(simple?.fallbacks).toEqual(['openai/team-gpt'])
  })

  test('should set a tier\'s fallbacks on every model in it, and the router\'s one cutoff on every target', async ({ page }) => {
    await openRouterSheet(page, 'support')
    // A second model in the Simple tier, splitting it evenly with the first.
    await page.getByTestId('model-router-tier-simple-add-button').click()
    await page.getByTestId('model-routing-target-simple-1-provider-select').click()
    await page.getByRole('option', { name: 'OpenAI' }).click()
    await page.getByTestId('model-routing-target-simple-0-weight-input').fill('0.5')
    await page.getByTestId('model-routing-target-simple-1-weight-input').fill('0.5')
    // One fallback for the tier, shown once whatever the number of models.
    await expect(page.getByTestId('model-router-tier-simple-fallbacks')).toHaveCount(1)
    await page.getByTestId('model-router-tier-simple-add-fallback-button').click()
    await page.getByTestId('model-router-tier-simple-fallback-0-provider-select').click()
    await page.getByRole('option', { name: 'OpenAI' }).click()
    await page.getByTestId('model-router-ttft-input').fill('1200')
    await page.getByTestId('model-router-sheet-save-button').click()

    await expect.poll(() => targetBodies.length).toBe(1)
    const sent = targetBodies[0].targets as { tier: string; fallbacks?: string[]; ttft_timeout_ms?: number }[]
    // Every tier is sent: the two Simple models and the one Medium and one Complex model.
    expect(sent.map((t) => t.tier).sort()).toEqual(['COMPLEX', 'MEDIUM', 'SIMPLE', 'SIMPLE'])
    // Both Simple models carry the tier's list; the other tiers keep none.
    expect(sent.filter((t) => t.tier === 'SIMPLE').map((t) => t.fallbacks)).toEqual([['openai/'], ['openai/']])
    expect(sent.filter((t) => t.tier !== 'SIMPLE').map((t) => t.fallbacks ?? [])).toEqual([[], []])
    // The cutoff goes on every target of every tier.
    expect(sent.map((t) => t.ttft_timeout_ms)).toEqual([1200, 1200, 1200, 1200])
  })

  test('should save a router routing from its sheet', async ({ page }) => {
    await openRouterSheet(page, 'billing')
    await expect(page.getByTestId('model-router-sheet-save-button')).toBeDisabled()
    await page.getByTestId('model-router-routing-priority-input').fill('5')
    await page.getByTestId('model-router-sheet-save-button').click()
    await expect.poll(() => routingBodies.length).toBe(1)
    // Only the field that changed: the gateway keeps the scope, condition and switch.
    expect(routingBodies[0]).toEqual({ priority: 5 })
    // The save is done once the sheet closes; the tiers did not change, so they are not sent.
    await expect(page.getByTestId('model-router-sheet')).toHaveCount(0)
    expect(targetBodies).toHaveLength(0)
  })

  test('should send only the name when a router is renamed from its sheet', async ({ page }) => {
    const sheet = await openRouterSheet(page, 'support')
    // The sheet holds the router's details, its routing and its tier models.
    await expect(sheet.getByTestId('model-router-sheet-enabled-switch')).toBeVisible()
    await expect(sheet.getByTestId('model-router-routing-priority-input')).toBeVisible()
    await page.getByTestId('model-router-name-input').fill('Support desk')
    await page.getByTestId('model-router-sheet-save-button').click()
    await assertToast(page, 'Router saved', 'success')
    expect(updateBodies).toEqual([{ name: 'Support desk' }])
    expect(routingBodies).toHaveLength(0)
    expect(targetBodies).toHaveLength(0)
  })

  test('should send the routing rules and Complexity Router pages to Routers', async ({ page }) => {
    for (const path of ['/workspace/routing-rules', '/workspace/complexity-router', '/workspace/providers/routing-rules']) {
      await page.goto(path)
      await expect(page).toHaveURL(/\/workspace\/model-routers$/)
      await expect(page.getByTestId('model-routers-view')).toBeVisible()
    }
    await page.goto('/workspace/routing-rules/tree')
    await expect(page).toHaveURL(/\/workspace\/model-routers\/tree$/)
    await expect(page.getByTestId('routing-tree-rule-node-eu-azure')).toBeVisible()
  })

  test('should show which type each router is in the list', async ({ page }) => {
    await page.goto('/workspace/model-routers')
    await expect(page.getByTestId('model-router-row-eu-azure-type')).toContainText('Conditional')
    await expect(page.getByTestId('model-router-row-eu-azure-type')).toContainText('2 targets')
    await expect(page.getByTestId('model-router-row-support-type')).toContainText('Classifier')
  })

  test('should mark a router made from routing rules as migrated, in the list and on its page', async ({ page }) => {
    await page.goto('/workspace/model-routers')
    await expect(page.getByTestId('model-router-row-eu-azure-migrated')).toHaveText('Migrated')
    await expect(page.getByTestId('model-router-row-support-migrated')).toHaveCount(0)
    await page.getByTestId('model-router-row-eu-azure').click()
    await expect(page.getByTestId('model-router-migrated')).toHaveText('Migrated')
  })

  test('should show what each router takes and where it sends it, and filter the list by status', async ({ page }) => {
    await page.goto('/workspace/model-routers')
    // A conditional router shows its heaviest target, provider and model, and how many more it has.
    await expect(page.getByTestId('model-router-row-eu-azure-targets').getByText('OpenAI / gpt-4o', { exact: true })).toBeVisible()
    await expect(page.getByTestId('model-router-row-eu-azure-targets')).toContainText('+1 more target')
    // A classifier router shows one chip per tier, and hovering one lists the tier's models.
    await page.getByTestId('model-router-row-support-tier-medium').hover()
    await expect(page.getByRole('tooltip')).toContainText('OpenAI / gpt-4o-mini')
    // A classifier router with no model yet says so.
    await expect(page.getByTestId('model-router-row-general-targets')).toContainText('Not set up yet')
    // The condition a router takes requests on, or every request in its scope.
    await expect(page.getByTestId('model-router-row-support-condition')).toContainText('model == "support-assistant"')
    await expect(page.getByTestId('model-router-row-general-type')).toContainText('Every request in scope')

    await page.getByTestId('model-routers-status-filter').click()
    await page.getByRole('option', { name: 'Enabled' }).click()
    await expect(page).toHaveURL(/status=enabled/)
    await expect(page.getByTestId('model-router-row-support')).toBeVisible()
    await expect(page.getByTestId('model-router-row-general')).toHaveCount(0)
  })

  test('should edit a conditional router in its sheet from its row, and save its targets there', async ({ page }) => {
    await page.goto('/workspace/model-routers')
    await page.getByTestId('model-router-actions-eu-azure-btn').click()
    await page.getByTestId('model-router-edit-eu-azure-btn').click()
    const sheet = page.getByTestId('model-router-sheet')
    // The whole conditional form below the router's details, with one on/off
    // switch (the details') and no tier setting, which only a classifier router has.
    await expect(sheet.getByTestId('conditional-router-fields')).toBeVisible()
    await expect(sheet.getByTestId('model-router-sheet-enabled-switch')).toBeChecked()
    await expect(sheet.getByTestId('conditional-router-enabled-switch')).toHaveCount(0)
    await expect(sheet.getByTestId('model-router-routing-empty-target-select')).toHaveCount(0)
    await page.getByTestId('conditional-router-ttft-input').fill('1200')
    await page.getByTestId('model-router-sheet-save-button').click()
    await expect.poll(() => targetBodies.length).toBe(1)
    await expect(page.getByTestId('model-router-sheet')).toHaveCount(0)
    // Only the cutoff changed. Each target keeps its fallback chain.
    expect(routingBodies).toHaveLength(0)
    expect(targetBodies[0]).not.toHaveProperty('fallbacks')
    expect(targetBodies[0].targets).toEqual([
      expect.objectContaining({ provider: 'openai', model: 'gpt-4o', weight: 0.7, ttft_timeout_ms: 1200 }),
      expect.objectContaining({ provider: 'openai', model: 'gpt-4o-mini', weight: 0.3, ttft_timeout_ms: 1200 }),
    ])
  })

  test('should create a conditional router with its targets and fallbacks in one call', async ({ page }) => {
    await page.goto('/workspace/model-routers')
    await page.getByTestId('model-router-create-button').click()
    await page.getByTestId('model-router-name-input').fill('Premium plan')
    await page.getByTestId('model-router-wizard-next').click()
    // Conditional is the default type.
    await expect(page.getByTestId('model-router-mode-option-conditional')).toHaveAttribute('aria-checked', 'true')
    await page.getByTestId('model-router-wizard-next').click()

    await expect(page.getByTestId('conditional-router-fields')).toBeVisible()
    await page.getByTestId('cel-builder-mode-cel').click()
    await page.getByTestId('cel-builder-cel-textarea').fill('model == "premium"')
    await page.goBack()
    await expect(page.getByTestId('model-router-mode-option-conditional')).toBeVisible()
    await page.getByTestId('model-router-wizard-next').click()
    await expect(page.getByTestId('cel-builder-cel-textarea')).toHaveValue('model == "premium"')
    await page.getByTestId('conditional-router-chain-switch').click()
    await page.getByTestId('conditional-router-ttft-input').fill('1200')
    await page.getByTestId('conditional-router-fallback-add').click()
    await page.getByTestId('conditional-router-fallback-0-provider-select').click()
    await page.getByRole('option', { name: 'OpenAI' }).click()
    await page.getByTestId('model-router-wizard-create').click()

    await expect.poll(() => createdBodies.length).toBe(1)
    expect(createdBodies[0]).toMatchObject({
      name: 'Premium plan',
      mode: 'conditional',
      routing: { enabled: true, chain: true, scope: 'global', cel_expression: 'model == "premium"' },
      targets: [{ weight: 1, ttft_timeout_ms: 1200, fallbacks: ['openai/'] }],
    })
    expect(createdBodies[0].routing).not.toHaveProperty('priority')
    await expect(page).toHaveURL(/router=engineering/)
  })

  test('should give a conditional router its overview alone, and edit its routing in its sheet', async ({ page }) => {
    await page.goto('/workspace/model-routers?router=eu-azure')
    // A conditional router has no classifier, so its page is its overview, with no tab bar.
    await expect(page.getByTestId('model-router-tab-overview')).toHaveCount(0)
    await expect(page.getByTestId('model-router-tab-configuration')).toHaveCount(0)
    await expect(page.getByTestId('model-router-fact-targets')).toContainText('2 targets')
    await expect(page.getByTestId('model-router-fact-fallbacks')).toContainText('1 fallback')
    // Its requests by the provider and model they ran on, and its targets with their weights.
    await expect(page.getByTestId('model-router-metric-targets')).toHaveText('gpt-4o 70% · gpt-4o-mini 30%')
    await expect(page.getByTestId('model-router-fact-type')).toContainText('Picks a target by weight')
    await expect(page.getByTestId('model-router-fact-targets')).toContainText('OpenAI / gpt-4o 70% · OpenAI / gpt-4o-mini 30%')
    await expect(page.getByTestId('model-router-fact-fallbacks')).toContainText('Cutoff 1,500 ms')
    await expect(page.getByTestId('model-router-fact-condition')).toHaveText('headers["x-env"] == "prod"')
    await expect(page.getByTestId('model-router-fact-routing')).toContainText('Global · Priority 4 · Chained')
    // Its traffic has no week before, so the cost has no change to show and says so.
    await expect(page.getByTestId('model-router-metric-cost-no-trend')).toHaveText('No earlier cost to compare')
    await expect(page.getByTestId('model-router-metric-cost-trend')).toHaveCount(0)

    // Its facts open its sheet, where it is edited.
    await page.getByTestId('model-router-fact-targets').click()
    await expect(page.getByTestId('model-router-sheet')).toBeVisible()
    await expect(page.getByTestId('conditional-router-chain-switch')).toHaveAttribute('aria-checked', 'true')
    await expect(page.getByTestId('conditional-router-ttft-input')).toHaveValue('1500')
    await page.getByTestId('conditional-router-priority-input').fill('6')
    await page.getByTestId('conditional-router-ttft-input').fill('2000')
    await page.getByTestId('model-router-sheet-save-button').click()

    await expect.poll(() => targetBodies.length).toBe(1)
    await expect(page.getByTestId('model-router-sheet')).toHaveCount(0)
    // Only what changed is sent: the priority alone on the routing endpoint, so a condition or
    // scope saved elsewhere meanwhile is kept.
    expect(routingBodies).toEqual([{ priority: 6 }])
    // Each target keeps its fallback chain when the cutoff changes.
    expect(targetBodies[0]).toEqual({
      targets: [
        { provider: 'openai', model: 'gpt-4o', key_id: 'openai-key', weight: 0.7, ttft_timeout_ms: 2000, fallbacks: ['openai/gpt-4o-mini'] },
        { provider: 'openai', model: 'gpt-4o-mini', weight: 0.3, ttft_timeout_ms: 2000, fallbacks: ['openai/gpt-4o-mini'] },
      ],
    })
  })

  test('should send only the switch when a conditional router is turned off in its sheet', async ({ page }) => {
    const sheet = await openRouterSheet(page, 'eu-azure')
    await sheet.getByTestId('model-router-sheet-enabled-switch').click()
    await page.getByTestId('model-router-sheet-save-button').click()
    await expect.poll(() => routingBodies.length).toBe(1)
    expect(routingBodies[0]).toEqual({ enabled: false })
    // The save is done once the sheet closes; its routing and targets did not change, so they are not sent.
    await expect(page.getByTestId('model-router-sheet')).toHaveCount(0)
    expect(targetBodies).toHaveLength(0)
    expect(updateBodies).toHaveLength(0)
  })

  test('should turn off cutoffs that differ when one is typed and cleared in the sheet', async ({ page }) => {
    // Cutoffs set per target through the API: the field opens empty and marked mixed.
    const router = routers.find((candidate) => candidate.id === 'eu-azure') as MockRouter & { targets: Record<string, unknown>[] }
    router.targets[1].ttft_timeout_ms = 2000
    const sheet = await openRouterSheet(page, 'eu-azure')
    await expect(sheet.getByTestId('conditional-router-ttft-input')).toHaveValue('')
    await sheet.getByTestId('conditional-router-ttft-input').fill('1000')
    await sheet.getByTestId('conditional-router-ttft-input').fill('')
    await page.getByTestId('model-router-sheet-save-button').click()
    await expect.poll(() => targetBodies.length).toBe(1)
    expect(targetBodies[0].targets).toEqual([
      { provider: 'openai', model: 'gpt-4o', key_id: 'openai-key', weight: 0.7 },
      { provider: 'openai', model: 'gpt-4o-mini', weight: 0.3 },
    ])
  })

  test('should remove a saved conditional router\'s last target in its sheet', async ({ page }) => {
    const router = routers.find((candidate) => candidate.id === 'eu-azure') as MockRouter & { targets: Record<string, unknown>[] }
    router.targets = [{ provider: 'openai', model: 'gpt-4o', weight: 1 }]
    const sheet = await openRouterSheet(page, 'eu-azure')
    await sheet.getByTestId('conditional-router-target-0-remove-button').click()
    await expect(sheet.getByTestId('conditional-router-total-weight')).toHaveCount(0)
    await page.getByTestId('model-router-sheet-save-button').click()
    await expect.poll(() => targetBodies.length).toBe(1)
    // With no target the router passes its requests on to the next router.
    expect(targetBodies[0].targets).toEqual([])
  })

  test('should not send a saved condition again when a save is retried after its targets failed', async ({ page }) => {
    // A router with no condition, given one from the CEL editor: the empty condition is saved first.
    const router = routers.find((candidate) => candidate.id === 'eu-azure') as MockRouter
    router.routing = { ...router.routing, cel_expression: '' }
    let failed = false
    await page.route(
      (url) => url.pathname === '/api/routing/model-routers/eu-azure/targets',
      (route) => {
        if (failed) return route.fallback()
        failed = true
        return route.fulfill({ status: 500, json: { error: { message: 'targets store unavailable' } } })
      },
    )
    const sheet = await openRouterSheet(page, 'eu-azure')
    await sheet.getByTestId('cel-builder-mode-cel').click()
    await sheet.getByTestId('conditional-router-ttft-input').fill('2000')
    await page.getByTestId('model-router-sheet-save-button').click()
    await expect.poll(() => routingBodies.length).toBe(1)
    // The targets failed, so the sheet stays open for a retry.
    await expect(page.getByTestId('model-router-sheet-save-button')).toBeEnabled()
    await page.getByTestId('model-router-sheet-save-button').click()
    await expect.poll(() => targetBodies.length).toBe(1)
    await expect(page.getByTestId('model-router-sheet')).toHaveCount(0)
    // The retry sends only the targets: the condition was saved, so a change saved elsewhere since is kept.
    expect(routingBodies).toEqual([{ cel_expression: '' }])
  })

  test('should show a cutoff out of range when saved, in both sheets', async ({ page }) => {
    // Neither router has a cutoff, so an invalid one would send the same targets as an empty field.
    const conditional = routers.find((candidate) => candidate.id === 'eu-azure') as MockRouter & { targets: Record<string, unknown>[] }
    conditional.targets = conditional.targets.map(({ ttft_timeout_ms: _cutoff, ...target }) => target)
    let sheet = await openRouterSheet(page, 'eu-azure')
    await sheet.getByTestId('conditional-router-ttft-input').fill('300001')
    await page.getByTestId('model-router-sheet-save-button').click()
    await expect(sheet.getByTestId('conditional-router-ttft-error')).toBeVisible()

    sheet = await openRouterSheet(page, 'support')
    await sheet.getByTestId('model-router-ttft-input').fill('300001')
    await page.getByTestId('model-router-sheet-save-button').click()
    await expect(sheet.getByTestId('model-router-ttft-error')).toBeVisible()
    expect(targetBodies).toHaveLength(0)
  })

  test('should start a status filter on its first page, also when going back to it', async ({ page }) => {
    // 80 routers, 40 of them on, read a page at a time.
    await page.route(
      (url) => url.pathname === '/api/routing/model-routers',
      (route) => {
        const enabled = new URL(route.request().url()).searchParams.get('enabled')
        return route.fulfill({ json: { routers, count: routers.length, total_count: enabled ? 40 : 80 } })
      },
    )
    await page.goto('/workspace/model-routers')
    await page.getByTestId('model-routers-pagination-next-btn').click()
    await expect(page.getByTestId('model-routers-pagination-prev-btn')).toBeEnabled()
    await page.getByTestId('model-routers-status-filter').click()
    await page.getByRole('option', { name: 'Enabled' }).click()
    await expect(page.getByTestId('model-routers-pagination-prev-btn')).toBeDisabled()
    await page.getByTestId('model-routers-status-filter').click()
    await page.getByRole('option', { name: 'All statuses' }).click()
    await expect(page.getByTestId('model-routers-pagination-prev-btn')).toBeDisabled()
  })

  test('should draw the routers in the routing tree', async ({ page }) => {
    await page.goto('/workspace/model-routers')
    await page.getByTestId('model-routers-tree-button').click()
    await expect(page).toHaveURL(/\/workspace\/model-routers\/tree/)
    await expect(page.getByTestId('routing-tree-rule-node-eu-azure')).toBeVisible()
    await expect(page.getByTestId('routing-tree-rule-node-support')).toBeVisible()
  })
})

// A router's Suggestions tab: phrases for a semantic router, tier examples for a
// decision-model router. Everything it reads is mocked.
test.describe('Router suggestions', () => {
  test.describe('Phrase Suggestions', () => {
    // Everything the page reads about the router and its suggestions is mocked,
    // so these run against any dev server, with or without real suggestions.
    // Suggestions live on a router's page, so these open a router; its id is
    // the one the suggestion tables key the complexity config's rows by.
    const OPEN = [
      {
        id: 'sug-refund',
        router_id: 'default',
        router_version: 'bank-v2',
        stale: false,
        status: 'open',
        tier: 'SIMPLE',
        phrases: ['where is my refund'],
        category: 'weak',
        reason: 'refund status questions',
        request_count: 214,
        coverage: 0.8,
        nearest_phrase: 'summarize this support thread',
        nearest_tier: 'MEDIUM',
        nearest_similarity: 0.46,
        example_log_ids: ['log-1', 'log-gone'],
        // Where the group's requests route today.
        current_routing: { MEDIUM: 180, none: 34 },
        embedding_signature: 'ns',
        run_id: 'run-1',
        last_seen_at: '2026-11-04T03:00:00Z',
        created_at: '2026-11-04T03:00:00Z',
        updated_at: '2026-11-04T03:00:00Z',
      },
      {
        id: 'sug-migration',
        router_id: 'default',
        router_version: 'bank-v1',
        stale: true,
        status: 'open',
        tier: 'COMPLEX',
        phrases: ['plan a database migration'],
        category: 'uncovered',
        request_count: 12,
        coverage: 1,
        nearest_similarity: 0.21,
        example_log_ids: [],
        current_routing: { none: 12 },
        embedding_signature: 'ns',
        run_id: 'run-1',
        last_seen_at: '2026-11-04T03:00:00Z',
        created_at: '2026-11-04T03:00:00Z',
        updated_at: '2026-11-04T03:00:00Z',
      },
    ]
    const DISMISSED = [{ ...OPEN[1], id: 'sug-old', status: 'dismissed', phrases: ['translate this paragraph'] }]
    const LAST_RUN = {
      id: 'run-1',
      router_id: 'default',
      router_version: 'bank-v2',
      window_start: '2026-10-28T03:00:00Z',
      triggered_by: 'schedule',
      status: 'succeeded',
      requests_read: 900,
      requests_clustered: 900,
      requests_assigned: 0,
      requests_skipped: 0,
      requests_grouped: 640,
      clusters: 30,
      clusters_decided: 3,
      clusters_over_limit: 0,
      clusters_asked: 27,
      clusters_done: 27,
      clusters_failed: 0,
      clusters_covered: 20,
      clusters_incoherent: 5,
      clusters_unreadable: 0,
      created: 2,
      refreshed: 0,
      superseded: 0,
      cost: 0.01,
      started_at: '2026-11-04T03:00:00Z',
      finished_at: '2026-11-04T03:02:00Z',
    }
    const IMPACT = {
      window_seconds: 7 * 24 * 3600,
      requests: 640,
      total: 640,
      tiers: [
        { tier: 'SIMPLE', live: 100, draft: 280, model: { provider: 'openai', model: 'gpt-4.1-mini' } },
        { tier: 'MEDIUM', live: 300, draft: 154, model: { provider: 'openai', model: 'gpt-4.1' } },
        { tier: 'COMPLEX', live: 206, draft: 206 },
        { tier: 'none', live: 34, draft: 0 },
      ],
      changed_count: 214,
      changed: [{ log_id: 'log-1', from: 'MEDIUM', to: 'SIMPLE', phrase: 'where is my refund', similarity: 0.91, text: 'where is my refund for order 12' }],
      attention: [{ phrase: 'where is my refund', tier: 'SIMPLE', from_tier: 'MEDIUM', requests: 9, log_id: 'log-1', text: 'where is my refund for order 12' }],
      live_cost: 4.2,
      draft_cost: 1.05,
      savings: 3.15,
      priced: 200,
      unpriced: 14,
    }
    const CONFIG = {
      id: 'default',
      name: 'Complexity router',
      classifier: 'semantic',
      keywords: { simple_keywords: ['hello'], medium_keywords: ['summarize this support thread'], complex_keywords: ['design a system'] },
      semantic: { provider: 'openai', embedding_model: 'text-embedding-3-small', timeout: '2000ms', min_similarity: 0.4, vector_store: 'embedded', fallback: 'none' },
      // As the gateway returns it: the models a run uses are filled in.
      suggestions: {
        enabled: true,
        sample_rate: 0.1,
        lookback_days: 7,
        schedule: { every: '1d', start_at: '2026-11-12T03:00:00Z' },
        max_clustered_requests: 20000,
        min_cluster_requests: 6,
        provider: 'openai',
        model: 'gpt-4.1-mini',
        tier: { classifier: 'llm', provider: 'openai', model: 'gpt-4.1-mini' },
      },
      // The gateway always returns a router's routing; the router page reads it.
      routing: { enabled: false, scope: 'global', priority: 0 },
    }
    const TIER_PROMPT =
      'Pick the tier by the work asked.\n\nTier definitions:\n- "SIMPLE": short answers\n\n' +
      "Requests this router's administrator assigned to each tier; requests like these belong in that tier:\n" +
      'SIMPLE:\n- hello\nMEDIUM:\n- summarize this support thread\nCOMPLEX:\n- design a system'
    const TIER_CRITERIA = {
      SIMPLE: { definition: 'One short answer.', signals: ['a lookup'], examples: ['hello'] },
      MEDIUM: { definition: 'Routine multi-step work.', signals: ['a draft'], examples: ['summarize this support thread'] },
      COMPLEX: { definition: 'Design with trade-offs.', signals: ['trade-offs'], examples: ['design a system'] },
    }
    let saved: Record<string, unknown>[] = []
    let statusCalls: { id: string; status: string }[] = []
    let runStarts = 0
    let runWindows: (string | null)[] = []
    let listRouters: (string | null)[] = []

    test.beforeEach(async ({ page }) => {
      saved = []
      statusCalls = []
      runStarts = 0
      runWindows = []
      listRouters = []
      await setPhraseSuggestionsFlag(page, true)
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default',
        async (route) => {
          if (route.request().method() === 'PUT') {
            const body = route.request().postDataJSON()
            saved.push(body)
            // A config save leaves the routing as it was.
            return route.fulfill({ json: { ...body, id: 'default', routing: CONFIG.routing } })
          }
          return route.fulfill({ json: CONFIG })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/status',
        (route) =>
          route.fulfill({
            json: {
              state: 'ready',
              loaded: 3,
              total: 3,
              cached_phrases: 3,
              suggestion_default_instructions: 'Write short reference phrases.',
              suggestion_default_tier_instructions: 'Pick the tier by the work asked.',
              // Rendered by the gateway from this router: its own phrases are the examples.
              suggestion_default_tier_prompt: TIER_PROMPT,
              suggestion_default_tier_criteria: TIER_CRITERIA,
            },
          }),
      )
      // Answers the list under any router, so a call under another router
      // than the one on screen is recorded rather than going unseen.
      await page.route(
        (url) => /^\/api\/routing\/model-routers\/[^/]+\/suggestions$/.test(url.pathname),
        (route) => {
          const params = new URL(route.request().url()).searchParams
          const status = params.get('status')
          listRouters.push(new URL(route.request().url()).pathname.split('/')[4]) // the router the call is under
          return route.fulfill({
            json: {
              router_id: 'default',
              router_version: 'bank-v2',
              suggestions: status === 'dismissed' ? DISMISSED : OPEN,
              counts: { open: OPEN.length, dismissed: DISMISSED.length },
              enabled: true,
              last_run: LAST_RUN,
              next_run_at: '2026-11-05T03:00:00Z',
            },
          })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/sug-refund',
        (route) =>
          route.fulfill({
            json: {
              suggestion: OPEN[0],
              examples: [{ log_id: 'log-1', text: 'where is my refund for order 12' }, { log_id: 'log-gone' }],
            },
          }),
      )
      await page.route(
        (url) => /^\/api\/routing\/model-routers\/default\/suggestions\/[^/]+\/status$/.test(url.pathname),
        (route) => {
          const id = new URL(route.request().url()).pathname.split('/')[6]
          const { status } = route.request().postDataJSON()
          statusCalls.push({ id, status })
          return route.fulfill({ json: { ...OPEN[0], id, status } })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/runs',
        (route) => {
          if (route.request().method() !== 'POST') return route.fulfill({ json: { runs: [LAST_RUN] } })
          runStarts++
          runWindows.push(new URL(route.request().url()).searchParams.get('window'))
          return route.fulfill({ status: 202, json: { run_id: '6f1d2c3a-8b4e-4f5a-9c7d-1e2f3a4b5c6d' } })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/runs/estimate',
        (route) => {
          const window = new URL(route.request().url()).searchParams.get('window')
          const requests = window === '24h' ? 1200 : 8400
          return route.fulfill({ json: { requests, clustered: requests, assigned: 0, skipped: 0, max_model_calls: 400 } })
        },
      )
    })

    test.afterEach(async ({ page }) => {
      await page.unrouteAll({ behavior: 'ignoreErrors' })
    })

    test('should hide the Suggestions tab while its feature flag is off', async ({ page }) => {
      // Registered after beforeEach, so it answers first.
      await setPhraseSuggestionsFlag(page, false)
      // The tab is also hidden while the flags are still loading, so the
      // absence below only means something once the off flag has arrived.
      const flags = page.waitForResponse((response) => new URL(response.url()).pathname === '/api/feature-flags')
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await flags
      // The router has loaded, so the tabs it would show are rendered.
      await expect(page.getByTestId('model-router-tab-overview')).toBeVisible({ timeout: 10000 })
      await expect(page.getByTestId('model-router-tab-overview')).toHaveAttribute('data-state', 'active')
      await expect(page.getByTestId('complexity-router-tab-suggestions')).toHaveCount(0)
    })

    test('should list pending suggestions with their reasons and examples', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default')
      await expect(page.getByTestId('complexity-router-tab-suggestions-count')).toHaveText('2', { timeout: 10000 })
      await page.getByTestId('complexity-router-tab-suggestions').click()

      const row = page.getByTestId('complexity-suggestion-row-sug-refund')
      await expect(row).toContainText('where is my refund')
      await expect(row).toContainText('Weak match')
      await expect(page.getByTestId('complexity-suggestion-count-sug-refund')).toHaveText('214')
      // Why it is here: where its requests route today.
      await expect(page.getByTestId('complexity-suggestion-split-sug-refund')).toHaveText('180 Medium · 34 no match')
      await expect(page.getByTestId('complexity-suggestion-proposal-sug-refund')).toContainText('Simple')
      await expect(page.getByTestId('complexity-suggestion-accept-sug-refund')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestions-next-run')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestions-last-run')).toContainText('900 analyzed · 2 groups')
      await expect(page.getByTestId('complexity-suggestion-stale-sug-migration')).toContainText('Phrases changed since')
      await expect(page.getByTestId('complexity-suggestion-stale-sug-refund')).toHaveCount(0)
      expect(listRouters.length).toBeGreaterThan(0)
      expect(listRouters.every((id) => id === 'default')).toBe(true)

      await page.getByTestId('complexity-suggestion-expand-sug-refund').click()
      const details = page.getByTestId('complexity-suggestion-details-sug-refund')
      await expect(details).toContainText('summarize this support thread')
      const examples = page.getByTestId('complexity-suggestion-examples-sug-refund')
      await expect(examples).toContainText('where is my refund for order 12')
      await expect(examples).toContainText('1 example is not shown')
      await expect(details).toContainText('Where the proposal comes from')
      await expect(details).toContainText('refund status questions')

      await page.getByTestId('complexity-suggestions-list-dismissed').click()
      await expect(page.getByTestId('complexity-suggestion-row-sug-old')).toContainText('translate this paragraph')
      await expect(page.getByTestId('complexity-suggestion-restore-sug-old')).toBeVisible()
    })

    test('should not offer actions on the last list while the selected one loads', async ({ page }) => {
      // The dismissed list is held until released, so the switch can be seen
      // before it arrives.
      let release: () => void = () => {}
      const held = new Promise<void>((resolve) => {
        release = resolve
      })
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions' && url.searchParams.get('status') === 'dismissed',
        async (route) => {
          await held
          await route.fulfill({
            json: {
              router_id: 'default',
              router_version: 'bank-v2',
              suggestions: DISMISSED,
              counts: { open: OPEN.length, dismissed: DISMISSED.length },
              enabled: true,
              last_run: LAST_RUN,
            },
          })
        },
      )
      await page.goto('/workspace/model-routers?router=default')
      await page.getByTestId('complexity-router-tab-suggestions').click()
      await expect(page.getByTestId('complexity-suggestion-row-sug-refund')).toBeVisible()

      await page.getByTestId('complexity-suggestions-list-dismissed').click()
      // The pending rows are not shown as dismissed ones, with a Restore that would fail.
      await expect(page.getByTestId('complexity-suggestion-restore-sug-refund')).toHaveCount(0)
      await expect(page.getByTestId('complexity-suggestion-row-sug-refund')).toHaveCount(0)
      await expect(page.getByTestId('complexity-suggestions-list-loading')).toBeVisible()

      release()
      await expect(page.getByTestId('complexity-suggestion-restore-sug-old')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestions-list-loading')).toHaveCount(0)
    })

    test('should load more suggestions than one page holds', async ({ page }) => {
      // More pending groups than a page holds; this route, added last, answers
      // before the shared one and serves the requested page.
      const MANY = Array.from({ length: 120 }, (_, i) => ({ ...OPEN[0], id: `sug-many-${i}`, request_count: 500 - i, phrases: [`question ${i}`] }))
      const offsets: number[] = []
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions',
        (route) => {
          const params = new URL(route.request().url()).searchParams
          const limit = Number(params.get('limit') ?? 100)
          const offset = Number(params.get('offset') ?? 0)
          const rows = params.get('status') === 'dismissed' ? [] : MANY
          if (limit > 1) offsets.push(offset)
          return route.fulfill({
            json: {
              router_id: 'default',
              router_version: 'bank-v2',
              suggestions: rows.slice(offset, offset + limit),
              total: rows.length,
              limit,
              offset,
              counts: { open: MANY.length },
              enabled: true,
              last_run: LAST_RUN,
              next_run_at: '2026-11-05T03:00:00Z',
            },
          })
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')

      await expect(page.getByTestId('complexity-suggestion-row-sug-many-99')).toBeVisible({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestion-row-sug-many-100')).toHaveCount(0)
      await expect(page.getByTestId('complexity-suggestions-shown')).toHaveText('Showing 100 of 120')

      await page.getByTestId('complexity-suggestions-load-more').click()
      await expect(page.getByTestId('complexity-suggestion-row-sug-many-119')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestion-row-sug-many-0')).toBeVisible()
      // Everything is loaded: no button, no "showing" line.
      await expect(page.getByTestId('complexity-suggestions-list-footer')).toHaveCount(0)
      expect(offsets).toContain(100)
    })

    test('should stage a suggestion, edit it, and accept it when the config is saved', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-refund').click()

      // Accepted into the draft: the row stays, marked added, its tier counts
      // it, and the draft bar shows.
      await expect(page.getByTestId('complexity-suggestion-added-sug-refund')).toHaveText('Added · Simple')
      await expect(page.getByTestId('complexity-suggestions-zone-new-simple')).toHaveText('+1 new')
      await expect(page.getByTestId('complexity-suggestions-draft-message')).toHaveText('1 group added from Suggestions. Not live yet.')
      const stagedInput = page.getByTestId('complexity-suggestion-phrase-input-sug-refund')
      await expect(stagedInput).toHaveValue('where is my refund')

      await stagedInput.fill('where is my refund for an order')
      await stagedInput.press('Enter')
      // Staged phrases are part of the configuration draft, saved from its tab.
      await page.getByTestId('model-router-tab-configuration').click()
      await expect(page.getByTestId('complexity-router-footer-note')).toContainText('1 suggested phrase staged')
      await page.getByTestId('complexity-router-save-changes-button').click()

      await expect.poll(() => saved.length).toBe(1)
      const keywords = saved[0].keywords as Record<string, string[]>
      expect(keywords.simple_keywords).toEqual(['hello', 'where is my refund for an order'])
      // The suggestions block rides along unchanged, in the schedule shape the gateway accepts.
      expect(saved[0].suggestions).toMatchObject({ enabled: true, lookback_days: 7, schedule: { every: '1d', start_at: '2026-11-12T03:00:00Z' } })
      expect((saved[0].suggestions as { schedule: Record<string, unknown> }).schedule).not.toHaveProperty('at')
      await expect.poll(() => statusCalls).toEqual([{ id: 'sug-refund', status: 'accepted' }])
    })

    test('should take a staged suggestion back without saving it', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-set-tier-sug-migration').click()
      await page.getByTestId('complexity-suggestion-set-tier-sug-migration-medium').click()
      await expect(page.getByTestId('complexity-suggestions-zone-new-medium')).toHaveText('+1 new')
      await expect(page.getByTestId('complexity-suggestion-added-sug-migration')).toHaveText('Added · Medium')

      await page.getByTestId('complexity-suggestion-undo-sug-migration').click()
      await expect(page.getByTestId('complexity-suggestion-added-sug-migration')).toHaveCount(0)
      await expect(page.getByTestId('complexity-suggestion-accept-sug-migration')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestions-draft-bar')).toHaveCount(0)
      await page.getByTestId('model-router-tab-configuration').click()
      await expect(page.getByTestId('complexity-router-save-changes-button')).toBeDisabled()
    })

    test('should add a selection to a tier, and a dragged row to the tier it is dropped on', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      const header = page.getByTestId('complexity-suggestions-list-header')
      await expect(header).toContainText('2 groups')
      await expect(page.getByTestId('complexity-suggestions-bulk-accept')).toHaveText('Accept all proposed (2)')

      await page.getByTestId('complexity-suggestion-select-sug-refund').click()
      await expect(header).toContainText('1 selected')
      await expect(page.getByTestId('complexity-suggestions-bulk-dismiss')).toHaveText('Dismiss 1')
      await expect(page.getByTestId('complexity-suggestions-bulk-accept')).toHaveText('Accept proposed tier (1)')
      await page.getByTestId('complexity-suggestions-bulk-tier-complex').click()
      await expect(page.getByTestId('complexity-suggestion-added-sug-refund')).toHaveText('Added · Complex')
      await expect(page.getByTestId('complexity-suggestions-zone-new-complex')).toHaveText('+1 new')

      await page.getByTestId('complexity-suggestion-row-sug-migration').dragTo(page.getByTestId('complexity-suggestions-zone-simple'))
      await expect(page.getByTestId('complexity-suggestion-added-sug-migration')).toHaveText('Added · Simple')
      await expect(page.getByTestId('complexity-suggestions-draft-message')).toHaveText('2 groups added from Suggestions. Not live yet.')
      await page.getByTestId('model-router-tab-configuration').click()
      await expect(page.getByTestId('complexity-router-footer-note')).toContainText('2 suggested phrases staged')
    })

    test('should dismiss a suggestion and start a run', async ({ page }) => {
      // Registered after beforeEach, so it answers first: the lists follow
      // the dismissals recorded.
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions',
        (route) => {
          const dismissed = new Set(statusCalls.filter((call) => call.status === 'dismissed').map((call) => call.id))
          const open = OPEN.filter((row) => !dismissed.has(row.id))
          const gone = OPEN.filter((row) => dismissed.has(row.id)).map((row) => ({ ...row, status: 'dismissed' }))
          const showDismissed = new URL(route.request().url()).searchParams.get('status') === 'dismissed'
          return route.fulfill({
            json: {
              router_id: 'default',
              router_version: 'bank-v2',
              suggestions: showDismissed ? [...gone, ...DISMISSED] : open,
              counts: { open: open.length, dismissed: DISMISSED.length + gone.length },
              enabled: true,
              last_run: LAST_RUN,
              next_run_at: '2026-11-05T03:00:00Z',
            },
          })
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await expect(page.getByTestId('complexity-suggestion-row-sug-migration')).toBeVisible({ timeout: 10000 })
      await page.getByTestId('complexity-suggestion-dismiss-sug-migration').click()
      await expect.poll(() => statusCalls).toEqual([{ id: 'sug-migration', status: 'dismissed' }])
      // It leaves Pending, and is listed under Dismissed, where it can be restored.
      await expect(page.getByTestId('complexity-suggestion-row-sug-migration')).toHaveCount(0)
      await page.getByTestId('complexity-suggestions-list-dismissed').click()
      await expect(page.getByTestId('complexity-suggestion-row-sug-migration')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestion-restore-sug-migration')).toBeVisible()
      await page.getByTestId('complexity-suggestions-list-open').click()
      await expect(page.getByTestId('complexity-suggestion-row-sug-migration')).toHaveCount(0)

      await page.getByTestId('complexity-suggestions-run-now-button').click()
      const dialog = page.getByTestId('complexity-suggestions-run-dialog')
      await expect(dialog).toBeVisible()
      // One line of copy; the estimate only gates Start and shows nothing when
      // there is something to run on.
      await expect(dialog).toContainText('Runs in the background inside your gateway, outside the request path.')
      await expect(dialog).not.toContainText('requests in the window')
      await expect(page.getByTestId('complexity-suggestions-run-estimate')).toHaveCount(0)
      const startButton = page.getByTestId('complexity-suggestions-run-start-button')
      await expect(startButton).toBeEnabled()
      // The 7-day lookback offers 24 hours and 7 days, and starts on 7 days.
      await page.getByTestId('complexity-suggestions-run-window-select').click()
      await expect(page.getByTestId('complexity-suggestions-run-window-14d')).toHaveCount(0)
      await page.getByTestId('complexity-suggestions-run-window-24h').click()
      await expect(startButton).toBeEnabled()
      await startButton.click()
      await expect.poll(() => runStarts).toBe(1)
      expect(runWindows).toEqual(['24h'])
      await expect(dialog).toBeHidden()
    })

    test('should show a started run\'s suggestions without a reload', async ({ page }) => {
      const STARTED = '6f1d2c3a-8b4e-4f5a-9c7d-1e2f3a4b5c6d'
      const FRESH = { ...OPEN[0], id: 'sug-fresh', phrases: ['reset my password'], request_count: 9 }
      let listedAfterStart = 0
      // Held until the progress is checked, so polling cannot end the run first.
      let runRecorded = false
      // The gateway queues a run before the run records itself, so the lists
      // refetched right after the start (the tab's and the tab count's) still
      // show the previous run.
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions',
        (route) => {
          if (runStarts === 0) return route.fallback()
          listedAfterStart++
          const fresh = runRecorded && listedAfterStart > 2
          return route.fulfill({
            json: {
              router_id: 'default',
              suggestions: fresh ? [...OPEN, FRESH] : OPEN,
              counts: { open: OPEN.length + (fresh ? 1 : 0), dismissed: DISMISSED.length },
              enabled: true,
              last_run: fresh ? { ...LAST_RUN, id: STARTED, triggered_by: 'manual' } : LAST_RUN,
              next_run_at: '2026-11-05T03:00:00Z',
            },
          })
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestions-run-now-button').click()
      await expect(page.getByTestId('complexity-suggestions-run-start-button')).toBeEnabled()
      await page.getByTestId('complexity-suggestions-run-start-button').click()
      await expect.poll(() => runStarts).toBe(1)
      // Until the run records itself and ends, the card shows it in progress.
      await expect(page.getByTestId('complexity-suggestions-run-progress')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestions-run-now-button')).toHaveCount(0)
      runRecorded = true

      await expect(page.getByTestId('complexity-suggestion-row-sug-fresh')).toBeVisible({ timeout: 15000 })
      await expect(page.getByTestId('complexity-router-tab-suggestions-count')).toHaveText('3')
      await expect(page.getByTestId('complexity-suggestions-run-now-button')).toBeEnabled()
    })

    test('should mark a suggestion that adds two phrases', async ({ page }) => {
      const PAIR = { ...OPEN[0], id: 'sug-pair', phrases: ['translate this to formal german', 'formal german translation please'] }
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions',
        (route) =>
          route.fulfill({
            json: { suggestions: [PAIR], counts: { open: 1, dismissed: 0 }, enabled: true, last_run: LAST_RUN },
          }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      const row = page.getByTestId('complexity-suggestion-row-sug-pair')
      await expect(row).toContainText('translate this to formal german')
      await expect(row).toContainText('formal german translation please')

      // Accepting it stages both phrases: the row is marked added, its tier
      // counts the group, and saving adds both phrases to that tier.
      await page.getByTestId('complexity-suggestion-accept-sug-pair').click()
      await expect(page.getByTestId('complexity-suggestion-added-sug-pair')).toHaveText('Added · Simple')
      await expect(page.getByTestId('complexity-suggestions-zone-new-simple')).toHaveText('+1 new')
      await page.getByTestId('model-router-tab-configuration').click()
      await page.getByTestId('complexity-router-save-changes-button').click()
      await expect.poll(() => saved.length).toBe(1)
      expect((saved[0].keywords as Record<string, string[]>).simple_keywords).toEqual([
        'hello',
        'translate this to formal german',
        'formal german translation please',
      ])
    })

    test('should decide suggestion tiers with a decision model, sending only the tiers edited', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestions-settings-button').click()
      const sheet = page.getByTestId('complexity-suggestions-settings-sheet')
      await expect(sheet).toBeVisible()
      // No fallback model to explain away: both steps name their model.
      await expect(sheet).not.toContainText('LLM fallback model')
      await expect(page.getByTestId('complexity-suggestions-phrase-section')).toBeVisible()

      await page.getByTestId('complexity-suggestions-tier-classifier-select').click()
      await page.getByTestId('complexity-suggestions-tier-classifier-option-decision').click()
      await expect(page.getByTestId('complexity-suggestions-tier-provider-select')).toBeVisible()
      // The question shows the shipped text until it is edited.
      const question = page.getByTestId('complexity-suggestions-tier-instructions-input')
      await expect(question).toHaveValue('Pick the tier by the work asked.')
      // The editor is named by its heading.
      await expect(question).toHaveRole('textbox')
      await expect(question).toHaveAccessibleName('Question')
      await expect(page.getByTestId('complexity-suggestions-tier-instructions-state')).toHaveText('Default')
      await question.fill('Judge the work each request asks for.')
      await expect(page.getByTestId('complexity-suggestions-tier-instructions-state')).toHaveText('Edited')

      // Each tier's choice shows the router's own phrases as its examples.
      const complex = page.getByTestId('complexity-suggestions-tier-criteria-tier-complex')
      await expect(complex).toContainText('Design with trade-offs.')
      await expect(complex).toContainText('design a system')
      await page.getByTestId('complexity-suggestions-tier-criteria-complex-definition-edit-button').click()
      await page.getByTestId('complexity-suggestions-tier-criteria-complex-definition-input').fill('Multi-step design work.')
      await page.getByTestId('complexity-suggestions-settings-save-button').click()

      await expect.poll(() => saved.length).toBe(1)
      expect(saved[0].suggestions).toMatchObject({
        provider: 'openai',
        model: 'gpt-4.1-mini',
        // The router has no decision model of its own, so the shipped one.
        tier: {
          classifier: 'decision',
          provider: 'typesafe',
          model: 'jev-latest',
          instructions: 'Judge the work each request asks for.',
          // Only the edited tier is frozen; the others stay generated.
          criteria: { COMPLEX: { definition: 'Multi-step design work.', signals: ['trade-offs'], examples: ['design a system'] } },
        },
      })
      const tier = (saved[0].suggestions as { tier: { criteria: Record<string, unknown> } }).tier
      expect(Object.keys(tier.criteria)).toEqual(['COMPLEX'])
    })

    test('should show and edit the whole llm tier prompt, examples included', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestions-settings-button').click()
      const prompt = page.getByTestId('complexity-suggestions-tier-prompt-input')
      // The editor is named by its heading.
      await expect(prompt).toHaveRole('textbox')
      await expect(prompt).toHaveAccessibleName('Tier selection prompt')
      // Unedited, the editor holds the generated prompt, examples and all.
      await expect(prompt).toHaveValue(TIER_PROMPT)
      await expect(page.getByTestId('complexity-suggestions-tier-prompt-state')).toHaveText('Default')
      await expect(page.getByTestId('complexity-suggestions-tier-prompt-reset-button')).toHaveCount(0)

      const edited = TIER_PROMPT.replace('MEDIUM:\n- summarize this support thread', 'MEDIUM:\n- summarize this support thread\n- draft a refund reply')
      await prompt.fill(edited)
      await expect(page.getByTestId('complexity-suggestions-tier-prompt-state')).toHaveText('Edited')
      // Back to generated: the editor shows the generated prompt again.
      await page.getByTestId('complexity-suggestions-tier-prompt-reset-button').click()
      await expect(prompt).toHaveValue(TIER_PROMPT)
      await expect(page.getByTestId('complexity-suggestions-tier-prompt-state')).toHaveText('Default')

      await prompt.fill(edited)
      await page.getByTestId('complexity-suggestions-settings-save-button').click()
      await expect.poll(() => saved.length).toBe(1)
      expect(saved[0].suggestions).toMatchObject({ tier: { classifier: 'llm', prompt: edited } })
    })

    test('should not save suggestions turned on without a model to write phrases', async ({ page }) => {
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default',
        (route) => {
          if (route.request().method() === 'PUT') return route.fallback()
          const { provider: _p, model: _m, tier: _t, ...rest } = CONFIG.suggestions
          return route.fulfill({ json: { ...CONFIG, suggestions: { ...rest, enabled: false } } })
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestions-settings-button').click()
      await page.getByTestId('complexity-suggestions-enabled-switch').click()
      await page.getByTestId('complexity-suggestions-settings-save-button').click()
      await expect(page.getByTestId('complexity-suggestions-settings-sheet')).toContainText('Choose the model that writes phrases')
      await expect(page.getByTestId('complexity-suggestions-settings-sheet')).toContainText('Choose the model that decides tiers')
      expect(saved).toHaveLength(0)
    })

    test('should not show or start on an estimate for another window', async ({ page }) => {
      // The 7-day estimate answers; the 24-hour one is held, then fails.
      let release!: () => void
      const held = new Promise<void>((resolve) => (release = resolve))
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/runs/estimate',
        async (route) => {
          if (new URL(route.request().url()).searchParams.get('window') !== '24h') return route.fallback()
          await held
          return route.fulfill({ status: 500, json: { error: { message: 'log store unavailable' } } })
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestions-run-now-button').click()
      const estimate = page.getByTestId('complexity-suggestions-run-estimate')
      const startButton = page.getByTestId('complexity-suggestions-run-start-button')
      await expect(startButton).toBeEnabled()

      await page.getByTestId('complexity-suggestions-run-window-select').click()
      await page.getByTestId('complexity-suggestions-run-window-24h').click()
      // While the new window is estimated, the run cannot start on the old
      // window's estimate.
      await expect(startButton).toBeDisabled()

      release()
      await expect(estimate).toContainText('Could not estimate the run')
      await expect(startButton).toBeDisabled()
      expect(runStarts).toBe(0)
    })

    test('should not start a run on a window with nothing captured', async ({ page }) => {
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/runs/estimate',
        (route) => route.fulfill({ json: { requests: 0, clustered: 0, assigned: 0, skipped: 0, max_model_calls: 0 } }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestions-run-now-button').click()
      await expect(page.getByTestId('complexity-suggestions-run-estimate')).toContainText('No requests have been captured in this window yet.')
      await expect(page.getByTestId('complexity-suggestions-run-start-button')).toBeDisabled()
    })

    test('should say a first run embeds earlier requests from their logs', async ({ page }) => {
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/runs/estimate',
        (route) => route.fulfill({ json: { requests: 1300, clustered: 1000, assigned: 300, skipped: 0, max_model_calls: 30, backfill: 1200 } }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestions-run-now-button').click()
      await expect(page.getByTestId('complexity-suggestions-run-backfill')).toContainText(
        '1200 earlier requests, from before suggestions were on, are embedded from their logs first.',
      )
      await expect(page.getByTestId('complexity-suggestions-run-start-button')).toBeEnabled()
    })

    test('should say why nothing is captured when the vector store is Chromem', async ({ page }) => {
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/status',
        (route) =>
          route.fulfill({
            json: {
              state: 'ready',
              loaded: 3,
              total: 3,
              cached_phrases: 3,
              capture_available: false,
              capture_unavailable_reason: 'embedded_vector_store',
              suggestion_default_instructions: 'Write short reference phrases.',
              suggestion_default_tier_instructions: 'Pick the tier by the work asked.',
              suggestion_default_tier_prompt: TIER_PROMPT,
              suggestion_default_tier_criteria: TIER_CRITERIA,
            },
          }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      const callout = page.getByTestId('complexity-suggestions-capture-unavailable')
      await expect(callout).toContainText('Chromem')
      await expect(callout).toContainText('shared vector store')
      // Nothing to run on, so no Run now.
      await expect(page.getByTestId('complexity-suggestions-run-now-button')).toHaveCount(0)
    })

    test('should say that moving to the llm classifier turns suggestions off', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=configuration')
      const note = page.getByTestId('complexity-router-footer-note')
      // The classifier cards are folded away until the operator asks to change it.
      await page.getByTestId('model-router-classifier-change-button').click()
      await page.getByTestId('complexity-router-classifier-option-llm').click()
      await expect(note).toContainText('Saving turns suggestions off: they need the semantic or decision classifier.')
      // A decision-model router keeps them: it suggests tier examples.
      await page.getByTestId('complexity-router-classifier-option-decision').click()
      await expect(note).not.toContainText('turns suggestions off')
      await page.getByTestId('complexity-router-classifier-option-semantic').click()
      await expect(note).not.toContainText('turns suggestions off')
    })

    test('should say which groups accept-all could not add', async ({ page }) => {
      // Two groups proposing the same phrase: once the first is staged, the
      // second has nothing new to add.
      const TWIN = { ...OPEN[0], id: 'sug-twin', request_count: 9 }
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions',
        (route) =>
          route.fulfill({
            json: { suggestions: [OPEN[0], TWIN], counts: { open: 2, dismissed: 0 }, enabled: true, last_run: LAST_RUN },
          }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestions-bulk-accept').click()
      await expect(page.getByTestId('complexity-suggestion-added-sug-refund')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestion-added-sug-twin')).toHaveCount(0)
      await expect(page.getByTestId('complexity-suggestions-accepted')).toContainText(
        '1 group not added: its phrases are already in the phrase lists or the draft, or do not all fit.',
      )
    })

    test('should leave the tier to the user when the tier model was not confident', async ({ page }) => {
      const UNSURE = { ...OPEN[1], id: 'sug-unsure', tier: 'MEDIUM', confidence: 'low', phrases: ['plan the rollout of this flag'] }
      // Registered after beforeEach, so it answers first.
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions',
        (route) =>
          route.fulfill({
            json: { suggestions: [OPEN[0], UNSURE], counts: { open: 2, dismissed: 0 }, enabled: true, last_run: LAST_RUN },
          }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await expect(page.getByTestId('complexity-suggestion-proposal-sug-unsure')).toContainText('You decide')
      await expect(page.getByTestId('complexity-suggestion-accept-sug-unsure')).toHaveCount(0)
      // Accepting every proposal leaves the undecided group pending.
      await expect(page.getByTestId('complexity-suggestions-bulk-accept')).toHaveText('Accept all proposed (1)')
      await page.getByTestId('complexity-suggestions-bulk-accept').click()
      await expect(page.getByTestId('complexity-suggestion-added-sug-refund')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestion-added-sug-unsure')).toHaveCount(0)
      await page.getByTestId('complexity-suggestion-set-tier-sug-unsure').click()
      await page.getByTestId('complexity-suggestion-set-tier-sug-unsure-complex').click()
      await expect(page.getByTestId('complexity-suggestion-added-sug-unsure')).toHaveText('Added · Complex')
    })

    test("should break down how a run's window became its groups", async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestions-breakdown-toggle').click()
      const breakdown = page.getByTestId('complexity-suggestions-breakdown')
      await expect(page.getByTestId('complexity-suggestions-breakdown-window')).toContainText('900')
      await expect(page.getByTestId('complexity-suggestions-breakdown-ungrouped')).toContainText('260')
      await expect(page.getByTestId('complexity-suggestions-breakdown-grouped')).toContainText('30 groups')
      await expect(page.getByTestId('complexity-suggestions-breakdown-covered')).toContainText('20 groups')
      await expect(page.getByTestId('complexity-suggestions-breakdown-shown')).toContainText('2 groups')
      // A step that took nothing away is not listed.
      await expect(page.getByTestId('complexity-suggestions-breakdown-skipped')).toHaveCount(0)
      await expect(breakdown).not.toContainText("past this run's limits")
    })

    test("should show a running run's progress and cancel it", async ({ page }) => {
      let cancelled: string | null = null
      const RUNNING = { ...LAST_RUN, id: 'run-live', status: 'running', stage: 'suggesting', clusters_asked: 20, clusters_done: 5, finished_at: undefined }
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions',
        (route) =>
          route.fulfill({
            json: {
              suggestions: OPEN,
              counts: { open: OPEN.length, dismissed: 0 },
              enabled: true,
              last_run: cancelled ? { ...RUNNING, status: 'cancelled', stage: undefined } : RUNNING,
            },
          }),
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/runs/run-live/cancel',
        (route) => {
          cancelled = new URL(route.request().url()).pathname.split('/')[4] // the router the cancel is under
          return route.fulfill({ json: { ...RUNNING, status: 'cancelled' } })
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await expect(page.getByTestId('complexity-suggestions-run-progress')).toContainText('Analyzing the last 7 days')
      await expect(page.getByTestId('complexity-suggestions-run-stage')).toHaveText('Proposing tiers: 5 of 20 groups…')
      await page.getByTestId('complexity-suggestions-cancel-run-button').click()
      await expect.poll(() => cancelled).toBe('default')
      await expect(page.getByTestId('complexity-suggestions-last-run')).toContainText('cancelled', { timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestions-run-progress')).toHaveCount(0)
    })

    test("should review a draft's impact and apply it from the draft bar", async ({ page }) => {
      let replayed: Record<string, string[]> | null = null
      let replayFloor: unknown
      let replays = 0
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact',
        (route) => {
          replays++
          replayed = route.request().postDataJSON().phrases
          replayFloor = route.request().postDataJSON().min_similarity
          return route.fulfill({ json: IMPACT })
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-refund').click()
      await page.getByTestId('complexity-suggestions-draft-review').click()

      const impact = page.getByTestId('complexity-suggestions-impact')
      await expect(impact).toBeVisible()
      await expect(page).toHaveURL(/view=impact/)
      // The staged phrase is sent, keyed by its tier; the gateway adds it to
      // the router's saved phrases for the replay.
      await expect.poll(() => replayed).toEqual({ SIMPLE: ['where is my refund'] })
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toContainText('214 requests (33.4%) would change tier.')
      // One draft, one replay: an answer must not set off another request.
      await page.waitForTimeout(1500)
      expect(replays).toBe(1)
      await expect(page.getByTestId('complexity-suggestions-impact-savings')).toContainText('$3.15')
      await expect(page.getByTestId('complexity-suggestions-impact-mix-simple')).toContainText('+180')
      await expect(page.getByTestId('complexity-suggestions-impact-attention')).toContainText('9 requests may have moved to Simple by mistake')
      await page.getByTestId('complexity-suggestions-impact-pricing-toggle').click()
      await expect(page.getByTestId('complexity-suggestions-impact-pricing')).toContainText('openai/gpt-4.1-mini')
      await expect(page.getByTestId('complexity-suggestions-impact-pricing')).toContainText('No model set for this tier')

      await page.getByTestId('complexity-suggestions-draft-apply').click()
      await expect.poll(() => saved.length).toBe(1)
      expect((saved[0].keywords as Record<string, string[]>).simple_keywords).toEqual(['hello', 'where is my refund'])
      await expect.poll(() => statusCalls).toEqual([{ id: 'sug-refund', status: 'accepted' }])
      await expect(page.getByTestId('complexity-suggestions-draft-bar')).toHaveCount(0)
      // Applied: the impact of a draft that is now live has nothing to show.
      await expect(page).not.toHaveURL(/view=impact/)
      // The draft is replayed at the similarity floor it would save.
      expect(replayFloor).toBe(0.4)
    })

    test('should keep the impact view and say why when applying the draft fails', async ({ page }) => {
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact',
        (route) => route.fulfill({ json: IMPACT }),
      )
      // Registered last, so it answers saves first; reads fall through.
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default',
        (route) =>
          route.request().method() === 'PUT'
            ? route.fulfill({ status: 500, json: { is_bifrost_error: false, error: { message: 'the config store is unavailable' } } })
            : route.fallback(),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-refund').click()
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toBeVisible()

      await page.getByTestId('complexity-suggestions-draft-apply').click()
      await expect(page.getByTestId('complexity-suggestions-draft-error')).toContainText(/the config store is unavailable/i)
      await expect(page.getByTestId('complexity-suggestions-impact')).toBeVisible()
      await expect(page).toHaveURL(/view=impact/)
      await expect(page.getByTestId('complexity-suggestions-draft-bar')).toBeVisible()
    })

    test('should show the list for an impact link with nothing staged, and the impact once a group is', async ({ page }) => {
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact',
        (route) => route.fulfill({ json: IMPACT }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions&view=impact')
      // Nothing staged: the list, not an impact view with nothing to replay.
      await expect(page.getByTestId('complexity-suggestions-tab')).toBeVisible({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestions-impact')).toHaveCount(0)
      await expect(page).toHaveURL(/view=impact/)

      // The view is kept, so staging a group opens it.
      await page.getByTestId('complexity-suggestion-accept-sug-refund').click()
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toBeVisible()
    })

    test('should open the group a flagged phrase came from', async ({ page }) => {
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact',
        (route) => route.fulfill({ json: IMPACT }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-refund').click()
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-impact-review-group').click()

      await expect(page).not.toHaveURL(/view=impact/)
      await expect(page.getByTestId('complexity-suggestion-details-sug-refund')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestion-details-sug-migration')).toHaveCount(0)
    })

    test('should say when the tier choices cannot be loaded', async ({ page }) => {
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/status',
        (route) => route.fulfill({ status: 500, json: { is_bifrost_error: false, error: { message: 'status unavailable' } } }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestions-settings-button').click()
      await page.getByTestId('complexity-suggestions-tier-classifier-select').click()
      await page.getByTestId('complexity-suggestions-tier-classifier-option-decision').click()
      await expect(page.getByTestId('complexity-suggestions-tier-criteria-unavailable')).toBeVisible()
    })

    test('should save an interval and a first run from the settings sheet', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestions-settings-button').click()
      await expect(page.getByTestId('complexity-suggestions-settings-sheet')).toBeVisible()

      await page.getByTestId('complexity-suggestions-every-count-input').fill('2')
      await page.getByTestId('complexity-suggestions-every-unit-select').click()
      await page.getByTestId('complexity-suggestions-every-unit-option-w').click()
      // Cluster sizes are not edited in the UI.
      await expect(page.getByTestId('complexity-suggestions-max-clustered-input')).toHaveCount(0)
      await expect(page.getByTestId('complexity-suggestions-min-cluster-input')).toHaveCount(0)
      const firstRun = '2030-12-02T09:30'
      await page.getByTestId('complexity-suggestions-start-at-input').fill(firstRun)
      // A first run still ahead is the next run.
      await expect(page.getByTestId('complexity-suggestions-schedule-next-run')).toContainText('2030')
      // The field is in the browser's local time; the gateway gets UTC.
      const startAt = await page.evaluate((local) => new Date(local).toISOString().replace('.000Z', 'Z'), firstRun)
      await page.getByTestId('complexity-suggestions-settings-save-button').click()

      await expect.poll(() => saved.length).toBe(1)
      expect(saved[0].suggestions).toMatchObject({
        enabled: true,
        schedule: { every: '2w', start_at: startAt },
        // Set outside the UI, they ride along unchanged.
        max_clustered_requests: 20000,
        min_cluster_requests: 6,
      })
    })

    test('should tie each settings error to its field for assistive tech', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestions-settings-button').click()
      await expect(page.getByTestId('complexity-suggestions-settings-sheet')).toBeVisible()
      // Each prompt box has a name of its own, not only a heading beside it.
      const instructions = page.getByTestId('complexity-suggestions-instructions-input')
      await expect(instructions).toHaveRole('textbox')
      await expect(instructions).toHaveAccessibleName('Phrase generation prompt')

      const sample = page.getByTestId('complexity-suggestions-sample-input')
      const every = page.getByTestId('complexity-suggestions-every-count-input')
      const lookback = page.getByTestId('complexity-suggestions-lookback-input')
      await sample.fill('0')
      // Days go up to 30; past that the gateway wants weeks.
      await every.fill('31')
      await page.getByTestId('complexity-suggestions-settings-save-button').click()

      for (const [input, field] of [
        [sample, 'sample'],
        [every, 'every'],
      ] as const) {
        const message = page.getByTestId(`complexity-suggestions-${field}-error`)
        await expect(message).toBeVisible()
        const id = await message.getAttribute('id')
        expect(id).toBeTruthy()
        await expect(input).toHaveAttribute('aria-invalid', 'true')
        await expect(input).toHaveAttribute('aria-describedby', id as string)
      }
      // A valid field carries neither attribute.
      await expect(lookback).not.toHaveAttribute('aria-invalid')
      await expect(lookback).not.toHaveAttribute('aria-describedby')
      expect(saved).toHaveLength(0)

      // Fixed, the attributes go with the message.
      await sample.fill('10')
      await every.fill('30')
      await expect(sample).not.toHaveAttribute('aria-invalid')
      await expect(sample).not.toHaveAttribute('aria-describedby')
      await expect(page.getByTestId('complexity-suggestions-sample-error')).toHaveCount(0)
      await expect(every).not.toHaveAttribute('aria-invalid')
    })
  })

  test.describe('Decision Router Suggestions', () => {
    // A decision-model router's suggestions are tier examples for its decision
    // model. Everything the page reads about the router is mocked, as for the
    // phrase suggestions above, under the same router id.
    const SHIPPED = {
      SIMPLE: { definition: 'One short answer.', signals: ['a lookup'], examples: ['Answer a direct everyday question'] },
      MEDIUM: { definition: 'Routine multi-step work.', signals: ['a draft'], examples: ['Solve a routine word problem'] },
      COMPLEX: { definition: 'Design with trade-offs.', signals: ['trade-offs'], examples: ['Design an efficient solution'] },
    }
    const SUGGESTION = {
      id: 'sug-code-errors',
      router_id: 'default',
      router_version: 'examples-v1',
      stale: false,
      status: 'open',
      tier: 'SIMPLE',
      phrases: ['Diagnose and fix a basic syntax error from its message'],
      category: 'misrouted',
      reason: 'short, well-known answers',
      confidence: 'high',
      request_count: 6,
      coverage: 0,
      nearest_phrase: 'Answer a direct everyday question',
      nearest_tier: 'SIMPLE',
      nearest_similarity: 0.42,
      example_log_ids: ['log-err-1', 'log-err-2'],
      current_routing: { MEDIUM: 6 },
      embedding_signature: 'ns',
      run_id: 'run-d1',
      last_seen_at: '2026-11-19T03:00:00Z',
      created_at: '2026-11-19T03:00:00Z',
      updated_at: '2026-11-19T03:00:00Z',
    }
    // A second group, in another tier.
    const SUGGESTION_UNITS = {
      ...SUGGESTION,
      id: 'sug-units',
      tier: 'MEDIUM',
      phrases: ['Convert the units in a short recipe'],
      example_log_ids: ['log-unit-1'],
      current_routing: { COMPLEX: 4 },
    }
    // A tier signal: one per row, written for its tier from several groups.
    const SIGNAL = {
      ...SUGGESTION,
      id: 'sug-signal-medium',
      tier: 'MEDIUM',
      phrases: ['Weigh a few dependent steps before answering'],
      category: 'signal',
      reason: '',
      confidence: '',
      request_count: 27,
      nearest_phrase: '',
      nearest_tier: '',
      nearest_similarity: 0,
      example_log_ids: ['log-sig-1'],
      current_routing: { SIMPLE: 20, MEDIUM: 7 },
    }
    const RUN = {
      id: 'run-d1',
      router_id: 'default',
      router_version: 'examples-v1',
      window_start: '2026-11-12T03:00:00Z',
      triggered_by: 'manual',
      status: 'succeeded',
      requests_read: 602,
      requests_clustered: 602,
      requests_assigned: 0,
      requests_skipped: 0,
      requests_grouped: 436,
      clusters: 74,
      clusters_decided: 0,
      clusters_over_limit: 0,
      clusters_asked: 74,
      clusters_done: 74,
      clusters_failed: 0,
      clusters_covered: 38,
      clusters_incoherent: 15,
      clusters_unreadable: 0,
      created: 21,
      refreshed: 0,
      superseded: 0,
      cost: 0.04,
      started_at: '2026-11-19T03:00:00Z',
      finished_at: '2026-11-19T03:02:00Z',
    }
    const CONFIG = {
      id: 'default',
      name: 'Decision router',
      classifier: 'decision',
      keywords: { simple_keywords: ['hello'], medium_keywords: ['summarize this'], complex_keywords: ['design a system'] },
      decision: { provider: 'typesafe', model: 'jev-latest', previous_message_count: 1, timeout: '1.5s' },
      suggestions: {
        enabled: true,
        sample_rate: 1,
        lookback_days: 7,
        schedule: { every: '1d', start_at: '2026-11-20T03:00:00Z' },
        provider: 'openai',
        model: 'gpt-4.1-mini',
        tier: { classifier: 'llm', provider: 'openai', model: 'gpt-4.1-mini' },
        embedding: { provider: 'openai', model: 'text-embedding-3-small' },
      },
      routing: { enabled: true, scope: 'global', priority: 0 },
    }
    let saved: Record<string, unknown>[] = []
    let statusCalls: { id: string; status: string }[] = []
    let tested: Record<string, unknown>[] = []
    let checkReads = 0
    let cancels: string[] = []
    // A check answers running on its first read and with its report after.
    const CHECK_RUNNING = {
      id: 'chk-1', status: 'running', stage: 'asking', max_requests: 80, draft_key: 'k', total: 400, to_ask: 80, asked: 40, cost: 0.0002,
      created_at: '2026-11-19T04:00:00Z',
    }
    // What the draft bar and the report say while unsaved decision settings
    // or guidance edits keep the draft from being checked.
    const DECISION_SETTINGS_NOTE =
      'Apply would save the staged suggestions with these changes. To check the suggestions first, discard them, save your other changes, then stage them again.'
    const CHECK_DONE = {
      ...CHECK_RUNNING, status: 'succeeded', stage: 'pricing', asked: 80, cost: 0.0004, completed_at: '2026-11-19T04:01:00Z',
      report: {
        // 80 sampled, 2 of them unanswered: the report counts the 78
        // answered, and the window it scales them to.
        window_seconds: 604800, requests: 78, total: 390,
        tiers: [
          { tier: 'SIMPLE', live: 10, draft: 30, model: { provider: 'openai', model: 'gpt-4o-mini' } },
          { tier: 'MEDIUM', live: 48, draft: 28, model: { provider: 'openai', model: 'gpt-4.1-mini' } },
          { tier: 'COMPLEX', live: 20, draft: 20, model: { provider: 'openai', model: 'gpt-4.1' } },
        ],
        changed_count: 20,
        // The staged suggestion's two requests: the sample drew log-err-2 and
        // it changed; log-err-1 went unanswered, counted in focus_unanswered.
        changed: [{ log_id: 'log-err-2', from: 'MEDIUM', to: 'SIMPLE', phrase: '', similarity: 0, text: 'missing semicolon error' }],
        attention: [], live_cost: 0.5, draft_cost: 0.2, savings: 0.3, priced: 20, unpriced: 0,
        focus: [{ log_id: 'log-err-2', text: 'missing semicolon error', current: { tier: 'MEDIUM' }, with_examples: { tier: 'SIMPLE' }, changed: true }],
        test_cost: 0.0004,
        unanswered: 2,
        focus_unanswered: 1,
      },
    }

    test.beforeEach(async ({ page }) => {
      saved = []
      statusCalls = []
      tested = []
      checkReads = 0
      cancels = []
      await setPhraseSuggestionsFlag(page, true)
      // The router's decision provider is configured, so the draft can be
      // saved: a router whose decision provider cannot serve waits.
      await page.route(
        (url) => url.pathname === '/api/providers',
        (route) => route.fulfill({ json: { providers: [{ name: 'typesafe', provider_status: 'active', keys: [] }] } }),
      )
      await page.route(
        (url) => url.pathname === '/api/keys',
        (route) => route.fulfill({ json: [{ key_id: 'typesafe-key', name: 'Typesafe', provider: 'typesafe', enabled: true }] }),
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default',
        async (route) => {
          if (route.request().method() === 'PUT') {
            const body = route.request().postDataJSON()
            saved.push(body)
            return route.fulfill({ json: { ...body, id: 'default', routing: CONFIG.routing } })
          }
          return route.fulfill({ json: CONFIG })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/status',
        (route) =>
          route.fulfill({
            json: {
              state: 'disabled',
              decision_defaults: { criteria: SHIPPED },
              suggestion_default_instructions: 'Write short reference phrases.',
              suggestion_default_example_instructions: 'Write abstract task examples.',
              suggestion_default_tier_instructions: 'Pick the tier by the work asked.',
              suggestion_default_tier_prompt: 'Pick the tier by the work asked.',
              suggestion_default_tier_criteria: SHIPPED,
            },
          }),
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions',
        (route) =>
          route.fulfill({
            json: {
              router_id: 'default',
              router_version: 'examples-v1',
              suggestions: [SUGGESTION, SIGNAL],
              counts: { open: 2 },
              enabled: true,
              last_run: RUN,
              next_run_at: '2026-11-20T03:00:00Z',
            },
          }),
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/sug-code-errors',
        (route) =>
          route.fulfill({
            json: {
              suggestion: SUGGESTION,
              examples: [
                { log_id: 'log-err-1', text: 'Uncaught SyntaxError: Invalid or unexpected token' },
                { log_id: 'log-err-2', text: 'missing semicolon error' },
              ],
            },
          }),
      )
      await page.route(
        (url) => /^\/api\/routing\/model-routers\/default\/suggestions\/[^/]+\/status$/.test(url.pathname),
        (route) => {
          const id = new URL(route.request().url()).pathname.split('/')[6]
          const { status } = route.request().postDataJSON()
          statusCalls.push({ id, status })
          return route.fulfill({ json: { ...SUGGESTION, id, status } })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples',
        (route) => {
          tested.push(route.request().postDataJSON())
          return route.fulfill({ status: 202, json: { check_id: 'chk-1' } })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        (route) => {
          checkReads++
          // The check is of the draft it was started with.
          const draftKey = tested.at(-1)?.draft_key
          return route.fulfill({ json: { ...(checkReads === 1 ? CHECK_RUNNING : CHECK_DONE), draft_key: draftKey } })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1/cancel',
        (route) => {
          cancels.push('chk-1')
          return route.fulfill({ json: { ...CHECK_RUNNING, status: 'cancelled' } })
        },
      )
    })

    test.afterEach(async ({ page }) => {
      await page.unrouteAll({ behavior: 'ignoreErrors' })
    })

    test('should list example suggestions with what the decision model does today', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await expect(page.getByTestId('complexity-suggestion-row-sug-code-errors')).toBeVisible({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestion-split-sug-code-errors')).toHaveText('6 Medium')
      await expect(page.getByTestId('complexity-suggestion-proposal-sug-code-errors')).toContainText('Simple')
      // Each tier counts its examples, shipped ones included.
      await expect(page.getByTestId('complexity-suggestions-zone-simple')).toContainText('1 example')
      // No similarity cutoff or capture status: the decision model has neither.
      await expect(page.getByTestId('complexity-suggestions-capture-unavailable')).toHaveCount(0)
    })

    test('should stage examples, check their impact on a sample of the window, and save them into the tier examples', async ({ page }) => {
      // Registered after beforeEach, so it answers first: the check reads as
      // running until its progress was checked, however often it is polled.
      let finish: () => void = () => {}
      const finished = new Promise<void>((resolve) => {
        finish = resolve
      })
      let done = false
      void finished.then(() => {
        done = true
      })
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        (route) => route.fulfill({ json: { ...(done ? CHECK_DONE : CHECK_RUNNING), draft_key: tested.at(-1)?.draft_key } }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestion-added-sug-code-errors')).toHaveText('Added · Simple')
      await expect(page.getByTestId('complexity-suggestions-zone-new-simple')).toHaveText('+1 new')

      // Checking costs decision-model calls, so the review offers the whole
      // window or a sample, and nothing is asked until one is picked.
      await expect(page.getByTestId('complexity-suggestions-draft-review')).toHaveText('Check impact')
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await expect(page.getByTestId('complexity-suggestions-check-menu')).toBeVisible()
      expect(tested).toHaveLength(0)
      const size = page.getByTestId('complexity-suggestions-check-sample-size')
      await expect(size).toHaveValue('80')
      await size.fill('0')
      await expect(page.getByTestId('complexity-suggestions-check-sample')).toBeDisabled()
      await expect(page.getByTestId('complexity-suggestions-check-sample-invalid')).toHaveText('Enter a whole number from 1 to 10,000.')
      await size.fill('80')
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect.poll(() => tested).toEqual([
        {
          examples: [{ tier: 'SIMPLE', text: 'Diagnose and fix a basic syntax error from its message' }],
          signals: [],
          suggestion_ids: ['sug-code-errors'],
          max_requests: 80,
          draft_key: expect.stringMatching(/^[0-9a-f]{16}$/),
        },
      ])

      // The check runs as a job: its progress shows, then its report, laid
      // out as a semantic router's impact review.
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toContainText(
        'Asking the decision model: 40 of 80 requests',
      )
      const bar = page.getByTestId('complexity-suggestions-impact-check-progress')
      await expect(bar).toHaveRole('progressbar')
      await expect(bar).toHaveAccessibleName('Asking the decision model: 40 of 80 requests')
      await expect(bar).toHaveAttribute('aria-valuenow', '50')
      finish()
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toBeVisible({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toContainText('a sample of 78 of 390 requests')
      await expect(page.getByTestId('complexity-suggestions-impact-check-cost')).toHaveText('The check cost $0.0004 in decision-model calls.')
      await expect(page.getByTestId('complexity-suggestions-impact-check-unanswered')).toHaveText(
        '2 sampled requests were left out: the decision model did not answer them, even when asked again.',
      )
      await expect(page.getByTestId('complexity-suggestions-impact-mix-simple')).toContainText('+20')
      await page.getByTestId('complexity-suggestions-impact-focus-toggle').click()
      const focusRow = page.getByTestId('complexity-suggestions-impact-focus-row-log-err-2')
      await expect(focusRow).toContainText('missing semicolon error')
      // Each side's own tier: the decision model's answer today and with the draft.
      await expect(focusRow.getByTestId('complexity-suggestions-impact-focus-live')).toHaveText('Medium')
      await expect(focusRow.getByTestId('complexity-suggestions-impact-focus-draft')).toHaveText('Simple')
      // A staged request the decision model did not answer is said, not dropped without a word.
      await expect(page.getByTestId('complexity-suggestions-impact-focus-unanswered')).toHaveText(
        '1 staged request is not shown: the decision model did not answer it, even when asked again.',
      )
      // The check is of the draft on screen, so it is not called stale, and
      // its one check again is below the report.
      await expect(page.getByTestId('complexity-suggestions-impact-check-stale')).toHaveCount(0)
      await expect(page.getByTestId('complexity-suggestions-impact-check-again')).toHaveCount(1)
      // The check stays in the URL, so its outcome is there after leaving.
      await expect(page).toHaveURL(/[?&]check=chk-1/)

      await page.getByTestId('complexity-suggestions-draft-apply').click()
      await expect.poll(() => saved.length).toBe(1)
      const criteria = (saved[0].decision as { criteria: Record<string, { examples: string[] }> }).criteria
      // Added after the tier's shipped examples, which stay.
      expect(criteria.SIMPLE.examples).toEqual(['Answer a direct everyday question', 'Diagnose and fix a basic syntax error from its message'])
      // The phrase bank is not where examples go.
      expect((saved[0].keywords as Record<string, string[]>).simple_keywords).toEqual(['hello'])
      // Suggestions stay on, with their embedding model.
      expect(saved[0].suggestions).toMatchObject({ enabled: true, embedding: { provider: 'openai', model: 'text-embedding-3-small' } })
      await expect.poll(() => statusCalls).toEqual([{ id: 'sug-code-errors', status: 'accepted' }])
    })

    test('should cancel a running impact check and offer to check again', async ({ page }) => {
      // Registered after beforeEach, so they answer first: the second start
      // is another check, which runs.
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples',
        (route) => {
          tested.push(route.request().postDataJSON())
          return route.fulfill({ status: 202, json: { check_id: tested.length === 1 ? 'chk-1' : 'chk-2' } })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-2',
        (route) => route.fulfill({ json: { ...CHECK_RUNNING, id: 'chk-2', draft_key: tested.at(-1)?.draft_key } }),
      )
      // The check stays running until it is cancelled.
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        (route) => route.fulfill({ json: cancels.length > 0 ? { ...CHECK_RUNNING, status: 'cancelled' } : CHECK_RUNNING }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toContainText('$0.0002 spent so far')
      await page.getByTestId('complexity-suggestions-impact-check-cancel').click()
      // The cancelled state shows only once the cancel was recorded.
      await expect(page.getByTestId('complexity-suggestions-impact-check-cancelled')).toContainText(
        'Cancelled after 40 of 80 requests ($0.0002 spent).',
      )
      expect(cancels).toEqual(['chk-1'])
      // Checking again starts a check of the same size, which replaces the
      // cancelled one on screen.
      await page.getByTestId('complexity-suggestions-impact-check-again').click()
      await expect.poll(() => tested.map((body) => body.max_requests)).toEqual([80, 80])
      await expect(page).toHaveURL(/[?&]check=chk-2(&|$)/)
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestions-impact-check-cancelled')).toHaveCount(0)
    })

    test('should keep Cancel on a running check whose status read failed', async ({ page }) => {
      // Registered after beforeEach, so it answers first: the first read says
      // running, the reads after it fail until the check is cancelled.
      let reads = 0
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        (route) => {
          reads++
          if (cancels.length > 0) return route.fulfill({ json: { ...CHECK_RUNNING, status: 'cancelled' } })
          if (reads === 1) return route.fulfill({ json: CHECK_RUNNING })
          return route.fulfill({ status: 503, json: { error: { message: 'store unavailable' } } })
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible()
      // The failed read is said beside the running check, which can still be stopped.
      await expect(page.getByTestId('complexity-suggestions-impact-error')).toContainText('Store unavailable', { timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible()
      await page.getByTestId('complexity-suggestions-impact-check-cancel').click()
      await expect.poll(() => cancels).toEqual(['chk-1'])
    })

    test('should not check the draft while its decision model settings are unsaved', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toBeVisible({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestions-impact-check-again')).toBeEnabled()
      // The check does not use the confidence floor, so an edit to it alone
      // leaves the report covering the draft.
      await page.getByTestId('model-router-tab-configuration').click()
      await page.getByTestId('complexity-router-decision-settings-button').click()
      await page.getByTestId('complexity-router-decision-min-confidence-input').fill('0.9')
      await page.keyboard.press('Escape')
      await page.getByTestId('complexity-router-tab-suggestions').click()
      await expect(page.getByTestId('complexity-suggestions-impact-check-again')).toBeEnabled()
      await expect(page.getByTestId('complexity-suggestions-impact-check-unsaved')).toHaveCount(0)
      // A check asks the saved decision model, so while a change to it is
      // unsaved, a check would not test what the draft would apply.
      await page.getByTestId('model-router-tab-configuration').click()
      await page.getByTestId('complexity-router-decision-settings-button').click()
      await page.getByTestId('complexity-router-decision-previous-message-count-input').fill('3')
      await page.keyboard.press('Escape')
      await page.getByTestId('complexity-router-tab-suggestions').click()
      // Apply would save them with the draft, so the report says it does not
      // cover them, and how to check the draft first.
      const note = DECISION_SETTINGS_NOTE
      const unsaved = page.getByTestId('complexity-suggestions-impact-check-unsaved')
      await expect(unsaved).toContainText('This report does not cover your unsaved changes to the decision model or its guidance.')
      await expect(unsaved.getByTestId('complexity-suggestions-impact-check-again')).toBeDisabled()
      await expect(page.getByTestId('complexity-suggestions-impact-check-again')).toHaveCount(1)
      await expect(page.getByTestId('complexity-suggestions-impact-check-save-decision-settings')).toHaveText(note)
      await page.getByTestId('complexity-suggestions-impact-back').click()
      await expect(page.getByTestId('complexity-suggestions-draft-review')).toBeDisabled()
      await expect(page.getByTestId('complexity-suggestions-draft-save-decision-settings')).toHaveText(note)
      expect(tested).toHaveLength(1)
    })

    test('should not check the draft while its guidance has unsaved edits beyond what is staged', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestions-draft-review')).toBeEnabled()
      // A check adds the staged examples to the saved guidance; an edit to the
      // rest of it would be saved by Apply and not checked.
      await page.getByTestId('model-router-tab-configuration').click()
      await page.getByTestId('complexity-router-decision-medium-definition-edit-button').click()
      await page.getByTestId('complexity-router-decision-medium-definition-input').fill('Edited definition.')
      await page.getByTestId('complexity-router-tab-suggestions').click()
      await expect(page.getByTestId('complexity-suggestions-draft-review')).toBeDisabled()
      await expect(page.getByTestId('complexity-suggestions-draft-save-decision-settings')).toHaveText(DECISION_SETTINGS_NOTE)
    })

    test('should not check the draft while a save is in flight', async ({ page }) => {
      // Registered after beforeEach, so it answers first: the save is held.
      let release: () => void = () => {}
      const released = new Promise<void>((resolve) => {
        release = resolve
      })
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default',
        async (route) => {
          if (route.request().method() !== 'PUT') return route.fallback()
          await released
          return route.fallback()
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestions-draft-review')).toBeEnabled()
      await page.getByTestId('model-router-tab-configuration').click()
      await page.getByTestId('complexity-router-save-changes-button').click()
      await page.getByTestId('complexity-router-tab-suggestions').click()
      // A check started now could run after the staged examples were saved.
      await expect(page.getByTestId('complexity-suggestions-draft-review')).toBeDisabled()
      release()
      expect(tested).toHaveLength(0)
    })

    test('should cancel a check whose draft was discarded before it started, and not open it', async ({ page }) => {
      // Registered after beforeEach, so it answers first: the start is held
      // until the draft was discarded.
      let release: () => void = () => {}
      const released = new Promise<void>((resolve) => {
        release = resolve
      })
      let startSeen = false
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples',
        async (route) => {
          startSeen = true
          await released
          return route.fulfill({ status: 202, json: { check_id: 'chk-1' } })
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect.poll(() => startSeen).toBe(true)
      await page.getByTestId('complexity-suggestions-draft-discard').click()
      await expect(page.getByTestId('complexity-suggestions-draft-bar')).toHaveCount(0)
      release()
      // The check is of a draft no longer there, so it is cancelled, and its
      // review is not opened.
      await expect.poll(() => cancels).toEqual(['chk-1'])
      await expect(page.getByTestId('complexity-suggestions-impact')).toHaveCount(0)
      expect(new URL(page.url()).searchParams.get('check')).toBeNull()
    })

    test('should offer Cancel when a started check\'s first status read fails', async ({ page }) => {
      // Registered after beforeEach, so it answers first: every read fails
      // until the check is cancelled.
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        (route) =>
          cancels.length > 0
            ? route.fulfill({ json: { ...CHECK_RUNNING, status: 'cancelled' } })
            : route.fulfill({ status: 503, json: { error: { message: 'store unavailable' } } }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-error')).toContainText('Store unavailable', { timeout: 10000 })
      await page.getByTestId('complexity-suggestions-impact-check-cancel').click()
      await expect.poll(() => cancels).toEqual(['chk-1'])
    })

    test('should reopen a running check from the draft bar, not start another', async ({ page }) => {
      // Registered after beforeEach, so it answers first: the check runs
      // until it is cancelled.
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        (route) => route.fulfill({ json: cancels.length > 0 ? { ...CHECK_RUNNING, status: 'cancelled' } : CHECK_RUNNING }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible({ timeout: 10000 })
      // Back to the list, the running check is offered again, not a new one.
      await page.getByTestId('complexity-suggestions-impact-back').click()
      await expect(page.getByTestId('complexity-suggestions-draft-view-check')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestions-draft-review')).toHaveCount(0)
      await page.getByTestId('complexity-suggestions-draft-view-check').click()
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible()
      await expect(page).toHaveURL(/[?&]check=chk-1(&|$)/)
      expect(tested).toHaveLength(1)
      await page.getByTestId('complexity-suggestions-impact-check-cancel').click()
      await expect.poll(() => cancels).toEqual(['chk-1'])
      // Once it ended, a new check can be started beside it.
      await page.getByTestId('complexity-suggestions-impact-back').click()
      await expect(page.getByTestId('complexity-suggestions-draft-review')).toBeEnabled()
      await expect(page.getByTestId('complexity-suggestions-draft-view-check')).toBeVisible()
    })

    test('should say when a check\'s savings could not be priced', async ({ page }) => {
      // Registered after beforeEach, so it answers first.
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        (route) =>
          route.fulfill({
            json: {
              ...CHECK_DONE,
              draft_key: tested.at(-1)?.draft_key,
              report: { ...CHECK_DONE.report, priced: 0, unpriced: 1, savings: 0, pricing_error: "read the requests' usage: logs down" },
            },
          }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toBeVisible({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestions-impact-check-pricing-error')).toHaveText(
        "Savings could not be priced: read the requests' usage: logs down. The tier changes still stand.",
      )
    })

    test('should cancel a running check when its draft is discarded or applied, and keep it when the save fails', async ({ page }) => {
      // Registered after beforeEach, so they answer first: each check runs
      // until it is cancelled, each start gets a check of its own, the list
      // drops the accepted group, and the first save fails.
      const checkIds = ['chk-1', 'chk-2']
      const cancelled = new Set<string>()
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples',
        (route) => {
          tested.push(route.request().postDataJSON())
          return route.fulfill({ status: 202, json: { check_id: checkIds[tested.length - 1] } })
        },
      )
      await page.route(
        (url) => /^\/api\/routing\/model-routers\/default\/suggestions\/impact-examples\/chk-\d+$/.test(url.pathname),
        (route) => {
          const id = new URL(route.request().url()).pathname.split('/').at(-1)!
          return route.fulfill({ json: { ...CHECK_RUNNING, id, status: cancelled.has(id) ? 'cancelled' : 'running' } })
        },
      )
      await page.route(
        (url) => /^\/api\/routing\/model-routers\/default\/suggestions\/impact-examples\/chk-\d+\/cancel$/.test(url.pathname),
        (route) => {
          const id = new URL(route.request().url()).pathname.split('/').at(-2)!
          cancels.push(id)
          cancelled.add(id)
          return route.fulfill({ json: { ...CHECK_RUNNING, id, status: 'cancelled' } })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions',
        (route) => {
          const accepted = new Set(statusCalls.filter((call) => call.status === 'accepted').map((call) => call.id))
          const open = [SUGGESTION, SUGGESTION_UNITS].filter((row) => !accepted.has(row.id))
          return route.fulfill({
            json: { router_id: 'default', router_version: 'examples-v1', suggestions: open, counts: { open: open.length }, enabled: true, last_run: RUN },
          })
        },
      )
      let puts = 0
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default',
        (route) => {
          if (route.request().method() !== 'PUT') return route.fallback()
          puts++
          if (puts === 1) return route.fulfill({ status: 500, json: { error: { message: 'store down' } } })
          return route.fallback()
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible({ timeout: 10000 })
      await expect(page).toHaveURL(/[?&]check=chk-1(&|$)/)
      // A failed Apply keeps the draft and its running check.
      await page.getByTestId('complexity-suggestions-draft-apply').click()
      await expect(page.getByTestId('complexity-suggestions-draft-error')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible()
      expect(cancels).toEqual([])
      // Applied, the draft is gone, and the check of it is stopped.
      await page.getByTestId('complexity-suggestions-draft-apply').click()
      await expect.poll(() => cancels).toEqual(['chk-1'])
      await expect(page.getByTestId('complexity-suggestions-draft-bar')).toHaveCount(0)
      await expect.poll(() => new URL(page.url()).searchParams.get('check')).toBeNull()
      await expect(page.getByTestId('complexity-suggestion-row-sug-code-errors')).toHaveCount(0)

      // Another group checked, then discarded: its own check is stopped.
      await page.getByTestId('complexity-suggestion-accept-sug-units').click()
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible({ timeout: 10000 })
      await expect(page).toHaveURL(/[?&]check=chk-2(&|$)/)
      await page.getByTestId('complexity-suggestions-impact-back').click()
      await page.getByTestId('complexity-suggestions-draft-discard').click()
      await expect.poll(() => cancels).toEqual(['chk-1', 'chk-2'])
      await expect.poll(() => new URL(page.url()).searchParams.get('check')).toBeNull()
    })

    test('should stop a discarded draft\'s check whose status could never be read', async ({ page }) => {
      // Registered after beforeEach, so it answers first: every read of the
      // check fails until it is cancelled.
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        (route) =>
          cancels.length > 0
            ? route.fulfill({ json: { ...CHECK_RUNNING, status: 'cancelled' } })
            : route.fulfill({ status: 503, json: { error: { message: 'store unavailable' } } }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page).toHaveURL(/[?&]check=chk-1(&|$)/, { timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestions-impact-error')).toContainText('Store unavailable', { timeout: 10000 })
      await page.getByTestId('complexity-suggestions-impact-back').click()
      await page.getByTestId('complexity-suggestions-draft-discard').click()
      // Its status unknown, it is still stopped: nothing is left on screen
      // to stop it otherwise.
      await expect.poll(() => cancels).toEqual(['chk-1'])
      await expect.poll(() => new URL(page.url()).searchParams.get('check')).toBeNull()
    })

    test('should keep a newer check selected when an earlier check\'s cancel answers late', async ({ page }) => {
      // Registered after beforeEach, so they answer first: chk-1 runs until
      // the test ends it, its cancel is held until the test releases it, and
      // the second start is chk-2, which runs.
      let firstEnded = false
      let releaseCancel: () => void = () => {}
      const cancelHeld = new Promise<void>((resolve) => (releaseCancel = resolve))
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples',
        (route) => {
          tested.push(route.request().postDataJSON())
          return route.fulfill({ status: 202, json: { check_id: tested.length === 1 ? 'chk-1' : 'chk-2' } })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        (route) => route.fulfill({ json: firstEnded ? { ...CHECK_DONE, draft_key: tested[0]?.draft_key } : CHECK_RUNNING }),
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1/cancel',
        async (route) => {
          cancels.push('chk-1')
          await cancelHeld
          return route.fulfill({ json: { ...CHECK_RUNNING, status: 'cancelled' } })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-2',
        (route) => route.fulfill({ json: { ...CHECK_RUNNING, id: 'chk-2', draft_key: tested.at(-1)?.draft_key } }),
      )
      try {
        await page.goto('/workspace/model-routers?router=default&tab=suggestions')
        await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
        await page.getByTestId('complexity-suggestions-draft-review').click()
        await page.getByTestId('complexity-suggestions-check-sample').click()
        await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible({ timeout: 10000 })
        await page.getByTestId('complexity-suggestions-impact-back').click()
        // Discarded, chk-1 is cancelled; it ends while the cancel is pending,
        // and so is let go.
        await page.getByTestId('complexity-suggestions-draft-discard').click()
        await expect.poll(() => cancels).toEqual(['chk-1'])
        firstEnded = true
        await expect.poll(() => new URL(page.url()).searchParams.get('check'), { timeout: 10000 }).toBeNull()
        // A new check of a new draft is selected.
        await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click()
        await page.getByTestId('complexity-suggestions-draft-review').click()
        await page.getByTestId('complexity-suggestions-check-sample').click()
        await expect(page).toHaveURL(/[?&]check=chk-2(&|$)/, { timeout: 10000 })
        // chk-1's cancel answers now; the selection is chk-2's, so it stays.
        const answered = page.waitForResponse((res) => res.url().endsWith('/impact-examples/chk-1/cancel'))
        releaseCancel()
        await answered
        // The next read of chk-2 shows it is still the selected check.
        await page.waitForRequest((req) => req.url().endsWith('/impact-examples/chk-2')).catch(() => {
          throw new Error(`chk-2 is no longer read; the URL selects check=${new URL(page.url()).searchParams.get('check')}`)
        })
        expect(new URL(page.url()).searchParams.get('check')).toBe('chk-2')
        await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible()
      } finally {
        releaseCancel()
      }
    })

    test('should keep a check that could not be stopped until a retried cancel stops it', async ({ page }) => {
      // Registered after beforeEach, so they answer first: the check runs
      // until it is cancelled, and the first cancel fails.
      let attempts = 0
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        (route) => route.fulfill({ json: cancels.length > 0 ? { ...CHECK_RUNNING, status: 'cancelled' } : CHECK_RUNNING }),
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1/cancel',
        (route) => {
          attempts++
          if (attempts === 1) return route.fulfill({ status: 503, json: { error: { message: 'jobs store down' } } })
          cancels.push('chk-1')
          return route.fulfill({ json: { ...CHECK_RUNNING, status: 'cancelled' } })
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-impact-back').click()
      await page.getByTestId('complexity-suggestions-draft-discard').click()
      // The cancel failed, so the check stays selected, says why, and offers
      // the cancel again.
      const orphan = page.getByTestId('complexity-suggestions-orphan-check')
      await expect(orphan).toContainText(/jobs store down/i)
      expect(new URL(page.url()).searchParams.get('check')).toBe('chk-1')
      await orphan.getByTestId('complexity-suggestions-orphan-check-cancel').click()
      await expect.poll(() => cancels).toEqual(['chk-1'])
      await expect(orphan).toHaveCount(0)
      await expect.poll(() => new URL(page.url()).searchParams.get('check')).toBeNull()
    })

    test('should stop a running check when its router page is left', async ({ page }) => {
      // Registered after beforeEach, so it answers first: the check runs
      // until it is cancelled.
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        (route) => route.fulfill({ json: cancels.length > 0 ? { ...CHECK_RUNNING, status: 'cancelled' } : CHECK_RUNNING }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      const running = page.getByTestId('complexity-suggestions-impact-check-running')
      await expect(running).toBeVisible({ timeout: 10000 })
      await expect(running).toContainText('Leaving this router or discarding the draft stops it.')
      // Another tab of the router keeps it running.
      await page.getByTestId('model-router-tab-configuration').click()
      await page.getByTestId('complexity-router-tab-suggestions').click()
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible()
      expect(cancels).toEqual([])
      // Leaving the router stops it: its draft goes with the page.
      await page.getByTestId('topbar-breadcrumb-0').click()
      await expect.poll(() => cancels).toEqual(['chk-1'])
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await expect(page.getByTestId('complexity-suggestion-row-sug-code-errors')).toBeVisible({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestions-draft-bar')).toHaveCount(0)
      expect(new URL(page.url()).searchParams.get('check')).toBeNull()
      expect(tested).toHaveLength(1)
    })

    test('should keep a check current when a group in another tier is taken back and staged again', async ({ page }) => {
      // Registered after beforeEach, so it answers first: two groups, in
      // different tiers.
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions',
        (route) =>
          route.fulfill({
            json: { router_id: 'default', router_version: 'examples-v1', suggestions: [SUGGESTION, SUGGESTION_UNITS], counts: { open: 2 }, enabled: true, last_run: RUN },
          }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestion-accept-sug-units').click()
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toBeVisible({ timeout: 15000 })
      const first = tested[0] as { suggestion_ids: string[] }
      expect(first.suggestion_ids).toEqual(['sug-code-errors', 'sug-units'])
      // Taken back and staged again, the group is last in the draft, but each
      // tier's examples read as before, and the suggestions go in the order
      // the gateway fills the focus in.
      await page.getByTestId('complexity-suggestions-impact-back').click()
      await page.getByTestId('complexity-suggestion-undo-sug-code-errors').click()
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click()
      await page.getByTestId('complexity-suggestions-draft-view-check').click()
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toBeVisible({ timeout: 15000 })
      await expect(page.getByTestId('complexity-suggestions-impact-check-stale')).toHaveCount(0)
      expect(tested).toHaveLength(1)
    })

    test('should not start a second check from the draft bar while the report\'s Check again is starting one', async ({ page }) => {
      // Registered after beforeEach, so they answer first: the second start
      // is held, and gets a check of its own.
      let release: () => void = () => {}
      const released = new Promise<void>((resolve) => {
        release = resolve
      })
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples',
        async (route) => {
          tested.push(route.request().postDataJSON())
          if (tested.length === 1) return route.fulfill({ status: 202, json: { check_id: 'chk-1' } })
          await released
          return route.fulfill({ status: 202, json: { check_id: 'chk-2' } })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-2',
        (route) => route.fulfill({ json: { ...CHECK_DONE, id: 'chk-2', draft_key: tested.at(-1)?.draft_key } }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toBeVisible({ timeout: 15000 })
      await page.getByTestId('complexity-suggestions-impact-check-again').click()
      await expect.poll(() => tested.length).toBe(2)
      // Back on the list while that start is pending, the draft bar starts none.
      await page.getByTestId('complexity-suggestions-impact-back').click()
      await expect(page.getByTestId('complexity-suggestions-draft-review')).toBeDisabled()
      release()
      await expect(page).toHaveURL(/[?&]check=chk-2(&|$)/)
      expect(tested).toHaveLength(2)
    })

    test('should let a new check start once the selected check no longer exists', async ({ page }) => {
      // Registered after beforeEach, so it answers first: the check runs
      // until the test takes it away.
      let gone = false
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        (route) =>
          gone
            ? route.fulfill({ status: 404, json: { error: { message: 'impact check not found' } } })
            : route.fulfill({ json: CHECK_RUNNING }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-impact-back').click()
      await expect(page.getByTestId('complexity-suggestions-draft-view-check')).toBeVisible()
      gone = true
      // Gone, it is no longer selected, and the draft can be checked again.
      await expect(page.getByTestId('complexity-suggestions-draft-review')).toBeEnabled({ timeout: 15000 })
      await expect(page.getByTestId('complexity-suggestions-draft-view-check')).toHaveCount(0)
      expect(new URL(page.url()).searchParams.get('check')).toBeNull()
    })

    test('should offer Cancel while a started check\'s first status read is pending', async ({ page }) => {
      // Registered after beforeEach, so they answer first: the first read is
      // held until the check is cancelled, or the test ends.
      let release: () => void = () => {}
      const released = new Promise<void>((resolve) => {
        release = resolve
      })
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        async (route) => {
          await released
          return route.fulfill({ json: { ...CHECK_RUNNING, status: 'cancelled' } })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1/cancel',
        (route) => {
          cancels.push('chk-1')
          release()
          return route.fulfill({ json: { ...CHECK_RUNNING, status: 'cancelled' } })
        },
      )
      try {
        await page.goto('/workspace/model-routers?router=default&tab=suggestions')
        await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
        await page.getByTestId('complexity-suggestions-draft-review').click()
        await page.getByTestId('complexity-suggestions-check-sample').click()
        const loading = page.getByTestId('complexity-suggestions-impact-check-loading')
        await expect(loading).toBeVisible({ timeout: 10000 })
        await loading.getByTestId('complexity-suggestions-impact-check-cancel').click()
        await expect.poll(() => cancels).toEqual(['chk-1'])
      } finally {
        release()
      }
    })

    test('should cancel a check whose draft was discarded and staged again before it started', async ({ page }) => {
      // Registered after beforeEach, so it answers first: the start is held
      // until the draft was discarded and staged again.
      let release: () => void = () => {}
      const released = new Promise<void>((resolve) => {
        release = resolve
      })
      let startSeen = false
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples',
        async (route) => {
          startSeen = true
          await released
          return route.fulfill({ status: 202, json: { check_id: 'chk-1' } })
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect.poll(() => startSeen).toBe(true)
      await page.getByTestId('complexity-suggestions-draft-discard').click()
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click()
      await expect(page.getByTestId('complexity-suggestions-draft-bar')).toBeVisible()
      release()
      // The same group staged again is another acceptance than the one the
      // check was started for, so the check is cancelled and not opened.
      await expect.poll(() => cancels).toEqual(['chk-1'])
      await expect(page.getByTestId('complexity-suggestions-impact')).toHaveCount(0)
      expect(new URL(page.url()).searchParams.get('check')).toBeNull()
    })

    test('should not refill a cleared shipped example when an unrelated edit is undone', async ({ page }) => {
      // Registered after beforeEach, so it answers first: the shipped defaults
      // arrive after the router, so they fill its empty guidance in place.
      let release: () => void = () => {}
      const released = new Promise<void>((resolve) => {
        release = resolve
      })
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/status',
        async (route) => {
          await released
          return route.fallback()
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=configuration')
      const examples = page.getByTestId('complexity-router-decision-simple-examples-input')
      const tier = page.getByTestId('complexity-router-decision-tier-simple')
      // The router's own settings are on screen before the defaults arrive.
      await expect(page.getByTestId('complexity-router-decision-settings-button')).toBeVisible({ timeout: 10000 })
      release()
      await expect(tier).toContainText('Answer a direct everyday question')
      const undoHistoryEdit = async () => {
        await page.getByTestId('complexity-router-decision-settings-button').click()
        const count = page.getByTestId('complexity-router-decision-previous-message-count-input')
        await count.fill('3')
        await expect(page.getByTestId('complexity-router-save-changes-button')).toBeEnabled()
        await count.fill('1')
        await page.keyboard.press('Escape')
      }
      // Control: the shipped example, unedited, stays through an edit undone.
      await undoHistoryEdit()
      await expect(tier).toContainText('Answer a direct everyday question')
      // Cleared, it stays cleared when the same edit is undone.
      await examples.click()
      await page.keyboard.press('Backspace')
      await expect(tier).not.toContainText('Answer a direct everyday question')
      await undoHistoryEdit()
      await expect(tier).not.toContainText('Answer a direct everyday question')
    })

    test('should undo only the acceptance a toast was shown for', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestion-added-sug-code-errors')).toHaveText('Added · Simple')
      // Taken back from its row, then staged again into another tier.
      await page.getByTestId('complexity-suggestion-undo-sug-code-errors').click()
      await page.getByTestId('complexity-suggestion-set-tier-sug-code-errors').click()
      await page.getByTestId('complexity-suggestion-set-tier-sug-code-errors-medium').click()
      await expect(page.getByTestId('complexity-suggestion-added-sug-code-errors')).toHaveText('Added · Medium')
      // The first acceptance's toast has nothing left to take back.
      const toasts = page.getByTestId('complexity-suggestions-accepted')
      await expect(toasts).toHaveCount(2)
      await toasts.first().hover()
      // The older toast is the second sonner lists.
      await page.locator('[data-testid="complexity-suggestions-accepted"][data-index="1"]').getByTestId('complexity-suggestions-accepted-undo').click()
      await expect(page.getByTestId('complexity-suggestion-added-sug-code-errors')).toHaveText('Added · Medium')
    })

    test('should show a new check loading, not the previous check\'s report', async ({ page }) => {
      // Registered after beforeEach, so they answer first: the second start
      // is another check, whose first read is held.
      let starts = 0
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples',
        (route) => {
          starts++
          tested.push(route.request().postDataJSON())
          return route.fulfill({ status: 202, json: { check_id: starts === 1 ? 'chk-1' : 'chk-2' } })
        },
      )
      let release: () => void = () => {}
      const released = new Promise<void>((resolve) => {
        release = resolve
      })
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-2',
        async (route) => {
          await released
          return route.fulfill({ json: { ...CHECK_RUNNING, id: 'chk-2', draft_key: tested.at(-1)?.draft_key } })
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toBeVisible({ timeout: 15000 })

      await page.getByTestId('complexity-suggestions-impact-check-again').click()
      await expect(page).toHaveURL(/[?&]check=chk-2/)
      await expect(page.getByTestId('complexity-suggestions-impact-check-loading')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toHaveCount(0)
      release()
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible()
    })

    test('should offer one check again on a report of a draft that changed since', async ({ page }) => {
      // Registered after beforeEach, so they answer first: the first check
      // always reads back as of the draft as it was then, and a second start
      // is a new check, as the gateway gives every start an ID of its own.
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        (route) => route.fulfill({ json: { ...CHECK_DONE, draft_key: tested[0]?.draft_key } }),
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples',
        (route) => {
          tested.push(route.request().postDataJSON())
          return route.fulfill({ status: 202, json: { check_id: tested.length === 1 ? 'chk-1' : 'chk-2' } })
        },
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-2',
        (route) => route.fulfill({ json: { ...CHECK_DONE, id: 'chk-2', draft_key: tested[1]?.draft_key } }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toBeVisible({ timeout: 15000 })
      // Of the draft on screen, so not stale.
      await expect(page.getByTestId('complexity-suggestions-impact-check-stale')).toHaveCount(0)

      // The staged example is edited, and the same check opened again.
      await page.getByTestId('complexity-suggestions-impact-back').click()
      const input = page.getByTestId('complexity-suggestion-phrase-input-sug-code-errors')
      await input.fill('Diagnose and fix a basic compiler error from its message')
      await input.press('Enter')
      await page.getByTestId('complexity-suggestions-draft-view-check').click()
      const stale = page.getByTestId('complexity-suggestions-impact-check-stale')
      await expect(stale).toBeVisible({ timeout: 15000 })
      await expect(page).toHaveURL(/[?&]check=chk-1(&|$)/)
      expect(tested, 'reopening a check starts none').toHaveLength(1)
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toBeVisible()
      // The warning offers the check again, and nothing else on the report does.
      await expect(stale.getByTestId('complexity-suggestions-impact-check-again')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestions-impact-check-again')).toHaveCount(1)

      // The edited draft is checked under a key of its own, as a new check.
      await stale.getByTestId('complexity-suggestions-impact-check-again').click()
      await expect.poll(() => tested.length).toBe(2)
      await expect(page).toHaveURL(/[?&]check=chk-2(&|$)/)
      const first = tested[0] as { draft_key: string; examples: { text: string }[] }
      const again = tested[1] as { draft_key: string; examples: { text: string }[] }
      expect(again.examples.map((example) => example.text)).toEqual(['Diagnose and fix a basic compiler error from its message'])
      expect(first.examples.map((example) => example.text)).toEqual(['Diagnose and fix a basic syntax error from its message'])
      expect(again.draft_key).toMatch(/^[0-9a-f]{16}$/)
      expect(again.draft_key).not.toBe(first.draft_key)
    })

    test('should not put a check started before leaving the router in the next page\'s URL, and should cancel it', async ({ page }) => {
      // Registered after beforeEach, so it answers first: the start is held
      // until the router's page was left.
      const cancelled: string[] = []
      await page.route(
        (url) => /\/suggestions\/impact-examples\/[^/]+\/cancel$/.test(url.pathname),
        (route) => {
          cancelled.push(new URL(route.request().url()).pathname)
          return route.fulfill({ status: 200, json: { id: 'chk-1', status: 'cancelled' } })
        },
      )
      let release: () => void = () => {}
      const released = new Promise<void>((resolve) => {
        release = resolve
      })
      let startSeen = false
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples',
        async (route) => {
          startSeen = true
          await released
          return route.fulfill({ status: 202, json: { check_id: 'chk-1' } })
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect.poll(() => startSeen).toBe(true)

      await page.getByTestId('topbar-breadcrumb-0').click()
      await expect(page.getByTestId('model-router-detail')).toHaveCount(0)
      release()
      // Nothing on screen can reach the check any more, so it is cancelled
      // rather than left spending; the cancel is sent where the URL would have
      // been written, so once it is seen the start has been handled.
      await expect.poll(() => cancelled).toEqual(['/api/routing/model-routers/default/suggestions/impact-examples/chk-1/cancel'])
      const params = new URL(page.url()).searchParams
      expect(params.get('check')).toBeNull()
      expect(params.get('view')).toBeNull()
      expect(params.get('tab')).toBeNull()
    })

    test('should not carry a router page\'s view and check to the list', async ({ page }) => {
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/gone',
        (route) => route.fulfill({ status: 404, json: { error: { message: 'model router not found' } } }),
      )
      await page.goto('/workspace/model-routers?router=gone&tab=suggestions&view=impact&check=chk-9')
      await page.getByTestId('model-router-fetch-back-button').click({ timeout: 10000 })
      await expect(page).not.toHaveURL(/[?&]router=/)
      const params = new URL(page.url()).searchParams
      expect(params.get('view')).toBeNull()
      expect(params.get('check')).toBeNull()
      expect(params.get('tab')).toBeNull()
    })

    test('should not add part of a group that does not fit in its tier', async ({ page }) => {
      // The tier holds 59 of its 60 examples: one more fits, the group's three do not.
      const FULL = Array.from({ length: 59 }, (_, i) => `Saved simple example ${i + 1}`)
      const GROUP = {
        ...SUGGESTION,
        phrases: ['Look up a definition', 'Convert a unit of measure', 'Name the capital of a country'],
      }
      // Registered after beforeEach, so they answer first.
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default',
        (route) =>
          route.fulfill({
            json: { ...CONFIG, decision: { ...CONFIG.decision, criteria: { SIMPLE: { examples: FULL } } } },
          }),
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions',
        (route) =>
          route.fulfill({
            json: { router_id: 'default', router_version: 'examples-v1', suggestions: [GROUP], counts: { open: 1 }, enabled: true, last_run: RUN },
          }),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestions-accept-refused')).toHaveText(
        'That tier has no room for all of these examples (60 at most). Remove some to add them.',
      )
      await expect(page.getByTestId('complexity-suggestion-added-sug-code-errors')).toHaveCount(0)
      await expect(page.getByTestId('complexity-suggestions-zone-new-simple')).toHaveCount(0)
    })

    test('should say why examples cannot be accepted until the router settings load, and load them again', async ({ page }) => {
      // Without the router's status, the shipped tier lists never reach the
      // draft, so staging stays locked and the tab says why.
      let statusFails = true
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/status',
        (route) =>
          statusFails ? route.fulfill({ status: 500, json: { error: { message: 'status unavailable' } } }) : route.fallback(),
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await expect(page.getByTestId('complexity-suggestion-row-sug-code-errors')).toBeVisible({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestions-staging-waiting')).toHaveText(
        "The router's settings could not be loaded, so suggestions cannot be accepted yet.",
      )
      await expect(page.getByTestId('complexity-suggestion-accept-sug-code-errors')).toBeDisabled()
      // Retried once the status answers, the settings load and staging opens.
      statusFails = false
      await page.getByTestId('complexity-suggestions-staging-retry').click()
      await expect(page.getByTestId('complexity-suggestion-accept-sug-code-errors')).toBeEnabled({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestions-staging-waiting')).toHaveCount(0)
    })

    test('should stage a signal dropped on another tier', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      const row = page.getByTestId('complexity-suggestion-row-sug-signal-medium')
      await expect(row).toBeVisible({ timeout: 10000 })
      await row.dragTo(page.getByTestId('complexity-suggestions-zone-simple'))
      await expect(page.getByTestId('complexity-suggestion-added-sug-signal-medium')).toHaveText('Added · Simple')
      await expect(page.getByTestId('complexity-suggestion-accepted-sug-signal-medium')).toContainText('Signal added:')
      await expect(page.getByTestId('complexity-suggestions-zone-new-simple')).toHaveText('+1 new')
      // Nothing else was staged with it.
      await expect(page.getByTestId('complexity-suggestion-added-sug-code-errors')).toHaveCount(0)
    })

    test('should list signals apart from examples, set a signal to another tier, check it on the whole window, and save it', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      const row = page.getByTestId('complexity-suggestion-row-sug-signal-medium')
      await expect(row).toBeVisible({ timeout: 10000 })
      // Signals and example groups each have a section that folds.
      await expect(page.getByTestId('complexity-suggestions-section-signals')).toContainText('Signals')
      await expect(page.getByTestId('complexity-suggestions-section-signals').getByTestId('complexity-suggestion-row-sug-signal-medium')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestions-section-examples').getByTestId('complexity-suggestion-row-sug-code-errors')).toBeVisible()
      await page.getByTestId('complexity-suggestions-section-signals-toggle').click()
      await expect(row).toBeHidden()
      await page.getByTestId('complexity-suggestions-section-signals-toggle').click()
      await expect(row).toBeVisible()

      // The section names what a signal is; its rows carry no tag saying so again.
      await expect(page.getByTestId('complexity-suggestion-signal-sug-signal-medium')).toHaveCount(0)
      await expect(page.getByTestId('complexity-suggestion-proposal-sug-signal-medium')).toContainText('Medium')
      await expect(page.getByTestId('complexity-suggestion-proposal-sug-signal-medium')).toContainText('Tier signal')
      // A signal is proposed for the tier it was written for, and can go to another.
      await expect(row).toHaveAttribute('draggable', 'true')
      await page.getByTestId('complexity-suggestion-set-tier-sug-signal-medium').click()
      await page.getByTestId('complexity-suggestion-set-tier-sug-signal-medium-simple').click()
      await expect(page.getByTestId('complexity-suggestion-added-sug-signal-medium')).toHaveText('Added · Simple')
      await expect(page.getByTestId('complexity-suggestion-accepted-sug-signal-medium')).toContainText('Signal added:')
      // The tier's zone counts it as one new addition.
      await expect(page.getByTestId('complexity-suggestions-zone-new-simple')).toHaveText('+1 new')

      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-all').click()
      await expect.poll(() => tested).toEqual([
        {
          examples: [],
          signals: [{ tier: 'SIMPLE', text: 'Weigh a few dependent steps before answering' }],
          suggestion_ids: ['sug-signal-medium'],
          max_requests: 0,
          draft_key: expect.stringMatching(/^[0-9a-f]{16}$/),
        },
      ])
      await expect(page.getByTestId('complexity-suggestions-impact-summary')).toBeVisible({ timeout: 10000 })

      await page.getByTestId('complexity-suggestions-draft-apply').click()
      await expect.poll(() => saved.length).toBe(1)
      const criteria = (saved[0].decision as { criteria: Record<string, { signals: string[]; examples: string[] }> }).criteria
      // Added after the chosen tier's shipped signals, which stay; its examples
      // and the tier it was written for are untouched.
      expect(criteria.SIMPLE.signals).toEqual(['a lookup', 'Weigh a few dependent steps before answering'])
      expect(criteria.SIMPLE.examples).toEqual(['Answer a direct everyday question'])
      expect(criteria.MEDIUM.signals).toEqual(['a draft'])
      await expect.poll(() => statusCalls).toEqual([{ id: 'sug-signal-medium', status: 'accepted' }])
    })

    test('should keep a check of a signal and an example running until both are taken back', async ({ page }) => {
      // Registered after beforeEach, so they answer first: the check runs
      // until it is cancelled, and a cancel is noted as it arrives.
      let noteCancel: () => void = () => {}
      const cancelled = new Promise<'cancel'>((resolve) => (noteCancel = () => resolve('cancel')))
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1',
        (route) => route.fulfill({ json: cancels.length > 0 ? { ...CHECK_RUNNING, status: 'cancelled' } : CHECK_RUNNING }),
      )
      await page.route(
        (url) => url.pathname === '/api/routing/model-routers/default/suggestions/impact-examples/chk-1/cancel',
        (route) => {
          cancels.push('chk-1')
          noteCancel()
          return route.fulfill({ json: { ...CHECK_RUNNING, status: 'cancelled' } })
        },
      )
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestion-accept-sug-signal-medium').click({ timeout: 10000 })
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click()
      await page.getByTestId('complexity-suggestions-draft-review').click()
      await page.getByTestId('complexity-suggestions-check-sample').click()
      await expect(page.getByTestId('complexity-suggestions-impact-check-running')).toBeVisible({ timeout: 10000 })
      await page.getByTestId('complexity-suggestions-impact-back').click()
      // The example taken back, the staged signal is still what the check is
      // of, so it keeps running: the check is read again, and not cancelled.
      await page.getByTestId('complexity-suggestion-undo-sug-code-errors').click()
      await expect(page.getByTestId('complexity-suggestion-added-sug-code-errors')).toHaveCount(0)
      await expect(page.getByTestId('complexity-suggestions-draft-bar')).toBeVisible()
      // A cancel the undo caused is sent as the removal renders, so the next
      // read issued after it is visible comes after any such cancel: wait for
      // that read, or for a cancel, which stops the reads.
      const next = await Promise.race([
        page.waitForRequest((req) => req.url().endsWith('/impact-examples/chk-1')).then(
          () => 'read',
          () => 'no read',
        ),
        cancelled,
      ])
      expect(next, 'taking the example back cancelled the check').toBe('read')
      expect(cancels).toEqual([])
      expect(new URL(page.url()).searchParams.get('check')).toBe('chk-1')
      // The signal taken back too, nothing it was of is staged: it is stopped.
      await page.getByTestId('complexity-suggestion-undo-sug-signal-medium').click()
      await expect.poll(() => cancels).toEqual(['chk-1'])
      await expect.poll(() => new URL(page.url()).searchParams.get('check')).toBeNull()
    })

    test('should not accept a signal once the draft is switched off the decision model', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=configuration')
      await page.getByTestId('model-router-classifier-change-button').click({ timeout: 10000 })
      await page.getByTestId('complexity-router-classifier-option-semantic').click()
      await page.getByTestId('complexity-router-tab-suggestions').click()

      // The row's Accept is off, and says why.
      const accept = page.getByTestId('complexity-suggestion-accept-sug-signal-medium')
      await expect(accept).toBeDisabled({ timeout: 10000 })
      await expect(accept).toHaveAttribute('title', 'Signals can be accepted only while the classifier is the decision model.')

      // Accept on a selection holding only the signal refuses it, and says why.
      await page.getByTestId('complexity-suggestion-select-sug-signal-medium').click()
      await page.getByTestId('complexity-suggestions-bulk-accept').click()
      await expect(page.getByTestId('complexity-suggestions-accept-refused')).toHaveText(
        'Signals can be accepted only while the classifier is the decision model.',
      )
      await expect(page.getByTestId('complexity-suggestion-added-sug-signal-medium')).toHaveCount(0)
      // Nothing was added to any list: no tier counts a new entry.
      await expect(page.getByTestId('complexity-suggestions-zone-new-medium')).toHaveCount(0)
      expect(saved).toEqual([])
    })

    test('should offer Apply for phrases kept after the draft moves back to the decision model', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=configuration')
      await page.getByTestId('model-router-classifier-change-button').click({ timeout: 10000 })
      await page.getByTestId('complexity-router-classifier-option-semantic').click()
      await page.getByTestId('complexity-router-tab-suggestions').click()
      await page.getByTestId('complexity-suggestion-accept-sug-code-errors').click({ timeout: 10000 })
      await expect(page.getByTestId('complexity-suggestion-added-sug-code-errors')).toBeVisible()

      // Back on the decision model the staged phrases stay in the draft, and
      // with no examples staged there is nothing to test, so Apply is offered.
      await page.getByTestId('model-router-tab-configuration').click()
      await page.getByTestId('model-router-classifier-change-button').click()
      await page.getByTestId('complexity-router-classifier-option-decision').click()
      await page.getByTestId('complexity-router-tab-suggestions').click()
      await expect(page.getByTestId('complexity-suggestions-draft-message')).toHaveText('1 group added from Suggestions. Not live yet.')
      await expect(page.getByTestId('complexity-suggestions-draft-apply')).toBeVisible()
      await expect(page.getByTestId('complexity-suggestions-draft-review')).toHaveCount(0)
    })

    test('should ask for the embedding model in the suggestion settings', async ({ page }) => {
      await page.goto('/workspace/model-routers?router=default&tab=suggestions')
      await page.getByTestId('complexity-suggestions-settings-button').click({ timeout: 10000 })
      const sheet = page.getByTestId('complexity-suggestions-settings-sheet')
      await expect(sheet.getByTestId('complexity-suggestions-embedding-section')).toBeVisible()
      await expect(sheet.getByTestId('complexity-suggestions-enabled-label')).toHaveText('Example suggestions')
      await expect(sheet.getByTestId('complexity-suggestions-embedding-model-label')).toHaveText('Embedding model')
    })
  })
})
