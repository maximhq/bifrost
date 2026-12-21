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

  test('should send only target_selection when a classifier router keeps the requested model', async ({ page }) => {
    const sheet = await openRouterSheet(page, 'support')
    const keep = sheet.getByTestId('model-router-routing-keep-inbound-model-switch')
    await expect(keep).toHaveAttribute('aria-checked', 'false')
    await keep.click()
    await page.getByTestId('model-router-sheet-save-button').click()
    await expect.poll(() => routingBodies.length).toBe(1)
    expect(routingBodies[0]).toEqual({ target_selection: ['inbound_model'] })
    await expect(page.getByTestId('model-router-sheet')).toHaveCount(0)
    expect(targetBodies).toHaveLength(0)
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
