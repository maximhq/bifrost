import { expect, test } from '../../core/fixtures/base.fixture'
import type { Request } from '@playwright/test'
import {
  createDecisionAnalyzerConfig,
  createModelsListing,
  createOmlxCustomProvider,
  NIMBLE_OMLX_CATALOG_MODELS,
  NIMBLE_OMLX_PROVIDER,
  STALE_NIMBLE_DEFAULT,
} from './decision-models.data'

// The analyzer config, the provider list and the model listing are mocked, so
// these specs pin the picker's own behaviour: selecting a custom provider built
// on the oMLX base must not seed a name-based default model, and once the
// provider's catalog is listed, the picker must use a model from that catalog.
test.describe('Custom oMLX decision model selection', () => {
  let catalogModels: string[] = []
  // Every /api/models provider param seen, recorded before any route filtering,
  // so a query for the wrong provider is visible at assert time.
  let modelRequestProviders: (string | null)[] = []

  test.beforeEach(async ({ page }) => {
    catalogModels = []
    modelRequestProviders = []
    page.on('request', (request: Request) => {
      const url = new URL(request.url())
      if (url.pathname === '/api/models') modelRequestProviders.push(url.searchParams.get('provider'))
    })
    await page.route(
      (url) => url.pathname === '/api/routing/complexity-analyzer-config',
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue()
        await route.fulfill({ json: createDecisionAnalyzerConfig() })
      },
    )
    await page.route(
      (url) => url.pathname === '/api/providers',
      async (route) => {
        if (route.request().method() !== 'GET') return route.continue()
        const response = await route.fetch()
        const body = await response.json()
        body.providers = [
          ...(body.providers ?? []).filter((p: { name: string }) => p.name !== NIMBLE_OMLX_PROVIDER),
          createOmlxCustomProvider(),
        ]
        await route.fulfill({ response, json: body })
      },
    )
    await page.route(
      (url) => url.pathname === '/api/models',
      async (route) => {
        const params = new URL(route.request().url()).searchParams
        if (params.get('provider') !== NIMBLE_OMLX_PROVIDER) return route.continue()
        const listing = createModelsListing(catalogModels) as { models: { name: string; provider: string }[]; total: number }
        await route.fulfill({ json: listing })
      },
    )
  })

  // The page polls /api/providers; a poll still inside route.fetch when the page
  // closes would otherwise fail the test.
  test.afterEach(async ({ page }) => {
    await page.unrouteAll({ behavior: 'ignoreErrors' })
  })

  test('should start the decision model empty when a custom oMLX provider is selected', async ({ decisionModelsPage }) => {
    // With nothing listed, whatever the picker shows after the provider switch is
    // the default it seeded. A custom provider on the oMLX base seeds nothing.
    catalogModels = []
    await decisionModelsPage.goto()
    await decisionModelsPage.openDecisionSheet()
    await decisionModelsPage.selectProvider(NIMBLE_OMLX_PROVIDER)

    await expect(decisionModelsPage.modelSelect).toContainText('Select a model')
    await expect(decisionModelsPage.modelSelect).not.toContainText(STALE_NIMBLE_DEFAULT)
  })

  test('should fill the decision model from the custom oMLX provider catalog', async ({ page, decisionModelsPage }) => {
    catalogModels = NIMBLE_OMLX_CATALOG_MODELS
    await decisionModelsPage.goto()
    await decisionModelsPage.openDecisionSheet()
    // Only the requests the switch itself causes must target the picked
    // provider; opening the sheet may query the preconfigured one.
    const requestsBeforeSwitch = modelRequestProviders.length
    await decisionModelsPage.selectProvider(NIMBLE_OMLX_PROVIDER)
    const switchRequests = () => modelRequestProviders.slice(requestsBeforeSwitch)

    // The empty default is replaced by the provider's own first listed model.
    await expect(decisionModelsPage.modelSelect).toContainText(NIMBLE_OMLX_CATALOG_MODELS[0])
    // The catalog was actually requested with the selected provider, and with
    // no other provider, even though the mock only answers this one.
    await expect
      .poll(() => switchRequests().filter((provider) => provider === NIMBLE_OMLX_PROVIDER).length)
      .toBeGreaterThan(0)
    expect(switchRequests().every((provider) => provider === NIMBLE_OMLX_PROVIDER)).toBe(true)

    // The catalog models are offered for an explicit choice as well.
    await decisionModelsPage.openModelList()
    await expect(page.getByRole('option', { name: NIMBLE_OMLX_CATALOG_MODELS[1] })).toBeVisible()
    await decisionModelsPage.closeModelList()
  })
})
