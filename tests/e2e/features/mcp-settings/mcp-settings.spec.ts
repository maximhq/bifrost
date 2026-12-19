import { coreConfigApi } from '../../core/actions/api'
import { expect, test } from '../../core/fixtures/base.fixture'

test.describe('MCP Settings', () => {
  test.beforeEach(async ({ mcpSettingsPage }) => {
    await mcpSettingsPage.goto()
  })

  test('should display MCP settings page', async ({ mcpSettingsPage }) => {
    await expect(mcpSettingsPage.mcpSettingsView).toBeVisible()
  })

  test('should display MCP settings form fields', async ({ mcpSettingsPage }) => {
    await expect(mcpSettingsPage.page.getByLabel('Max Agent Depth')).toBeVisible()
    await expect(mcpSettingsPage.page.getByLabel('Tool Execution Timeout (seconds)')).toBeVisible()
  })

  test('should keep every row input the same width however long its description is', async ({ mcpSettingsPage }) => {
    const widths: number[] = []
    for (const testId of [
      'mcp-agent-depth-input',
      'mcp-tool-timeout-input',
      'mcp-tool-sync-interval-input',
      'mcp-max-instructions-per-client-input',
      'mcp-max-instructions-total-input',
    ]) {
      const input = mcpSettingsPage.page.getByTestId(testId)
      await expect(input).toBeVisible()
      widths.push((await input.boundingBox())?.width ?? 0)
    }
    expect(widths[0]).toBeGreaterThan(0)
    expect(widths).toEqual(widths.map(() => widths[0]))
  })

  test('should have save button disabled when no changes', async ({ mcpSettingsPage }) => {
    await expect(mcpSettingsPage.saveBtn).toBeVisible()
    await expect(mcpSettingsPage.saveBtn).toBeDisabled()
  })

  test.describe('Code Mode Limits', () => {
    // Every test here rewrites the shared mcp_code_mode_limits, so they must not interleave.
    test.describe.configure({ mode: 'serial' })
    let originalLimits: unknown

    test.beforeEach(async ({ request }) => {
      originalLimits = (await coreConfigApi.get(request)).client_config.mcp_code_mode_limits
    })

    test.afterEach(async ({ request }) => {
      await coreConfigApi.updateClientConfig(request, { mcp_code_mode_limits: originalLimits ?? {} })
    })

    test('should keep code mode settings collapsed until opened', async ({ mcpSettingsPage }) => {
      await expect(mcpSettingsPage.codeModeTrigger).toBeVisible()
      await expect(mcpSettingsPage.codeModeTrigger).toHaveAttribute('aria-expanded', 'false')
      await expect(mcpSettingsPage.codeModeLimits).toBeHidden()
      await expect(mcpSettingsPage.page.getByTestId('mcp-binding-level')).toBeHidden()

      await mcpSettingsPage.openCodeModeSettings()
      await expect(mcpSettingsPage.codeModeTrigger).toHaveAttribute('aria-expanded', 'true')
      await expect(mcpSettingsPage.page.getByTestId('mcp-binding-level')).toBeVisible()
    })

    test('should show every limit with its default as the placeholder', async ({ mcpSettingsPage }) => {
      await mcpSettingsPage.openCodeModeSettings()
      const defaults: [string, string][] = [
        ['max_source_bytes', '65536'],
        ['max_steps', '1000000'],
        ['max_memory_bytes', '67108864'],
        ['max_log_bytes', '65536'],
        ['max_tool_calls', '64'],
        ['max_value_bytes', '1048576'],
        ['max_nesting_depth', '64'],
      ]
      for (const [field, placeholder] of defaults) {
        await expect(mcpSettingsPage.codeModeLimitInput(field)).toHaveAttribute('placeholder', placeholder)
      }
    })

    test('should save a limit and keep empty fields on their defaults', async ({ mcpSettingsPage, request }) => {
      await coreConfigApi.updateClientConfig(request, { mcp_code_mode_limits: {} })
      await mcpSettingsPage.goto()
      await mcpSettingsPage.openCodeModeSettings()

      await mcpSettingsPage.codeModeLimitInput('max_tool_calls').fill('200')
      await expect(mcpSettingsPage.saveBtn).toBeEnabled()
      await mcpSettingsPage.saveBtn.click()
      await mcpSettingsPage.waitForSuccessToast()

      const saved = (await coreConfigApi.get(request)).client_config.mcp_code_mode_limits as Record<string, number>
      expect(saved.max_tool_calls).toBe(200)
      expect(saved.max_steps ?? 0).toBe(0)

      await mcpSettingsPage.goto()
      await mcpSettingsPage.openCodeModeSettings()
      await expect(mcpSettingsPage.codeModeLimitInput('max_tool_calls')).toHaveValue('200')
      await expect(mcpSettingsPage.codeModeLimitInput('max_steps')).toHaveValue('')
      await expect(mcpSettingsPage.saveBtn).toBeDisabled()
    })

    test('should reject a value size below the minimum without saving', async ({ mcpSettingsPage, request }) => {
      await coreConfigApi.updateClientConfig(request, { mcp_code_mode_limits: {} })
      await mcpSettingsPage.goto()
      await mcpSettingsPage.openCodeModeSettings()

      await mcpSettingsPage.codeModeLimitInput('max_value_bytes').fill('10')
      await mcpSettingsPage.saveBtn.click()
      await expect(mcpSettingsPage.getToast('error')).toContainText('at least 1024')

      const saved = (await coreConfigApi.get(request)).client_config.mcp_code_mode_limits as Record<string, number> | undefined
      expect(saved?.max_value_bytes ?? 0).toBe(0)
    })
  })

  test.describe('Code Mode Language', () => {
    // Every test here rewrites the shared mcp_code_mode_language and binding level, so they must not interleave.
    test.describe.configure({ mode: 'serial' })
    const BAD_LANGUAGE = "mcp_code_mode_language must be 'starlark' or 'javascript'"
    let originalLanguage: unknown
    let originalBinding: unknown

    test.beforeEach(async ({ mcpSettingsPage, request }) => {
      const clientConfig = (await coreConfigApi.get(request)).client_config
      originalLanguage = clientConfig.mcp_code_mode_language
      originalBinding = clientConfig.mcp_code_mode_binding_level
      // Each test starts from the defaults, whatever a reused server stores, and the page shows them.
      await coreConfigApi.updateClientConfig(request, { mcp_code_mode_language: 'starlark', mcp_code_mode_binding_level: 'server' })
      await mcpSettingsPage.goto()
    })

    test.afterEach(async ({ request }) => {
      try {
        await coreConfigApi.updateClientConfig(request, {
          mcp_code_mode_language: originalLanguage ?? 'starlark',
          mcp_code_mode_binding_level: originalBinding ?? 'server',
        })
      } catch (error) {
        console.error('Failed to restore the code mode language and binding level:', error)
      }
    })

    test('should default the code mode language to Starlark', async ({ mcpSettingsPage, request }) => {
      expect((await coreConfigApi.get(request)).client_config.mcp_code_mode_language).toBe('starlark')
      await mcpSettingsPage.openCodeModeSettings()
      await expect(mcpSettingsPage.codeModeLanguageSelect).toBeVisible()
      await expect(mcpSettingsPage.codeModeLanguageSelect).toContainText('Starlark')
      await expect(mcpSettingsPage.codeModeExampleFile('calculator.pyi')).toBeVisible()
      await expect(mcpSettingsPage.saveBtn).toBeDisabled()
    })

    test('should save JavaScript and keep it after reload', async ({ mcpSettingsPage, request }) => {
      await mcpSettingsPage.openCodeModeSettings()
      await mcpSettingsPage.selectCodeModeLanguage('javascript')
      await expect(mcpSettingsPage.codeModeLanguageSelect).toContainText('JavaScript')
      // The example follows the saved language, not the unsaved selection.
      await expect(mcpSettingsPage.codeModeExampleFile('calculator.pyi')).toBeVisible()
      await expect(mcpSettingsPage.codeModeExampleFile('calculator.d.ts')).toHaveCount(0)
      await expect(mcpSettingsPage.saveBtn).toBeEnabled()
      await mcpSettingsPage.saveBtn.click()
      await mcpSettingsPage.waitForSuccessToast()
      expect((await coreConfigApi.get(request)).client_config.mcp_code_mode_language).toBe('javascript')
      await expect(mcpSettingsPage.codeModeExampleFile('calculator.d.ts')).toBeVisible()
      await expect(mcpSettingsPage.codeModeExampleFile('calculator.pyi')).toHaveCount(0)

      await mcpSettingsPage.goto()
      await mcpSettingsPage.openCodeModeSettings()
      await expect(mcpSettingsPage.codeModeLanguageSelect).toContainText('JavaScript')
      await expect(mcpSettingsPage.saveBtn).toBeDisabled()
    })

    test('should switch back to Starlark and save', async ({ mcpSettingsPage, request }) => {
      await coreConfigApi.updateClientConfig(request, { mcp_code_mode_language: 'javascript' })
      await mcpSettingsPage.goto()
      await mcpSettingsPage.openCodeModeSettings()
      await expect(mcpSettingsPage.codeModeLanguageSelect).toContainText('JavaScript')

      await mcpSettingsPage.selectCodeModeLanguage('starlark')
      await mcpSettingsPage.saveBtn.click()
      await mcpSettingsPage.waitForSuccessToast()
      expect((await coreConfigApi.get(request)).client_config.mcp_code_mode_language).toBe('starlark')
    })

    test('should keep the stored language when the save fails', async ({ mcpSettingsPage, page, request }) => {
      await mcpSettingsPage.openCodeModeSettings()
      await page.route('**/api/config*', async (route) => {
        if (route.request().method() !== 'PUT') {
          await route.fallback()
          return
        }
        await route.fulfill({ status: 400, json: { is_bifrost_error: true, status_code: 400, error: { message: BAD_LANGUAGE } } })
      })
      await mcpSettingsPage.selectCodeModeLanguage('javascript')
      await mcpSettingsPage.saveBtn.click()
      // The toast capitalizes the first letter of the server's message.
      await expect(mcpSettingsPage.getToast('error')).toContainText(new RegExp(BAD_LANGUAGE, 'i'))
      await page.unroute('**/api/config*')

      expect((await coreConfigApi.get(request)).client_config.mcp_code_mode_language).toBe('starlark')
      await mcpSettingsPage.goto()
      await mcpSettingsPage.openCodeModeSettings()
      await expect(mcpSettingsPage.codeModeLanguageSelect).toContainText('Starlark')
    })

    test('should show the file example of the saved language at each binding level', async ({ mcpSettingsPage, request }) => {
      await coreConfigApi.updateClientConfig(request, { mcp_code_mode_language: 'javascript', mcp_code_mode_binding_level: 'server' })
      await mcpSettingsPage.goto()
      await mcpSettingsPage.openCodeModeSettings()
      await expect(mcpSettingsPage.codeModeExampleFile('calculator.d.ts')).toBeVisible()
      await expect(mcpSettingsPage.codeModeExampleFile('calculator.pyi')).toHaveCount(0)

      await coreConfigApi.updateClientConfig(request, { mcp_code_mode_binding_level: 'tool' })
      await mcpSettingsPage.goto()
      await mcpSettingsPage.openCodeModeSettings()
      await expect(mcpSettingsPage.codeModeExampleFile('add.d.ts')).toBeVisible()
      await expect(mcpSettingsPage.codeModeExampleFile('add.pyi')).toHaveCount(0)

      await coreConfigApi.updateClientConfig(request, { mcp_code_mode_language: 'starlark' })
      await mcpSettingsPage.goto()
      await mcpSettingsPage.openCodeModeSettings()
      await expect(mcpSettingsPage.codeModeExampleFile('add.pyi')).toBeVisible()
      await expect(mcpSettingsPage.codeModeExampleFile('add.d.ts')).toHaveCount(0)
    })

    test('should keep the language when the binding level is saved', async ({ mcpSettingsPage, request }) => {
      await coreConfigApi.updateClientConfig(request, { mcp_code_mode_language: 'javascript', mcp_code_mode_binding_level: 'server' })
      await mcpSettingsPage.goto()
      await mcpSettingsPage.openCodeModeSettings()
      await mcpSettingsPage.selectCodeModeBindingLevel('tool')
      await mcpSettingsPage.saveBtn.click()
      await mcpSettingsPage.waitForSuccessToast()
      const saved = (await coreConfigApi.get(request)).client_config
      expect(saved.mcp_code_mode_binding_level).toBe('tool')
      expect(saved.mcp_code_mode_language).toBe('javascript')
    })

    // Regression: the binding level flow, with Starlark's .pyi file names.
    test('should save the tool binding level and show per-tool files after reload', async ({ mcpSettingsPage, request }) => {
      await coreConfigApi.updateClientConfig(request, { mcp_code_mode_binding_level: 'server' })
      await mcpSettingsPage.goto()
      await mcpSettingsPage.openCodeModeSettings()
      await expect(mcpSettingsPage.codeModeExampleFile('calculator.pyi')).toBeVisible()

      await mcpSettingsPage.selectCodeModeBindingLevel('tool')
      await expect(mcpSettingsPage.codeModeExampleFile('add.pyi')).toBeVisible()
      await mcpSettingsPage.saveBtn.click()
      await mcpSettingsPage.waitForSuccessToast()
      expect((await coreConfigApi.get(request)).client_config.mcp_code_mode_binding_level).toBe('tool')

      await mcpSettingsPage.goto()
      await mcpSettingsPage.openCodeModeSettings()
      await expect(mcpSettingsPage.codeModeBindingLevelSelect).toContainText('Tool-Level')
      await expect(mcpSettingsPage.codeModeExampleFile('add.pyi')).toBeVisible()
      await expect(mcpSettingsPage.saveBtn).toBeDisabled()
    })
  })

  test.describe('Saved Config Without Code Mode Language', () => {
    // These tests rewrite the shared mcp_code_mode_binding_level, so they must not interleave.
    test.describe.configure({ mode: 'serial' })
    let originalBinding: unknown

    test.beforeEach(async ({ request }) => {
      originalBinding = (await coreConfigApi.get(request)).client_config.mcp_code_mode_binding_level
      await coreConfigApi.updateClientConfig(request, { mcp_code_mode_binding_level: 'server' })
    })

    test.afterEach(async ({ request }) => {
      try {
        await coreConfigApi.updateClientConfig(request, { mcp_code_mode_binding_level: originalBinding ?? 'server' })
      } catch (error) {
        console.error('Failed to restore the code mode binding level:', error)
      }
    })

    // A client config saved before mcp_code_mode_language existed comes back without it: the page
    // loads it with nothing to save, and a save of another field sends no language but Starlark.
    test('should load and save a client config that has no code mode language', async ({ mcpSettingsPage, page, request }) => {
      await page.route('**/api/config*', async (route) => {
        if (route.request().method() !== 'GET') {
          await route.fallback()
          return
        }
        const response = await route.fetch()
        const body = await response.json()
        delete body.client_config.mcp_code_mode_language
        await route.fulfill({ response, json: body })
      })
      const sentLanguages: unknown[] = []
      page.on('request', (req) => {
        if (req.method() === 'PUT' && new URL(req.url()).pathname.endsWith('/api/config')) {
          sentLanguages.push(req.postDataJSON()?.client_config?.mcp_code_mode_language)
        }
      })

      await mcpSettingsPage.goto()
      await mcpSettingsPage.openCodeModeSettings()
      await expect(mcpSettingsPage.codeModeBindingLevelSelect).toContainText('Server-Level')
      await expect(mcpSettingsPage.saveBtn).toBeDisabled()

      await mcpSettingsPage.selectCodeModeBindingLevel('tool')
      await expect(mcpSettingsPage.saveBtn).toBeEnabled()
      await mcpSettingsPage.saveBtn.click()
      await mcpSettingsPage.waitForSuccessToast()
      expect(sentLanguages).toHaveLength(1)
      expect([undefined, 'starlark']).toContain(sentLanguages[0])
      expect((await coreConfigApi.get(request)).client_config.mcp_code_mode_binding_level).toBe('tool')
    })
  })

  test.describe('OAuth Private Network Allowlist', () => {
    // Every test here rewrites the shared mcp_oauth_private_allowlist, so they must not interleave.
    test.describe.configure({ mode: 'serial' })
    let originalAllowlist: string[]

    test.beforeEach(async ({ request }) => {
      originalAllowlist = ((await coreConfigApi.get(request)).client_config.mcp_oauth_private_allowlist as string[] | undefined) ?? []
    })

    test.afterEach(async ({ request }) => {
      await coreConfigApi.updateClientConfig(request, { mcp_oauth_private_allowlist: originalAllowlist })
    })

    test('should add an allowlist entry and persist it', async ({ mcpSettingsPage, request }) => {
      const entry = '10.20.0.0/16'
      await coreConfigApi.updateClientConfig(request, { mcp_oauth_private_allowlist: originalAllowlist.filter((e) => e !== entry) })
      await mcpSettingsPage.goto()

      await mcpSettingsPage.oauthPrivateAllowlistInput.fill(entry)
      await mcpSettingsPage.oauthPrivateAllowlistInput.press('Enter')
      await expect(mcpSettingsPage.oauthPrivateAllowlistEntry(entry)).toBeVisible()
      await expect(mcpSettingsPage.saveBtn).toBeEnabled()
      await mcpSettingsPage.saveBtn.click()
      await mcpSettingsPage.waitForSuccessToast()

      const saved = (await coreConfigApi.get(request)).client_config.mcp_oauth_private_allowlist as string[] | undefined
      expect(saved).toContain(entry)

      await mcpSettingsPage.goto()
      await expect(mcpSettingsPage.oauthPrivateAllowlistEntry(entry)).toBeVisible()
      await expect(mcpSettingsPage.saveBtn).toBeDisabled()
    })

    test('should reject a link-local entry without saving', async ({ mcpSettingsPage, request }) => {
      await mcpSettingsPage.goto()

      await mcpSettingsPage.oauthPrivateAllowlistInput.fill('169.254.169.254')
      await mcpSettingsPage.oauthPrivateAllowlistInput.press('Enter')
      await mcpSettingsPage.saveBtn.click()
      await expect(mcpSettingsPage.getToast('error')).toContainText(/mcp_oauth_private_allowlist: invalid allowlist entry/i)

      const saved = (await coreConfigApi.get(request)).client_config.mcp_oauth_private_allowlist as string[] | undefined
      expect(saved ?? []).toEqual(originalAllowlist)
    })
  })

  test.describe('OAuth Allowed Redirect URIs', () => {
    // Every test here rewrites the shared auth mode and oauth2_server_config, so they must not interleave.
    test.describe.configure({ mode: 'serial' })
    let originalAuthMode: unknown
    let originalOAuth2Config: Record<string, unknown> | undefined

    test.beforeEach(async ({ request }) => {
      const client = (await coreConfigApi.get(request)).client_config
      originalAuthMode = client.mcp_server_auth_mode
      originalOAuth2Config = client.oauth2_server_config as Record<string, unknown> | undefined
      // The field is only shown when OAuth discovery is on, which requires an issuer URL.
      await coreConfigApi.updateClientConfig(request, {
        mcp_server_auth_mode: 'both',
        oauth2_server_config: {
          issuer_url: 'https://bifrost.e2e.test',
          auth_code_ttl: 300,
          access_token_ttl: 600,
          allowed_redirect_uris: [],
        },
      })
    })

    test.afterEach(async ({ request }) => {
      await coreConfigApi.updateClientConfig(request, {
        mcp_server_auth_mode: originalAuthMode ?? 'headers',
        oauth2_server_config: originalOAuth2Config,
      })
    })

    test('should add an allowed redirect URI and persist it', async ({ mcpSettingsPage, request }) => {
      const uri = 'https://www.cursor.com/agents/mcp/oauth/callback'
      await mcpSettingsPage.goto()
      await mcpSettingsPage.advancedTrigger.click()

      await mcpSettingsPage.allowedRedirectUrisInput.fill(uri)
      await mcpSettingsPage.allowedRedirectUrisInput.press('Enter')
      await expect(mcpSettingsPage.allowedRedirectUriEntry(uri)).toBeVisible()
      await expect(mcpSettingsPage.saveBtn).toBeEnabled()
      await mcpSettingsPage.saveBtn.click()
      await mcpSettingsPage.waitForSuccessToast()

      const saved = (await coreConfigApi.get(request)).client_config.oauth2_server_config as { allowed_redirect_uris?: string[] } | undefined
      expect(saved?.allowed_redirect_uris).toEqual([uri])

      await mcpSettingsPage.goto()
      await mcpSettingsPage.advancedTrigger.click()
      await expect(mcpSettingsPage.allowedRedirectUriEntry(uri)).toBeVisible()
      await expect(mcpSettingsPage.saveBtn).toBeDisabled()
    })

    test('should save a bare wildcard and warn about it', async ({ mcpSettingsPage, request }) => {
      await mcpSettingsPage.goto()
      await mcpSettingsPage.advancedTrigger.click()
      await expect(mcpSettingsPage.allowedRedirectUrisWildcardWarning).toBeHidden()

      await mcpSettingsPage.allowedRedirectUrisInput.fill('*')
      await mcpSettingsPage.allowedRedirectUrisInput.press('Enter')
      await expect(mcpSettingsPage.allowedRedirectUrisWildcardWarning).toBeVisible()
      await mcpSettingsPage.saveBtn.click()
      await mcpSettingsPage.waitForSuccessToast()

      const saved = (await coreConfigApi.get(request)).client_config.oauth2_server_config as { allowed_redirect_uris?: string[] } | undefined
      expect(saved?.allowed_redirect_uris).toEqual(['*'])
    })

    test('should reject a partial wildcard without saving', async ({ mcpSettingsPage, request }) => {
      await mcpSettingsPage.goto()
      await mcpSettingsPage.advancedTrigger.click()

      await mcpSettingsPage.allowedRedirectUrisInput.fill('https://*.e2e.test/callback')
      await mcpSettingsPage.allowedRedirectUrisInput.press('Enter')
      await mcpSettingsPage.saveBtn.click()
      await expect(mcpSettingsPage.getToast('error')).toContainText(/allowed_redirect_uris supports only a bare "\*" wildcard/i)

      const saved = (await coreConfigApi.get(request)).client_config.oauth2_server_config as { allowed_redirect_uris?: string[] } | undefined
      expect(saved?.allowed_redirect_uris ?? []).toEqual([])
    })

    test('should show the issuer read-only with a link to Security', async ({ mcpSettingsPage, page }) => {
      await mcpSettingsPage.goto()
      await mcpSettingsPage.advancedTrigger.click()

      await expect(mcpSettingsPage.issuerUrlValue).toHaveText('https://bifrost.e2e.test')
      await mcpSettingsPage.issuerUrlSecurityLink.click()
      await expect(page).toHaveURL(/\/workspace\/config\/security/)
      await expect(mcpSettingsPage.securityIssuerUrlInput).toBeVisible()
    })

    test('should show an env issuer with its reference beside the resolved URL', async ({ mcpSettingsPage }) => {
      await mcpSettingsPage.serveIssuer({ value: 'https://bifrost.e2e.test', ref: 'env.BIFROST_ISSUER', type: 'env' })
      await mcpSettingsPage.goto()
      await mcpSettingsPage.advancedTrigger.click()

      await expect(mcpSettingsPage.issuerUrlValue).toHaveText('https://bifrost.e2e.test')
      await expect(mcpSettingsPage.issuerUrlRef).toHaveText('env.BIFROST_ISSUER')
      await expect(mcpSettingsPage.issuerUrlUnresolved).toBeHidden()
    })

    test('should show an unresolved env issuer as not resolved rather than unset', async ({ mcpSettingsPage }) => {
      await mcpSettingsPage.serveIssuer({ value: '', ref: 'env.BIFROST_ISSUER', type: 'env' })
      await mcpSettingsPage.goto()
      await mcpSettingsPage.advancedTrigger.click()

      await expect(mcpSettingsPage.issuerUrlUnresolved).toBeVisible()
      await expect(mcpSettingsPage.issuerUrlRef).toHaveText('env.BIFROST_ISSUER')
      await expect(mcpSettingsPage.issuerUrlValue).toBeHidden()
    })

    test('should show a plain issuer without a reference', async ({ mcpSettingsPage }) => {
      await mcpSettingsPage.goto()
      await mcpSettingsPage.advancedTrigger.click()

      await expect(mcpSettingsPage.issuerUrlValue).toHaveText('https://bifrost.e2e.test')
      await expect(mcpSettingsPage.issuerUrlRef).toBeHidden()
    })

    test('should refuse to clear the issuer under Security while OAuth mode is on', async ({ mcpSettingsPage, request }) => {
      await mcpSettingsPage.gotoSecurity()

      await mcpSettingsPage.securityIssuerUrlInput.fill('')
      await expect(mcpSettingsPage.securitySaveBtn).toBeEnabled()
      await mcpSettingsPage.securitySaveBtn.click()
      await expect(mcpSettingsPage.getToast('error')).toContainText(/Issuer URL is required while MCP auth mode is OAuth or Both/i)

      const saved = (await coreConfigApi.get(request)).client_config.oauth2_server_config as { issuer_url?: unknown } | undefined
      expect(JSON.stringify(saved?.issuer_url)).toContain('https://bifrost.e2e.test')
    })

    test('should warn and save a changed issuer under Security', async ({ mcpSettingsPage, request }) => {
      await mcpSettingsPage.gotoSecurity()

      await mcpSettingsPage.securityIssuerUrlInput.fill('https://gateway.e2e.test')
      await expect(mcpSettingsPage.securityIssuerUrlChangeWarning).toBeVisible()
      await mcpSettingsPage.securitySaveBtn.click()
      await expect(mcpSettingsPage.getToast('success')).toBeVisible()

      const saved = (await coreConfigApi.get(request)).client_config.oauth2_server_config as { issuer_url?: unknown } | undefined
      expect(JSON.stringify(saved?.issuer_url)).toContain('https://gateway.e2e.test')
    })

    test('should save a browser URL under Security and keep it when MCP settings save', async ({ mcpSettingsPage, request }) => {
      await mcpSettingsPage.gotoSecurity()

      await mcpSettingsPage.securityBrowserBaseUrlInput.fill('https://bifrost.corp.e2e.test')
      await mcpSettingsPage.securitySaveBtn.click()
      await expect(mcpSettingsPage.getToast('success')).toBeVisible()
      type Saved = { issuer_url?: unknown; browser_base_url?: unknown } | undefined
      let saved = (await coreConfigApi.get(request)).client_config.oauth2_server_config as Saved
      expect(JSON.stringify(saved?.browser_base_url)).toContain('https://bifrost.corp.e2e.test')
      expect(JSON.stringify(saved?.issuer_url)).toContain('https://bifrost.e2e.test')

      // MCP settings rewrite oauth2_server_config, which the server replaces whole.
      const uri = 'https://www.cursor.com/agents/mcp/oauth/callback'
      await mcpSettingsPage.goto()
      await mcpSettingsPage.advancedTrigger.click()
      await mcpSettingsPage.allowedRedirectUrisInput.fill(uri)
      await mcpSettingsPage.allowedRedirectUrisInput.press('Enter')
      await mcpSettingsPage.saveBtn.click()
      await mcpSettingsPage.waitForSuccessToast()
      saved = (await coreConfigApi.get(request)).client_config.oauth2_server_config as Saved
      expect(JSON.stringify(saved?.browser_base_url)).toContain('https://bifrost.corp.e2e.test')

      await mcpSettingsPage.gotoSecurity()
      await expect(mcpSettingsPage.securityBrowserBaseUrlInput).toHaveValue('https://bifrost.corp.e2e.test')
    })

    test('should reject a malformed browser URL under Security without saving', async ({ mcpSettingsPage, request }) => {
      await mcpSettingsPage.gotoSecurity()

      await mcpSettingsPage.securityBrowserBaseUrlInput.fill('bifrost.corp.e2e.test')
      await mcpSettingsPage.securitySaveBtn.click()
      await expect(mcpSettingsPage.getToast('error')).toContainText(/browser_base_url must be an absolute HTTP or HTTPS URL/i)

      const saved = (await coreConfigApi.get(request)).client_config.oauth2_server_config as { browser_base_url?: unknown } | undefined
      expect(JSON.stringify(saved?.browser_base_url ?? '')).not.toContain('bifrost.corp.e2e.test')
    })

    test('should add, remove and save additional issuer URLs under Security', async ({ mcpSettingsPage, page, request }) => {
      await mcpSettingsPage.gotoSecurity()

      for (let i = 0; i < 3; i++) await mcpSettingsPage.securityAdditionalIssuerAddBtn.click()
      await mcpSettingsPage.securityAdditionalIssuerInputs.nth(0).fill('https://bifrost-tunnel-a.e2e.test')
      await mcpSettingsPage.securityAdditionalIssuerInputs.nth(1).fill('https://bifrost-tunnel-b.e2e.test')
      // The third row stays blank and is dropped on save.
      await mcpSettingsPage.securityAdditionalIssuerRemoveBtns.nth(0).click()
      await expect(mcpSettingsPage.securityAdditionalIssuerInputs).toHaveCount(2)
      await expect(mcpSettingsPage.securityAdditionalIssuerInputs.nth(0)).toHaveValue('https://bifrost-tunnel-b.e2e.test')
      await mcpSettingsPage.securitySaveBtn.click()
      await expect(mcpSettingsPage.getToast('success')).toBeVisible()

      const saved = (await coreConfigApi.get(request)).client_config.oauth2_server_config as { additional_issuer_urls?: unknown[] } | undefined
      expect(saved?.additional_issuer_urls ?? []).toHaveLength(1)
      expect(JSON.stringify(saved?.additional_issuer_urls)).toContain('https://bifrost-tunnel-b.e2e.test')

      await page.reload()
      await expect(mcpSettingsPage.securityAdditionalIssuerInputs).toHaveCount(1)
      await expect(mcpSettingsPage.securityAdditionalIssuerInputs.nth(0)).toHaveValue('https://bifrost-tunnel-b.e2e.test')

      // Saving only a blank row stores nothing new, and the editor still drops the row.
      await mcpSettingsPage.securityAdditionalIssuerAddBtn.click()
      await mcpSettingsPage.securitySaveBtn.click()
      await expect(mcpSettingsPage.getToast('success')).toBeVisible()
      await expect(mcpSettingsPage.securityAdditionalIssuerInputs).toHaveCount(1)
      await expect(mcpSettingsPage.securitySaveBtn).toBeDisabled()

      // An edit made while a save is in flight survives it.
      let release!: () => void
      const released = new Promise<void>(resolve => { release = resolve })
      await page.route('**/api/config*', async route => {
        if (route.request().method() !== 'PUT') return route.fallback()
        await released
        await route.fallback()
      })
      await mcpSettingsPage.securityAdditionalIssuerAddBtn.click()
      await mcpSettingsPage.securitySaveBtn.click()
      await expect(mcpSettingsPage.securitySaveBtn).toBeDisabled()
      await mcpSettingsPage.securityAdditionalIssuerInputs.nth(0).fill('https://bifrost-tunnel-c.e2e.test')
      release()
      // Save stays disabled while the request runs, so enabled means it finished with the edit kept.
      await expect(mcpSettingsPage.securitySaveBtn).toBeEnabled()
      await expect(mcpSettingsPage.securityAdditionalIssuerInputs.nth(0)).toHaveValue('https://bifrost-tunnel-c.e2e.test')
      await page.unroute('**/api/config*')
    })

    test('should warn on removing a saved additional issuer and reject one on the primary hostname', async ({ mcpSettingsPage, request }) => {
      await coreConfigApi.updateClientConfig(request, {
        mcp_server_auth_mode: 'both',
        oauth2_server_config: {
          issuer_url: 'https://bifrost.e2e.test',
          additional_issuer_urls: ['https://bifrost-tunnel.e2e.test'],
          auth_code_ttl: 300,
          access_token_ttl: 600,
          allowed_redirect_uris: [],
        },
      })
      const before = (await coreConfigApi.get(request)).client_config.oauth2_server_config as { additional_issuer_urls?: unknown[] } | undefined
      expect(JSON.stringify(before?.additional_issuer_urls)).toContain('https://bifrost-tunnel.e2e.test')
      await mcpSettingsPage.gotoSecurity()

      await expect(mcpSettingsPage.securityAdditionalIssuerInputs.nth(0)).toHaveValue('https://bifrost-tunnel.e2e.test')
      await expect(mcpSettingsPage.securityAdditionalIssuerRemovedWarning).toBeHidden()
      await mcpSettingsPage.securityAdditionalIssuerRemoveBtns.nth(0).click()
      await expect(mcpSettingsPage.securityAdditionalIssuerRemovedWarning).toBeVisible()

      await mcpSettingsPage.securityAdditionalIssuerAddBtn.click()
      await mcpSettingsPage.securityAdditionalIssuerInputs.nth(0).fill('https://bifrost.e2e.test/other')
      await mcpSettingsPage.securitySaveBtn.click()
      await expect(mcpSettingsPage.getToast('error')).toContainText(/repeats the hostname of another issuer/i)

      const saved = (await coreConfigApi.get(request)).client_config.oauth2_server_config as { additional_issuer_urls?: unknown[] } | undefined
      expect(saved?.additional_issuer_urls).toEqual(before?.additional_issuer_urls)
    })

    test('should reject a non-https remote redirect URI without saving', async ({ mcpSettingsPage, request }) => {
      await mcpSettingsPage.goto()
      await mcpSettingsPage.advancedTrigger.click()

      await mcpSettingsPage.allowedRedirectUrisInput.fill('http://app.e2e.test/callback')
      await mcpSettingsPage.allowedRedirectUrisInput.press('Enter')
      await mcpSettingsPage.saveBtn.click()
      await expect(mcpSettingsPage.getToast('error')).toContainText(/allowed_redirect_uris contains an invalid callback URI/i)

      const saved = (await coreConfigApi.get(request)).client_config.oauth2_server_config as { allowed_redirect_uris?: string[] } | undefined
      expect(saved?.allowed_redirect_uris ?? []).toEqual([])
    })
  })

  test.describe('Max protocol version', () => {
    // Both tests rewrite the shared global cap, so they must not interleave.
    test.describe.configure({ mode: 'serial' })
    let original: string
    let originalServer: string

    test.beforeEach(async ({ request }) => {
      const clientConfig = (await coreConfigApi.get(request)).client_config
      original = (clientConfig.mcp_max_protocol_version as string | undefined) || 'auto'
      originalServer = (clientConfig.mcp_server_max_protocol_version as string | undefined) || 'auto'
    })

    test.afterEach(async ({ request }) => {
      await coreConfigApi.updateClientConfig(request, {
        mcp_max_protocol_version: original,
        mcp_server_max_protocol_version: originalServer,
      })
    })

    test('should save the Bifrost MCP server cap separately from the upstream cap', async ({ mcpSettingsPage, request }) => {
      await coreConfigApi.updateClientConfig(request, { mcp_max_protocol_version: '2025-11-25', mcp_server_max_protocol_version: 'auto' })
      await mcpSettingsPage.goto()
      await mcpSettingsPage.advancedTrigger.click()
      await expect(mcpSettingsPage.serverMaxProtocolVersionSelect).toContainText('Auto (latest)')

      await mcpSettingsPage.selectServerMaxProtocolVersion('2025-06-18')
      await mcpSettingsPage.saveBtn.click()
      await mcpSettingsPage.waitForSuccessToast()
      const saved = (await coreConfigApi.get(request)).client_config
      expect(saved.mcp_server_max_protocol_version).toBe('2025-06-18')
      expect(saved.mcp_max_protocol_version).toBe('2025-11-25')

      await mcpSettingsPage.goto()
      await mcpSettingsPage.advancedTrigger.click()
      await expect(mcpSettingsPage.serverMaxProtocolVersionSelect).toContainText('2025-06-18')
      await expect(mcpSettingsPage.saveBtn).toBeDisabled()
    })

    test('should save a global max protocol version and show it after reload', async ({ mcpSettingsPage, request }) => {
      await coreConfigApi.updateClientConfig(request, { mcp_max_protocol_version: 'auto' })
      await mcpSettingsPage.goto()
      await expect(mcpSettingsPage.maxProtocolVersionSelect).toContainText('Auto (latest)')

      await mcpSettingsPage.selectMaxProtocolVersion('2025-06-18')
      await expect(mcpSettingsPage.saveBtn).toBeEnabled()
      await mcpSettingsPage.saveBtn.click()
      await mcpSettingsPage.waitForSuccessToast()
      expect((await coreConfigApi.get(request)).client_config.mcp_max_protocol_version).toBe('2025-06-18')

      await mcpSettingsPage.goto()
      await expect(mcpSettingsPage.maxProtocolVersionSelect).toContainText('2025-06-18')
      await expect(mcpSettingsPage.saveBtn).toBeDisabled()
    })

    test('should keep the global cap when another setting is saved', async ({ mcpSettingsPage, request }) => {
      await coreConfigApi.updateClientConfig(request, { mcp_max_protocol_version: '2025-11-25' })
      await mcpSettingsPage.goto()
      const depth = await mcpSettingsPage.maxAgentDepthInput.inputValue()
      await mcpSettingsPage.maxAgentDepthInput.fill(String(Number(depth) + 1))
      await mcpSettingsPage.saveBtn.click()
      await mcpSettingsPage.waitForSuccessToast()
      expect((await coreConfigApi.get(request)).client_config.mcp_max_protocol_version).toBe('2025-11-25')
      await coreConfigApi.updateClientConfig(request, { mcp_agent_depth: Number(depth) })
    })
  })
})
