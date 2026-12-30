import type { Page } from '@playwright/test'
import { expect, test } from '../../core/fixtures/base.fixture'

// Per-user sign-in stores the credential even when the MCP client's tools cannot
// be loaded with it. The OAuth callback then redirects with ?tools=pending&client=
// and the headers submit returns discovery_error; these pages tell the caller to
// connect to the client again.

const SUBMITTED = { status: 'success', credential_id: 'cred-1', updated_at: '2026-10-26T00:00:00Z' }

// stubHeadersFlow serves a pending headers flow "flow-1" for the client "notes"
// to an anonymous visitor holding the flow's link, and answers its submit with
// submitResponse; detail overrides the flow detail's fields. It returns the submitted bodies.
async function stubHeadersFlow(page: Page, submitResponse: object, detail: object = {}) {
  const submitted: unknown[] = []
  await page.route('**/api/**', async route => {
    if (route.request().url().includes('/mcp/per-user-headers/flows/flow-1')) {
      if (route.request().method() === 'PUT') {
        submitted.push(route.request().postDataJSON())
        await route.fulfill({ json: submitResponse })
        return
      }
      await route.fulfill({ json: {
        id: 'flow-1', flow_mode: 'user', status: 'pending', mcp_client: { client_id: 'client-notes', name: 'notes' },
        user_id: 'alice', expires_at: '2099-01-01T00:00:00Z', created_at: '2026-10-26T00:00:00Z',
        required_header_keys: ['x-api-key'], has_active_credential: false, ...detail,
      } })
      return
    }
    await route.fulfill({ json: { is_auth_enabled: true, has_valid_token: false } })
  })
  return submitted
}

async function submitHeaders(page: Page) {
  await page.goto('/workspace/mcp-sessions/auth?flow=flow-1&kind=headers#t=temp-token-1')
  await page.getByTestId('mcp-headers-submit-input-x-api-key').fill('key-1')
  await page.getByTestId('mcp-headers-submit-submit-btn').click()
  await expect(page.getByRole('heading', { name: 'Headers saved' })).toBeVisible()
}

test.describe('public sign-in pages', () => {
  test.use({ skipAutoLogin: true })

  test('OAuth success page says discovery is not finished yet when the callback marks it pending', async ({ page }) => {
    await page.goto('/workspace/mcp-sessions/auth-success?tools=pending&client=notes')
    await expect(page.getByRole('heading', { name: 'Authentication successful' })).toBeVisible()
    await expect(page.getByTestId('mcp-sessions-tools-pending-alert')).toContainText('connect to notes again')
  })

  test('OAuth success page shows no notice after a sign-in whose discovery finished', async ({ page }) => {
    await page.goto('/workspace/mcp-sessions/auth-success')
    await expect(page.getByRole('heading', { name: 'Authentication successful' })).toBeVisible()
    await expect(page.getByTestId('mcp-sessions-tools-pending-alert')).toHaveCount(0)
  })

  test('MCP registry OAuth callback page shows the outcome to a visitor with no dashboard session', async ({ page }) => {
    // Every API call is refused as it is for a signed-out visitor: the page must not need one.
    await page.route('**/api/**', route => route.fulfill({ status: 401, json: { error: { message: 'unauthorized' } } }))
    await page.goto('/workspace/mcp-registry/oauth-callback?status=failed&error=Authentication%20was%20denied')
    await expect(page.getByTestId('mcp-callback')).toBeVisible()
    await expect(page.getByTestId('mcp-callback-error')).toHaveText('Authentication was denied')
    await expect(page).toHaveURL(/\/workspace\/mcp-registry\/oauth-callback/)
  })

  test('headers success card says discovery is not finished yet, with the reason', async ({ page }) => {
    await stubHeadersFlow(page, { ...SUBMITTED, discovery_error: 'failed to store the per-user discovery of MCP client notes: disk full' })
    await submitHeaders(page)
    await expect(page.getByTestId('mcp-sessions-tools-pending-alert')).toContainText('connect to notes again')
    await expect(page.getByTestId('mcp-sessions-tools-pending-error')).toHaveText('failed to store the per-user discovery of MCP client notes: disk full')
  })

  test('headers success card shows no notice when the submit reports no discovery error', async ({ page }) => {
    await stubHeadersFlow(page, SUBMITTED)
    await submitHeaders(page)
    await expect(page.getByTestId('mcp-sessions-tools-pending-alert')).toHaveCount(0)
  })

  test('updating stored headers marks only the key an admin added as New, and saves with just that value', async ({ page }) => {
    const submitted = await stubHeadersFlow(page, SUBMITTED, { required_header_keys: ['x-api-key', 'x-org'], submitted_keys: ['x-api-key'] })
    await page.goto('/workspace/mcp-sessions/auth?flow=flow-1&kind=headers#t=temp-token-1')
    await expect(page.getByTestId('mcp-headers-submit-new-x-org')).toHaveText('New')
    await expect(page.getByTestId('mcp-headers-submit-new-x-api-key')).toHaveCount(0)
    await page.getByTestId('mcp-headers-submit-input-x-org').fill('acme')
    await page.getByTestId('mcp-headers-submit-submit-btn').click()
    await expect(page.getByRole('heading', { name: 'Headers saved' })).toBeVisible()
    expect(submitted).toEqual([{ headers: { 'x-org': 'acme' } }])
  })
})

