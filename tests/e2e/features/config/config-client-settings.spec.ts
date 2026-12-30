import { coreConfigApi } from '../../core/actions/api'
import { expect, test } from '../../core/fixtures/base.fixture'
import type { Page, WebSocketRoute } from '@playwright/test'
import { existsSync } from 'node:fs'
import { resolve } from 'node:path'
import { ConfigSettingsState } from './pages/config-settings.page'
import { waitForNetworkIdle } from '../../core/utils/test-helpers'
import { DefaultCoreConfig } from '../../../../ui/lib/types/coreConfigDefaults'

test.describe('Skills marketplace URL settings', () => {
  test.use({ skipAutoLogin: true })

  for (const state of [
    { name: 'missing URL', git: true, baseUrl: '' },
    { name: 'missing Git', git: false, baseUrl: 'https://skills.example/prefix' },
    { name: 'configured URL', git: true, baseUrl: 'https://skills.example/prefix' },
  ]) {
    test(`marketplace registration follows ${state.name}`, async ({ page }) => {
      let savedURL = state.baseUrl
      await page.route('https://getbifrost.ai/latest-release', route => route.fulfill({ json: { name: '1.0.0' } }))
      await page.route('**/api/**', async route => {
        const path = new URL(route.request().url()).pathname
        if (path === '/api/config') {
          if (route.request().method() === 'PUT') {
            const payload = route.request().postDataJSON() as { client_config: { skills_external_client_url: { value: string } } }
            savedURL = payload.client_config.skills_external_client_url.value
            await route.fulfill({ json: { message: 'Configuration updated successfully' } })
            return
          }
          await route.fulfill({ json: {
            client_config: { ...DefaultCoreConfig, enforce_auth_on_inference: false, skills_external_client_url: { value: savedURL } },
            auth_config: null, framework_config: {}, is_db_connected: true,
            is_git_available: state.git, skills_marketplace_base_url: savedURL, metadata: {},
          } })
        } else if (path === '/api/version') {
          await route.fulfill({ json: '1.0.0' })
        } else if (path === '/api/session/is-auth-enabled') {
          await route.fulfill({ json: { is_auth_enabled: false, has_valid_token: false, auth_type: 'none', inference_auth_enforced: false } })
        } else if (path === '/api/skills') {
          await route.fulfill({ json: { skills: [{
            id: 'url-fixture', name: 'url-fixture', description: 'Marketplace URL fixture',
            latest_version: '1.0.0', highest_version: '1.0.0', file_count: 0,
            created_at: '2026-10-14T00:00:00Z', updated_at: '2026-10-14T00:00:00Z',
          }], total: 1, limit: 20, offset: 0 } })
        } else if (path === '/api/skills/all/version') {
          await route.fulfill({ json: { version: '0.0.0' } })
        } else {
          await route.fulfill({ json: {} })
        }
      })
      await page.goto('/workspace/skills-repo')
      const register = page.getByTestId('skill-marketplace-register-btn')
      await expect(page.getByTestId('skill-download-all-btn')).toBeEnabled()
      if (state.git && state.baseUrl) {
        await expect(register).toBeEnabled()
        await register.click()
        await expect(page.getByTestId('skill-copy-marketplace-claude-desktop')).toContainText(`${state.baseUrl}/api/skills/serve/claude-code.git`)
        await expect(page.getByTestId('skill-copy-marketplace-codex')).toContainText(`${state.baseUrl}/api/skills/serve/codex`)
      } else {
        await expect(register).toBeDisabled()
        if (state.git) {
          await page.getByTestId('skill-marketplace-disabled-trigger').hover()
          await page.getByTestId('skill-marketplace-settings-link').first().click()
          await expect(page).toHaveURL(/\/workspace\/config\/skills$/)
          await expect(page.getByTestId('skills-external-client-url-input')).toBeVisible()
          await page.goto('/workspace/skills-repo')
        }
      }
      const settingsLink = page.getByTestId('sidebar-subitem-link-skills-settings')
      await expect(settingsLink).toBeVisible()
      await page.getByTestId('sidebar-item-btn-skills').click()
      await expect(settingsLink).not.toBeVisible()
      await page.getByTestId('sidebar-item-btn-skills').click()
      await page.getByTestId('sidebar-subitem-link-skills-settings').click()
      await expect(page).toHaveURL(/\/workspace\/config\/skills$/)
      await expect(page.getByTestId('sidebar-item-btn-skills')).toHaveClass(/text-primary/)
      await expect(page.getByTestId('sidebar-item-btn-settings')).not.toHaveClass(/text-primary/)
      await expect(page.getByTestId('skills-external-client-url-input')).toHaveValue(state.baseUrl)
      await expect(page.getByTestId('skills-settings-save-btn')).toBeDisabled()
      await page.getByTestId('skills-external-client-url-input').fill('https://updated-skills.example')
      await page.getByTestId('skills-settings-save-btn').click()
      await expect.poll(() => savedURL).toBe('https://updated-skills.example')
      await page.reload()
      await expect(page.getByTestId('skills-external-client-url-input')).toHaveValue('https://updated-skills.example')
    })
  }
})

// Mock an unconfigured instance so the checklist is incomplete and would be visible.
// disable_onboarding is read per request, so a test can flip it between loads.
async function mockUnconfiguredInstance(page: Page, state = { disableOnboarding: false }) {
  await page.route('**/api/**', async route => {
    const path = new URL(route.request().url()).pathname
    if (path === '/api/config') {
      await route.fulfill({ json: {
        client_config: { ...DefaultCoreConfig, enforce_auth_on_inference: false, allowed_origins: [] },
        auth_config: null,
        framework_config: {}, is_db_connected: true, metadata: {},
        disable_onboarding: state.disableOnboarding,
      } })
    } else if (path === '/api/version') {
      await route.fulfill({ json: '1.0.0' })
    } else if (path === '/api/session/is-auth-enabled') {
      await route.fulfill({ json: { is_auth_enabled: false, has_valid_token: false, auth_type: 'none', inference_auth_enforced: false } })
    } else if (path === '/api/keys') {
      await route.fulfill({ json: [] })
    } else {
      await route.fulfill({ json: {} })
    }
  })
}

test.describe('Onboarding widget snooze', () => {
  test.use({ skipAutoLogin: true })

  test('checklist reads one virtual key on load and after a change notification', async ({ page }) => {
    test.skip(!existsSync(resolve(__dirname, '../../../../ui/app/enterprise')), 'Virtual-key checklist requires an enterprise UI build')
    const queries: URL[] = []
    let socket: WebSocketRoute | undefined
    await page.routeWebSocket('**/ws*', ws => { socket = ws })
    await mockUnconfiguredInstance(page)
    await page.route('**/api/scim/providers', route => route.fulfill({ json: { providers: [] } }))
    await page.route('**/api/governance/users/me/permissions', route => route.fulfill({ json: {
      permissions: { VirtualKeys: { View: true }, Governance: { View: true }, UserProvisioning: { View: true } },
      role_dac: 'all_data',
    } }))
    await page.route('**/api/governance/virtual-keys*', async route => {
      queries.push(new URL(route.request().url()))
      await route.fulfill({ json: { virtual_keys: [], count: 0, total_count: 45087, limit: 1, offset: 0 } })
    })
    await page.goto('/workspace/config/client-settings')
    await expect(page.getByTestId('onboarding-step-virtual-keys')).toBeVisible()
    await expect.poll(() => queries.length).toBeGreaterThan(0)
    await expect.poll(() => socket !== undefined).toBe(true)
    expect(queries.every(url => url.searchParams.get('limit') === '1' && url.searchParams.get('offset') === '0')).toBe(true)

    await page.getByTestId('onboarding-widget-close').click()
    const count = queries.length
    socket!.send(JSON.stringify({ type: 'store_update', tags: ['VirtualKeys'] }))
    await expect.poll(() => queries.length).toBeGreaterThan(count)
    expect(queries.every(url => url.searchParams.get('limit') === '1' && url.searchParams.get('offset') === '0')).toBe(true)
  })

  test('remind me later opens a picker above the widget and snoozes it', async ({ page }) => {
    await mockUnconfiguredInstance(page)
    await page.goto('/workspace/config/client-settings')

    await page.getByTestId('onboarding-later').click()
    // The popover is portaled to body, so it must stack above the widget card.
    // A non-forced click fails if the card covers the option.
    await page.getByTestId('onboarding-remind-tomorrow').click({ timeout: 5000 })
    await expect(page.getByTestId('onboarding-later')).not.toBeVisible()
    const cookies = await page.context().cookies()
    expect(cookies.some(c => c.name === 'bifrost_onboarding_remind_at')).toBe(true)
  })

  test('disable_onboarding from config.json hides the checklist on an incomplete instance', async ({ page }) => {
    const state = { disableOnboarding: false }
    await mockUnconfiguredInstance(page, state)
    // Positive control on the same page and mock: the widget renders while the flag is off.
    await page.goto('/workspace/config/client-settings')
    await expect(page.getByTestId('onboarding-later')).toBeVisible()

    state.disableOnboarding = true
    const configLoaded = page.waitForResponse(res => new URL(res.url()).pathname === '/api/config')
    await page.reload()
    await configLoaded
    await expect(page.getByTestId('onboarding-later')).toHaveCount(0)
  })
})