test('sessions page says discovery is not finished yet for a dashboard user the callback marks pending', async ({ page }) => {
  await page.goto('/workspace/mcp-sessions?completed=1&tools=pending&client=notes')
  await expect(page.getByTestId('mcp-sessions-tools-pending-alert')).toContainText('connect to notes again')
})

test('sessions page notice can be dismissed, which drops it from the URL', async ({ page }) => {
  await page.goto('/workspace/mcp-sessions?completed=1&tools=pending&client=notes')
  await expect(page.getByTestId('mcp-sessions-tools-pending-alert')).toBeVisible()
  await page.getByTestId('mcp-sessions-tools-pending-dismiss').click()
  await expect(page.getByTestId('mcp-sessions-tools-pending-alert')).toHaveCount(0)
  await expect(page).not.toHaveURL(/tools=pending/)
  await expect(page).not.toHaveURL(/client=notes/)
})

test('sessions page keeps the notice when the sessions list fails to load', async ({ page }) => {
  await page.route('**/api/mcp/sessions?**', route => route.fulfill({ status: 500, json: { error: { message: 'boom' } } }))
  await page.goto('/workspace/mcp-sessions?completed=1&tools=pending&client=notes')
  await expect(page.getByTestId('mcp-sessions-tools-pending-alert')).toContainText('connect to notes again')
})

// The authorize URL a sign-in hands back is opened in the browser, so the pages
// only navigate to an http(s) URL; anything else (a javascript: URL here) is
// refused with the start-failed or reauth-failed toast and runs nothing.
const SCRIPT_URL = 'javascript:alert(1)'
const PROVIDER_URL = 'http://as.example.test/authorize?state=s1'

// routeProvider answers the upstream authorize page, so a navigation to it lands.
async function routeProvider(page: Page) {
  await page.route('http://as.example.test/**', route => route.fulfill({ contentType: 'text/html', body: '<h1>provider</h1>' }))
}

// recordDialogs collects every dialog the page opens (a javascript: URL that ran would open one).
function recordDialogs(page: Page) {
  const dialogs: string[] = []
  page.on('dialog', async dialog => {
    dialogs.push(dialog.message())
    await dialog.dismiss()
  })
  return dialogs
}