test.describe('Client Settings', () => {
  // Run all config tests serially to avoid parallel writes to the same config/store
  test.describe.configure({ mode: 'serial' })

  let originalState: ConfigSettingsState

  test.beforeEach(async ({ configSettingsPage }) => {
    await configSettingsPage.goto('client-settings')
    // Capture original state for restoration
    originalState = await configSettingsPage.getCurrentSettings('client-settings')
  })

  test.afterEach(async ({ configSettingsPage }) => {
    // Restore original settings
    if (originalState) {
      await configSettingsPage.restoreSettings(originalState)
    }
  })

  test('should display client settings controls', async ({ configSettingsPage }) => {
    // Check for main controls
    await expect(configSettingsPage.dropExcessRequestsSwitch).toBeVisible()
    await expect(configSettingsPage.disableDBPingsSwitch).toBeVisible()
  })

  test('should display async job result TTL input when available', async ({ configSettingsPage }) => {
    const isVisible = await configSettingsPage.asyncJobResultTtlInput.isVisible().catch(() => false)
    if (isVisible) {
      await expect(configSettingsPage.asyncJobResultTtlInput).toBeVisible()
    } else {
      test.skip(true, 'Async job result TTL not available')
    }
  })

  test('should toggle drop excess requests', async ({ configSettingsPage }) => {
    const initialState = await configSettingsPage.getSwitchState(configSettingsPage.dropExcessRequestsSwitch)

    await configSettingsPage.toggleDropExcessRequests()

    const newState = await configSettingsPage.getSwitchState(configSettingsPage.dropExcessRequestsSwitch)
    expect(newState).toBe(!initialState)

    // Verify changes are pending
    const hasChanges = await configSettingsPage.hasPendingChanges()
    expect(hasChanges).toBe(true)
  })

  test('should save and persist drop excess requests toggle', async ({ configSettingsPage }) => {
    const initialState = await configSettingsPage.getSwitchState(configSettingsPage.dropExcessRequestsSwitch)

    await configSettingsPage.toggleDropExcessRequests()
    await configSettingsPage.saveSettings()
    await configSettingsPage.goto('client-settings')

    const expectedState = !initialState
    await expect(configSettingsPage.dropExcessRequestsSwitch).toHaveAttribute(
      'data-state',
      expectedState ? 'checked' : 'unchecked'
    )
  })

  test('should toggle disable DB pings', async ({ configSettingsPage }) => {
    const initialState = await configSettingsPage.getSwitchState(configSettingsPage.disableDBPingsSwitch)

    await configSettingsPage.toggleDisableDBPings()

    const newState = await configSettingsPage.getSwitchState(configSettingsPage.disableDBPingsSwitch)
    expect(newState).toBe(!initialState)
  })

  test('should save and persist disable DB pings toggle', async ({ configSettingsPage }) => {
    const initialState = await configSettingsPage.getSwitchState(configSettingsPage.disableDBPingsSwitch)

    await configSettingsPage.toggleDisableDBPings()
    await configSettingsPage.saveSettings()
    await configSettingsPage.goto('client-settings')

    const expectedState = !initialState
    await expect(configSettingsPage.disableDBPingsSwitch).toHaveAttribute(
      'data-state',
      expectedState ? 'checked' : 'unchecked'
    )
  })

  // The switch shows the User-Agent as on; the stored field is its opposite, disable_bifrost_user_agent.
  test('should save and persist the Bifrost User-Agent switch', async ({ configSettingsPage, request }) => {
    const original = (await coreConfigApi.get(request)).client_config.disable_bifrost_user_agent ?? false
    try {
      const uaSwitch = configSettingsPage.bifrostUserAgentSwitch
      await expect(uaSwitch).toBeVisible()
      await expect(configSettingsPage.page.getByText('bifrost/<version>')).toBeVisible()

      for (const sendUserAgent of [!(await configSettingsPage.getSwitchState(uaSwitch)), true]) {
        if ((await configSettingsPage.getSwitchState(uaSwitch)) !== sendUserAgent) {
          await uaSwitch.click()
          await configSettingsPage.saveSettings()
        }
        await expect
          .poll(async () => (await coreConfigApi.get(request)).client_config.disable_bifrost_user_agent ?? false)
          .toBe(!sendUserAgent)

        await configSettingsPage.goto('client-settings')
        await expect(uaSwitch).toHaveAttribute('data-state', sendUserAgent ? 'checked' : 'unchecked')
      }
    } finally {
      await coreConfigApi.updateClientConfig(request, { disable_bifrost_user_agent: original })
    }
  })

  test('should save and persist extra fields placement', async ({ configSettingsPage, page }) => {
    await expect(configSettingsPage.extraFieldsPlacementSelect).toBeVisible()

    // Start from whatever the gateway stores, switch to the other value, and put the original back.
    const stored = await page.request.get('/api/config?from_db=true')
    expect(stored.status(), await stored.text()).toBe(200)
    const original: 'body' | 'headers' = (await stored.json()).client_config.extra_fields_placement === 'headers' ? 'headers' : 'body'
    const target: 'body' | 'headers' = original === 'body' ? 'headers' : 'body'
    const label = (value: 'body' | 'headers') => (value === 'body' ? /Body/ : /Headers/)

    await expect(configSettingsPage.extraFieldsPlacementSelect).toHaveText(label(original))
    try {
      await configSettingsPage.selectExtraFieldsPlacement(target)
      // Headers mode spells out which fields are dropped; Body mode hides the note.
      if (target === 'headers') {
        await expect(configSettingsPage.extraFieldsPlacementDroppedNote).toBeVisible()
      } else {
        await expect(configSettingsPage.extraFieldsPlacementDroppedNote).not.toBeVisible()
      }
      expect(await configSettingsPage.hasPendingChanges()).toBe(true)
      await configSettingsPage.saveSettings()

      const saved = await page.request.get('/api/config?from_db=true')
      expect(saved.status(), await saved.text()).toBe(200)
      expect((await saved.json()).client_config.extra_fields_placement).toBe(target)

      await configSettingsPage.goto('client-settings')
      await expect(configSettingsPage.extraFieldsPlacementSelect).toHaveText(label(target))
    } finally {
      // restoreSettings only covers switches and number inputs, so put the original select value back here.
      await configSettingsPage.goto('client-settings')
      if (!label(original).test((await configSettingsPage.extraFieldsPlacementSelect.textContent()) ?? '')) {
        await configSettingsPage.selectExtraFieldsPlacement(original)
        await configSettingsPage.saveSettings()
      }
    }
  })

  test('should save the Bifrost URL', async ({ configSettingsPage, request }) => {
    const original = (await coreConfigApi.get(request)).client_config.bifrost_url ?? ''
    try {
      await configSettingsPage.goto('client-settings')
      const input = configSettingsPage.page.getByTestId('client-settings-bifrost-url-input')
      await expect(input).toBeVisible()

      await input.fill('https://gateway.e2e.example')
      await configSettingsPage.saveSettings()
      await expect
        .poll(async () => {
          const value = (await coreConfigApi.get(request)).client_config.bifrost_url
          if (typeof value === 'string') return value
          return value !== null && typeof value === 'object' && 'value' in value ? value.value : undefined
        })
        .toBe('https://gateway.e2e.example')

      await configSettingsPage.page.reload()
      await expect(input).toHaveValue('https://gateway.e2e.example')
    } finally {
      await coreConfigApi.updateClientConfig(request, { bifrost_url: original })
    }
  })

  test('should save the OpenAPI URL to the framework config', async ({ configSettingsPage, request }) => {
    const original = String((await coreConfigApi.get(request)).framework_config.openapi_url ?? '')
    try {
      await configSettingsPage.goto('client-settings')
      const input = configSettingsPage.page.getByTestId('client-settings-openapi-url-input')
      await expect(input).toHaveValue(original)

      await input.fill('openapi.json')
      await configSettingsPage.saveSettings()
      await expect.poll(async () => (await coreConfigApi.get(request)).framework_config.openapi_url).toBe('openapi.json')

      await configSettingsPage.page.reload()
      await expect(input).toHaveValue('openapi.json')
    } finally {
      await coreConfigApi.updateFrameworkConfig(request, { openapi_url: original })
    }
  })

  // The form checks both URLs with the server's rules and shows the error beside
  // the field, so an invalid value never reaches PUT /api/config.
  test('should refuse invalid Bifrost and OpenAPI URLs inline', async ({ configSettingsPage, request }) => {
    const before = await coreConfigApi.get(request)
    const page = configSettingsPage.page
    const bifrostURL = page.getByTestId('client-settings-bifrost-url-input')
    const openAPIURL = page.getByTestId('client-settings-openapi-url-input')
    const bifrostURLError = page.getByTestId('client-settings-bifrost-url-error')
    const openAPIURLError = page.getByTestId('client-settings-openapi-url-error')

    await bifrostURL.fill('https://gateway.e2e.example/?token=1')
    await expect(bifrostURLError).toBeVisible()
    await expect(bifrostURL).toHaveAttribute('aria-invalid', 'true')
    await expect(configSettingsPage.saveBtn).toBeDisabled()

    await bifrostURL.fill('https://gateway.e2e.example')
    await expect(bifrostURLError).toHaveCount(0)

    await openAPIURL.fill('../openapi.json')
    await expect(openAPIURLError).toBeVisible()
    await expect(openAPIURL).toHaveAttribute('aria-invalid', 'true')
    await expect(configSettingsPage.saveBtn).toBeDisabled()

    await openAPIURL.fill('/etc/openapi.json')
    await expect(openAPIURLError).toBeVisible()

    await openAPIURL.fill('specs/openapi.json')
    await expect(openAPIURLError).toHaveCount(0)
    await expect(configSettingsPage.saveBtn).toBeEnabled()

    const after = await coreConfigApi.get(request)
    expect(after.client_config.bifrost_url).toEqual(before.client_config.bifrost_url)
    expect(after.framework_config.openapi_url).toEqual(before.framework_config.openapi_url)
  })
})