// stubOAuthFlow serves a pending OAuth flow "flow-o" for the client "notes" and
// answers its start with authorizeURL.
async function stubOAuthFlow(page: Page, authorizeURL: string) {
  await page.route('**/api/**', async route => {
    const url = route.request().url()
    if (url.includes('/oauth/per-user/flows/flow-o/start')) {
      await route.fulfill({ json: { authorize_url: authorizeURL } })
      return
    }
    if (url.includes('/oauth/per-user/flows/flow-o')) {
      await route.fulfill({ json: {
        id: 'flow-o', flow_mode: 'user', status: 'pending', mcp_client: { client_id: 'client-notes', name: 'notes' },
        oauth_config_id: 'oc-1', user_id: 'alice', expires_at: '2099-01-01T00:00:00Z', created_at: '2026-10-26T00:00:00Z',
      } })
      return
    }
    await route.fulfill({ json: { is_auth_enabled: true, has_valid_token: false } })
  })
}

test.describe('sign-in page sends the browser only to an http(s) authorize URL', () => {
  test.use({ skipAutoLogin: true })

  test('a javascript: authorize URL is refused with the start-failed toast', async ({ page }) => {
    const dialogs = recordDialogs(page)
    await stubOAuthFlow(page, SCRIPT_URL)
    await page.goto('/workspace/mcp-sessions/auth?flow=flow-o')
    await page.getByTestId('mcp-auth-authenticate-button').click()
    await expect(page.getByText('Failed to start authentication')).toBeVisible()
    await expect(page.getByText('Check your OAuth provider configuration or try again.')).toBeVisible()
    await expect(page).toHaveURL(/\/workspace\/mcp-sessions\/auth\?flow=flow-o$/)
    await expect(page.getByTestId('mcp-auth-authenticate-button')).toBeEnabled()
    expect(dialogs).toEqual([])
  })

  test('control: an http authorize URL is navigated to', async ({ page }) => {
    await routeProvider(page)
    await stubOAuthFlow(page, PROVIDER_URL)
    await page.goto('/workspace/mcp-sessions/auth?flow=flow-o')
    await page.getByTestId('mcp-auth-authenticate-button').click()
    await expect(page).toHaveURL(PROVIDER_URL)
  })
})

// stubReauthRow lists one OAuth credential "tok-bob" the caller may re-authenticate,
// and answers its reauth with authorizeURL.
async function stubReauthRow(page: Page, authorizeURL: string) {
  await page.route(
    url => url.pathname === '/api/mcp/sessions',
    route => route.fulfill({ json: {
      sessions: [{
        id: 'tok-bob', kind: 'token', auth_kind: 'oauth', auth_mode: 'user', user_id: 'bob',
        mcp_client: { client_id: 'client-notes', name: 'notes' }, status: 'active',
        created_at: '2026-10-26T00:00:00Z', has_refresh_token: true, can_reauth: true,
      }],
      count: 1, total_count: 1, limit: 25, offset: 0,
    } }),
  )
  await page.route(
    url => url.pathname === '/api/mcp/sessions/tok-bob/reauth',
    route => route.fulfill({ json: { authorize_url: authorizeURL } }),
  )
}

async function reauthenticate(page: Page) {
  await page.goto('/workspace/mcp-sessions')
  await page.getByTestId('mcp-session-row-actions-tok-bob').click()
  await page.getByTestId('mcp-session-reauth-menu-item').click()
}

test('sessions table refuses a javascript: reauth URL with the reauth-failed toast and frees the row', async ({ page }) => {
  const dialogs = recordDialogs(page)
  await stubReauthRow(page, SCRIPT_URL)
  await reauthenticate(page)
  await expect(page.getByText('Re-authentication failed')).toBeVisible()
  await expect(page.getByText('Check your OAuth provider configuration or try again.')).toBeVisible()
  await expect(page).toHaveURL(/\/workspace\/mcp-sessions$/)
  await expect(page.getByTestId('mcp-session-row-actions-tok-bob')).toBeEnabled()
  expect(dialogs).toEqual([])
})

test('control: sessions table navigates to an http reauth URL', async ({ page }) => {
  await routeProvider(page)
  await stubReauthRow(page, PROVIDER_URL)
  await reauthenticate(page)
  await expect(page).toHaveURL(PROVIDER_URL)
})