test.describe('Auto mode classifier model picker', () => {
  test.use({ skipAutoLogin: true })

  test('checks the exact custom classifier name before offering it', async ({ page }) => {
    await mockUnconfiguredInstance(page, { disableOnboarding: true })
    await page.route('**/api/providers', route => route.fulfill({ json: { providers: [{ name: 'openrouter' }] } }))
    await page.route('**/api/models?**', route => {
      const params = new URL(route.request().url()).searchParams
      const supported = params.get('classifier_score') === 'true' && params.get('query') === 'team/deployment'
      return route.fulfill({ json: { models: [], total: 0, classifier_score_supported: supported } })
    })
    await page.goto('/workspace/config/client-settings')
    await page.getByTestId('client-settings-classifier-provider').click()
    await page.getByRole('option', { name: /openrouter/i }).click()
    const picker = page.getByTestId('client-settings-classifier')
    await picker.click()
    const search = page.getByPlaceholder('Search models...')
    await search.fill('team/deployment')
    await expect(page.getByRole('option', { name: /Use team\/deployment/i })).toBeVisible()
    const response = page.waitForResponse(res => new URL(res.url()).searchParams.get('query') === 'embed-only')
    await search.fill('embed-only')
    await response
    await expect(page.getByRole('option', { name: /Use embed-only/i })).toHaveCount(0)
    await search.fill('team/deployment')
    await page.getByRole('option', { name: /Use team\/deployment/i }).click()
    await expect(picker).toContainText('team/deployment')
  })

  test('preserves the model namespace under the selected provider', async ({ page }) => {
    await mockUnconfiguredInstance(page, { disableOnboarding: true })
    await page.route('**/api/providers', route => route.fulfill({ json: { providers: [{ name: 'openrouter' }] } }))
    const model = 'anthropic/claude-sonnet-4'
    await page.route('**/api/models?**', route => {
      const provider = new URL(route.request().url()).searchParams.get('provider')
      return route.fulfill({ json: { models: provider === 'openrouter' ? [{ provider, name: model }] : [], total: provider === 'openrouter' ? 1 : 0 } })
    })
    await page.goto('/workspace/config/client-settings')
    for (const field of ['classifier', 'reviewer']) {
      const picker = page.getByTestId('client-settings-' + field)
      await expect(picker).toBeDisabled()
      await page.getByTestId('client-settings-' + field + '-provider').click()
      await page.getByRole('option', { name: /openrouter/i }).click()
      await picker.click()
      await page.getByRole('option').filter({ hasText: model }).first().click()
      await expect(picker).toContainText(model)
    }
    const saving = page.waitForRequest(req => req.method() === 'PUT' && new URL(req.url()).pathname === '/api/config')
    await page.getByTestId('client-settings-save-btn').click()
    expect((await saving).postDataJSON().client_config.safeguards_classifier).toEqual({
      classifier: { provider: 'openrouter', model },
      reviewer: { provider: 'openrouter', model },
    })
  })

  test('saves a typed threshold beside the pair, leaves an empty one unset and holds save outside 1 to 100', async ({ page }) => {
    await mockUnconfiguredInstance(page, { disableOnboarding: true })
    await page.route('**/api/providers', route => route.fulfill({ json: { providers: [{ name: 'openrouter' }] } }))
    const model = 'anthropic/claude-sonnet-4'
    await page.route('**/api/models?**', route => {
      const provider = new URL(route.request().url()).searchParams.get('provider')
      return route.fulfill({ json: { models: provider === 'openrouter' ? [{ provider, name: model }] : [], total: provider === 'openrouter' ? 1 : 0 } })
    })
    await page.goto('/workspace/config/client-settings')
    await waitForNetworkIdle(page)
    for (const field of ['classifier', 'reviewer']) {
      const picker = page.getByTestId('client-settings-' + field)
      await page.getByTestId('client-settings-' + field + '-provider').click()
      await page.getByRole('option', { name: /openrouter/i }).click()
      await picker.click()
      await page.getByRole('option').filter({ hasText: model }).first().click()
    }
    const classifierThreshold = page.getByTestId('client-settings-classifier-threshold')
    const reviewerThreshold = page.getByTestId('client-settings-reviewer-threshold')
    await expect(classifierThreshold).toHaveAttribute('placeholder', '50')
    await expect(reviewerThreshold).toHaveAttribute('placeholder', '50')
    const save = page.getByTestId('client-settings-save-btn')
    for (const outside of ['0', '101', '20.5']) {
      await classifierThreshold.fill(outside)
      await expect(save, 'classifier threshold ' + outside).toBeDisabled()
    }
    await classifierThreshold.fill('20')
    await expect(save).toBeEnabled()
    const saving = page.waitForRequest(req => req.method() === 'PUT' && new URL(req.url()).pathname === '/api/config')
    await save.click()
    const saved = (await saving).postDataJSON().client_config
    expect(saved.safeguards_classifier).toEqual({
      classifier: { provider: 'openrouter', model },
      reviewer: { provider: 'openrouter', model },
    })
    expect(saved.safeguards_classifier_threshold).toBe(20)
    expect(saved.safeguards_reviewer_threshold ?? null).toBeNull()
  })
})
