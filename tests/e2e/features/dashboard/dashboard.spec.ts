import { readFileSync } from 'node:fs'
import type { Page } from '@playwright/test'
import { featureFlagsApi } from '../../core/actions/api'
import { expect, test } from '../../core/fixtures/base.fixture'
import { waitForNetworkIdle } from '../../core/utils/test-helpers'
import { DashboardPage } from './pages/dashboard.page'

test.describe('Dashboard', () => {
  test.beforeEach(async ({ dashboardPage }) => {
    await dashboardPage.goto()
  })

  test.describe('Dashboard Display', () => {
    test('should display dashboard page', async ({ dashboardPage }) => {
      await expect(dashboardPage.pageTitle).toBeVisible()
    })

    test('should display all chart cards', async ({ dashboardPage }) => {
      // Check that all four main charts are visible
      await expect(dashboardPage.logVolumeChart).toBeVisible()
      await expect(dashboardPage.tokenUsageChart).toBeVisible()
      await expect(dashboardPage.costChart).toBeVisible()
      await expect(dashboardPage.modelUsageChart).toBeVisible()
    })

    test('should display date time picker', async ({ dashboardPage }) => {
      // Date picker should be visible (may be a button with date text)
      const datePicker = dashboardPage.page.locator('button').filter({ hasText: /Last/i }).or(
        dashboardPage.page.locator('[data-testid="dashboard-date-picker"]')
      )
      await expect(datePicker.first()).toBeVisible()
    })
  })

  test.describe('Time Period Selection', () => {
    test('should filter by time period (full flow)', async ({ dashboardPage }) => {
      // Time period control must exist and be visible (no skip)
      const trigger = dashboardPage.getDatePickerTrigger()
      await expect(trigger).toBeVisible({ timeout: 10000 })

      // Let initial chart load finish so the refetch we wait for is the one from the period change
      await dashboardPage.waitForChartsToLoad()

      // Wait for the chart data request that fires when we change the period (proves filter is applied)
      const responsePromise = dashboardPage.page.waitForResponse(
        (res) => res.url().includes('/logs/histogram') && res.status() === 200,
        { timeout: 15000 }
      )

      // The dashboard opens on the last hour, so pick a different period to force a refetch.
      await dashboardPage.selectTimePeriod('6h')

      // UI: trigger shows the selected period
      const label = await dashboardPage.getSelectedPeriodLabel()
      expect(label).toContain('Last 6 hours')

      // URL: selection is reflected in query state
      const url = dashboardPage.page.url()
      expect(url).toMatch(/period=6h|start_time=\d+&end_time=\d+/)

      // Data: dashboard refetched with the new range
      await responsePromise
    })

    test('should change time period to last hour', async ({ dashboardPage }) => {
      await dashboardPage.selectTimePeriod('1h')

      const label = await dashboardPage.getSelectedPeriodLabel()
      expect(label).toContain('Last hour')

      const url = dashboardPage.page.url()
      expect(url).toMatch(/period=1h|start_time=\d+&end_time=\d+/)
    })

    test('should change time period to last 7 days', async ({ dashboardPage }) => {
      await dashboardPage.selectTimePeriod('7d')

      const label = await dashboardPage.getSelectedPeriodLabel()
      expect(label).toContain('Last 7 days')

      const url = dashboardPage.page.url()
      expect(url).toMatch(/period=7d|start_time=\d+&end_time=\d+/)
    })

    test('should change time period to last 30 days', async ({ dashboardPage }) => {
      await dashboardPage.selectTimePeriod('30d')

      const label = await dashboardPage.getSelectedPeriodLabel()
      expect(label).toContain('Last 30 days')

      const url = dashboardPage.page.url()
      expect(url).toMatch(/period=30d|start_time=\d+&end_time=\d+/)
    })

    for (const [period, label] of [
      ['today', 'Today'],
      ['this_week', 'This week'],
      ['this_month', 'This month'],
    ] as const) {
      test(`should change time period to ${label.toLowerCase()} and send it with the timezone`, async ({ dashboardPage }) => {
        // Calendar periods depend on the viewer's timezone. The server resolves them, so the
        // request carries the period plus the timezone picked in the date picker.
        await dashboardPage.page.evaluate(() => localStorage.setItem('bifrost.timezone', 'America/New_York'))
        await dashboardPage.goto()

        const requestPromise = dashboardPage.page.waitForRequest(
          (req) => req.url().includes('/logs/histogram') && req.url().includes(`period=${period}`),
          { timeout: 15000 }
        )

        await dashboardPage.selectTimePeriod(period)

        expect(await dashboardPage.getSelectedPeriodLabel()).toContain(label)
        expect(dashboardPage.page.url()).toContain(`period=${period}`)

        const histogramUrl = new URL((await requestPromise).url())
        expect(histogramUrl.searchParams.get('period')).toBe(period)
        expect(histogramUrl.searchParams.get('timezone')).toBe('America/New_York')
        expect(histogramUrl.searchParams.get('start_time')).toBeNull()
      })
    }
  })

  test.describe('Refresh', () => {
    test('should refetch dashboard data and keep the URL', async ({ dashboardPage }) => {
      await dashboardPage.waitForChartsToLoad()
      const urlBefore = dashboardPage.page.url()

      const histogram = dashboardPage.page.waitForRequest((req) => req.url().includes('/logs/histogram'), { timeout: 15000 })
      const mcpFilterData = dashboardPage.page.waitForRequest((req) => req.url().includes('/mcp-logs/filterdata'), { timeout: 15000 })

      await dashboardPage.refreshButton.click()

      await histogram
      await mcpFilterData
      expect(dashboardPage.page.url()).toBe(urlBefore)
    })

    test('should stay disabled until the refetches settle', async ({ dashboardPage }) => {
      await dashboardPage.waitForChartsToLoad()

      // Hold the histogram replies so the in-flight window is long enough to observe.
      await dashboardPage.page.route('**/logs/histogram**', async (route) => {
        await new Promise((resolve) => setTimeout(resolve, 1500))
        await route.continue()
      })

      await dashboardPage.refreshButton.click()
      await expect(dashboardPage.refreshButton).toBeDisabled()
      await expect(dashboardPage.refreshButton).toBeEnabled({ timeout: 15000 })

      await dashboardPage.page.unroute('**/logs/histogram**')
    })

    test('should be disabled while an export runs', async ({ dashboardPage }) => {
      await dashboardPage.waitForChartsToLoad()
      await expect(dashboardPage.refreshButton).toBeEnabled()

      const download = dashboardPage.page.waitForEvent('download', { timeout: 60000 })
      await dashboardPage.startPdfExportAllTabs()

      await expect(dashboardPage.refreshButton).toBeDisabled()
      await download
      await expect(dashboardPage.refreshButton).toBeEnabled({ timeout: 10000 })
    })
  })

  test.describe('Chart Type Toggling', () => {
    test('should toggle volume chart type', async ({ dashboardPage }) => {
      // Get initial toggle state from DOM
      const initialToggle = dashboardPage.volumeChartToggle
      const initialState = await dashboardPage.getChartToggleState(initialToggle)

      // Toggle the chart (method handles waiting internally)
      await dashboardPage.toggleVolumeChartType()

      // Get new toggle state
      const newToggle = dashboardPage.volumeChartToggle
      const newState = await dashboardPage.getChartToggleState(newToggle)

      // Chart type should have changed (state should be different)
      expect(newState).not.toBe(initialState)
    })

    test('should toggle token chart type', async ({ dashboardPage }) => {
      const initialToggle = dashboardPage.tokenChartToggle
      const initialState = await dashboardPage.getChartToggleState(initialToggle)

      await dashboardPage.toggleTokenChartType()

      const newToggle = dashboardPage.tokenChartToggle
      const newState = await dashboardPage.getChartToggleState(newToggle)

      expect(newState).not.toBe(initialState)
    })

    test('should toggle cost chart type', async ({ dashboardPage }) => {
      const initialToggle = dashboardPage.costChartToggle
      const initialState = await dashboardPage.getChartToggleState(initialToggle)

      await dashboardPage.toggleCostChartType()

      const newToggle = dashboardPage.costChartToggle
      const newState = await dashboardPage.getChartToggleState(newToggle)

      expect(newState).not.toBe(initialState)
    })

    test('should toggle model chart type', async ({ dashboardPage }) => {
      const initialToggle = dashboardPage.modelChartToggle
      const initialState = await dashboardPage.getChartToggleState(initialToggle)

      await dashboardPage.toggleModelChartType()

      const newToggle = dashboardPage.modelChartToggle
      const newState = await dashboardPage.getChartToggleState(newToggle)

      expect(newState).not.toBe(initialState)
    })
  })

  test.describe('Model Filtering', () => {
    test('should filter cost chart by model', async ({ dashboardPage }) => {
      // Wait for charts to fully load
      await dashboardPage.waitForChartsToLoad()

      // Try to filter by a specific model if available
      const costModelFilter = dashboardPage.costModelFilter
      const isVisible = await costModelFilter.isVisible().catch(() => false)

      if (isVisible) {
        await dashboardPage.filterCostChartByModel('all')

        // Check that filter value is "All Models"
        const newSelected = await dashboardPage.getSelectedModel(costModelFilter)
        expect(newSelected).toContain('All Models')
      }
    })

    test('should filter usage chart by model', async ({ dashboardPage }) => {
      // Wait for charts to fully load
      await dashboardPage.waitForChartsToLoad()

      const usageModelFilter = dashboardPage.usageModelFilter
      const isVisible = await usageModelFilter.isVisible().catch(() => false)

      if (isVisible) {
        await dashboardPage.filterUsageChartByModel('all')

        // Check that filter value is "All Models"
        const newSelected = await dashboardPage.getSelectedModel(usageModelFilter)
        expect(newSelected).toContain('All Models')
      }
    })
  })

  test.describe('Chart Loading States', () => {
    test('should show loading state initially', async ({ dashboardPage }) => {
      // Navigate to a fresh dashboard
      await dashboardPage.page.reload()
      await dashboardPage.waitForPageLoad()

      // Charts may show loading state briefly
      // This test verifies the page loads without errors
      await expect(dashboardPage.pageTitle).toBeVisible({ timeout: 10000 })
    })
  })

  test.describe('URL State Management', () => {
    test('should preserve chart state in URL', async ({ dashboardPage }) => {
      // Change some settings
      await dashboardPage.selectTimePeriod('7d')
      await dashboardPage.toggleVolumeChartType()

      // Check URL for period (time period should still be in URL)
      const url = dashboardPage.page.url()
      expect(url).toContain('period=7d')

      // Check DOM state for chart toggle (may or may not be in URL)
      const toggleState = await dashboardPage.getChartToggleState(dashboardPage.volumeChartToggle)
      expect(toggleState).toBeTruthy()
    })

    test('should restore state from URL on page load', async ({ dashboardPage }) => {
      // Set URL with specific state
      await dashboardPage.page.goto('/workspace/dashboard?period=7d&volume_chart=line')
      await waitForNetworkIdle(dashboardPage.page)
      await dashboardPage.waitForChartsToLoad()

      // Verify page loaded with correct state from URL
      const url = dashboardPage.page.url()
      expect(url).toContain('period=7d')
      // volume_chart=line was in the URL - verify exact value persisted
      expect(url).toContain('volume_chart=line')
    })
  })

  test.describe('Chart Data Validation', () => {
    test('should render chart elements after data loads', async ({ dashboardPage }) => {
      // Wait for charts to load
      await dashboardPage.waitForChartsToLoad()

      // Check that each chart card has a canvas or chart surface SVG (recharts-surface = actual chart, not icons)
      const volumeChartContent = dashboardPage.logVolumeChart.locator('canvas, svg.recharts-surface')
      const tokenChartContent = dashboardPage.tokenUsageChart.locator('canvas, svg.recharts-surface')
      const costChartContent = dashboardPage.costChart.locator('canvas, svg.recharts-surface')
      const modelChartContent = dashboardPage.modelUsageChart.locator('canvas, svg.recharts-surface')

      // Each chart card should have canvas or SVG content (chart library renders into these)
      const volumeCount = await volumeChartContent.count()
      const tokenCount = await tokenChartContent.count()
      const costCount = await costChartContent.count()
      const modelCount = await modelChartContent.count()

      // All four chart cards should have rendered content (count > 0)
      expect(volumeCount).toBeGreaterThan(0)
      expect(tokenCount).toBeGreaterThan(0)
      expect(costCount).toBeGreaterThan(0)
      expect(modelCount).toBeGreaterThan(0)
    })

    test('should show chart legends', async ({ dashboardPage }) => {
      await dashboardPage.waitForChartsToLoad()

      // Check that chart actions (legends/toggles) are visible
      const volumeActions = dashboardPage.page.locator('[data-testid="chart-log-volume-actions"]')
      const tokenActions = dashboardPage.page.locator('[data-testid="chart-token-usage-actions"]')

      // Actions should be visible (they contain legends and toggles)
      await expect(volumeActions).toBeVisible()
      await expect(tokenActions).toBeVisible()
    })

    test('should not show loading skeletons after data loads', async ({ dashboardPage }) => {
      await dashboardPage.waitForChartsToLoad()

      // Check that no skeletons are visible (data has loaded)
      const skeletons = dashboardPage.page.locator('[data-testid="skeleton"]')
      const skeletonCount = await skeletons.count()

      expect(skeletonCount).toBe(0)
    })
  })

  test.describe('Chart Interactions', () => {
    test('should toggle between bar and line chart for volume', async ({ dashboardPage }) => {
      await dashboardPage.waitForChartsToLoad()

      // Get initial toggle state
      const initialState = await dashboardPage.getChartToggleState(dashboardPage.volumeChartToggle)

      // Toggle volume chart type
      await dashboardPage.toggleVolumeChartType()

      // DOM state should change (chart type toggles are in DOM, not URL)
      const newState = await dashboardPage.getChartToggleState(dashboardPage.volumeChartToggle)
      expect(newState).not.toBe(initialState)
    })

    test('should update chart when time period changes', async ({ dashboardPage }) => {
      await dashboardPage.waitForChartsToLoad()

      const initialUrl = dashboardPage.page.url()

      await dashboardPage.selectTimePeriod('1h')

      // Trigger should show new period (filter was applied)
      const label = await dashboardPage.getSelectedPeriodLabel()
      expect(label).toContain('Last hour')

      const newUrl = dashboardPage.page.url()
      expect(newUrl).toMatch(/period=1h|start_time=\d+&end_time=\d+/)
      expect(newUrl).not.toBe(initialUrl)
    })

    test('should sync model filter between cost and usage charts', async ({ dashboardPage }) => {
      await dashboardPage.waitForChartsToLoad()

      // Check if model filters are visible
      const costFilterVisible = await dashboardPage.costModelFilter.isVisible().catch(() => false)
      const usageFilterVisible = await dashboardPage.usageModelFilter.isVisible().catch(() => false)

      if (costFilterVisible && usageFilterVisible) {
        // Filter cost chart
        await dashboardPage.filterCostChartByModel('all')

        // Verify filter was applied (check DOM state, not URL)
        const selectedModel = await dashboardPage.getSelectedModel(dashboardPage.costModelFilter)
        expect(selectedModel).toContain('All Models')
      }
    })

    test('should display correct time period labels', async ({ dashboardPage }) => {
      const periods: Array<'1h' | '6h' | '24h' | '7d' | '30d'> = ['1h', '6h', '24h', '7d', '30d']

      for (const period of periods) {
        await dashboardPage.selectTimePeriod(period)
        // Assert the date picker trigger shows the selected period (actual selected value)
        const label = await dashboardPage.getSelectedPeriodLabel()
        const expected = DashboardPage.PERIOD_LABELS[period]
        expect(label).toContain(expected)
      }
    })
  })

  test.describe('Error States', () => {
    test('should handle empty data gracefully', async ({ dashboardPage }) => {
      // Navigate with very short time range that may have no data
      await dashboardPage.page.goto('/workspace/dashboard?period=1h')
      await waitForNetworkIdle(dashboardPage.page)
      await dashboardPage.waitForChartsToLoad()

      // Page should still render without errors
      await expect(dashboardPage.pageTitle).toBeVisible()

      // All chart containers should still be visible
      await expect(dashboardPage.logVolumeChart).toBeVisible()
      await expect(dashboardPage.tokenUsageChart).toBeVisible()
    })
  })

  test.describe('Custom Date Range', () => {
    test('should open custom date range picker', async ({ dashboardPage }) => {
      await dashboardPage.waitForChartsToLoad()

      const datePicker = dashboardPage.getDatePickerTrigger()
      const isVisible = await datePicker.isVisible().catch(() => false)

      if (isVisible) {
        await datePicker.click()

        // Should see the presets and calendar popover
        await expect(dashboardPage.page.locator('[data-radix-popper-content-wrapper]')).toBeVisible()

        // Close the picker
        await dashboardPage.page.keyboard.press('Escape')
      }
    })

    test('should handle empty data for custom range', async ({ dashboardPage }) => {
      // Set a custom time range that likely has no data
      await dashboardPage.page.goto('/workspace/dashboard?period=1h')
      await waitForNetworkIdle(dashboardPage.page)
      await dashboardPage.waitForChartsToLoad()

      // Charts should still be visible even with no data
      await expect(dashboardPage.logVolumeChart).toBeVisible()
      await expect(dashboardPage.costChart).toBeVisible()

      // Page should not show error alerts (not matching chart legend "Error")
      const errorAlert = dashboardPage.page.locator('[role="alert"][data-variant="destructive"], .text-destructive, [data-sonner-toast][data-type="error"]')
      const hasErrorAlert = await errorAlert.count() > 0
      expect(hasErrorAlert).toBe(false)
    })
  })

  // The dashboard reuses the logs filter sidebar, so every section it renders must also be
  // carried by the dashboard's own URL state, or ticking it is silently dropped.
  test.describe('Sidebar Complexity and Topic Filters', () => {
    async function openSection(page: Page, toggleTestId: string): Promise<void> {
      const toggle = page.getByTestId(toggleTestId)
      await expect(toggle).toBeVisible()
      if ((await toggle.getAttribute('data-state')) !== 'open') {
        await toggle.click()
      }
      await expect(toggle).toHaveAttribute('data-state', 'open')
    }

    function histogramRequestWith(page: Page, param: string, value: string) {
      return page.waitForRequest(
        (req) => {
          const url = new URL(req.url())
          return url.pathname.includes('/logs/histogram') && url.searchParams.get(param) === value
        },
        { timeout: 15000 },
      )
    }

    test('should apply a complexity tier filter to the URL and the chart queries', async ({ dashboardPage }) => {
      const page = dashboardPage.page
      await dashboardPage.waitForChartsToLoad()
      await openSection(page, 'complexity-tier-filter-toggle')

      const filteredRequest = histogramRequestWith(page, 'complexity_tiers', 'COMPLEX')
      const row = page.getByTestId('complexity-tier-filter-checkbox-complex')
      await row.click()

      await expect(row.getByRole('checkbox')).toHaveAttribute('data-state', 'checked')
      await expect(page).toHaveURL(/complexity_tiers=COMPLEX/)
      await filteredRequest

      await row.click()
      await expect(row.getByRole('checkbox')).toHaveAttribute('data-state', 'unchecked')
      await expect(page).not.toHaveURL(/complexity_tiers=/)
    })

    test('should apply a complexity mechanism filter to the URL and the chart queries', async ({ dashboardPage }) => {
      const page = dashboardPage.page
      await dashboardPage.waitForChartsToLoad()
      await openSection(page, 'complexity-mechanism-filter-toggle')

      const filteredRequest = histogramRequestWith(page, 'complexity_mechanisms', 'session')
      const row = page.getByTestId('complexity-mechanism-filter-checkbox-session')
      await row.click()

      await expect(row.getByRole('checkbox')).toHaveAttribute('data-state', 'checked')
      await expect(page).toHaveURL(/complexity_mechanisms=session/)
      await filteredRequest
    })

    test('should restore complexity and topic filters from the URL', async ({ dashboardPage }) => {
      const page = dashboardPage.page
      const topicId = `e2e-topic-${Date.now()}`
      const tierRequest = histogramRequestWith(page, 'complexity_tiers', 'SIMPLE')
      const topicRequest = histogramRequestWith(page, 'topic_ids', topicId)

      await page.goto(`/workspace/dashboard?complexity_tiers=SIMPLE&topic_ids=${topicId}`)
      await Promise.all([tierRequest, topicRequest])

      // An active filter opens its section, so the restored tier and topic show as ticked.
      await expect(page.getByTestId('complexity-tier-filter-checkbox-simple').getByRole('checkbox')).toHaveAttribute(
        'data-state',
        'checked',
      )
      // The server does not list this topic, so its row is the one kept for the selected id.
      const topicRow = page.getByTestId(`topics-filter-checkbox-${topicId}`)
      await expect(topicRow.getByRole('checkbox')).toHaveAttribute('data-state', 'checked')

      await topicRow.click()
      await expect(topicRow).toHaveCount(0)
      await expect(page).not.toHaveURL(/topic_ids=/)
      await expect(page).toHaveURL(/complexity_tiers=SIMPLE/)
    })
  })

  test.describe('Topbar Warp Launcher', () => {
    let warpWasEnabled = false

    test.beforeEach(async ({ dashboardPage }) => {
      // Waiting on the page first lets the auto-login handler run, so the flag
      // calls below carry the session cookie that page.request shares.
      await expect(dashboardPage.pageTitle).toBeVisible()
      const { flags } = await featureFlagsApi.getAll(dashboardPage.page.request)
      warpWasEnabled = flags.find((flag) => flag.id === 'warp')?.enabled ?? false
      await featureFlagsApi.set(dashboardPage.page.request, 'warp', true)
      await dashboardPage.page.reload()
    })

    test.afterEach(async ({ dashboardPage }) => {
      await featureFlagsApi.set(dashboardPage.page.request, 'warp', warpWasEnabled)
    })

    test('should keep the warp button in the topbar and mark it selected while open', async ({ dashboardPage }) => {
      const warpButton = dashboardPage.page.getByTestId('topbar-warp-btn')
      await expect(warpButton).toBeVisible()
      await expect(warpButton).toHaveAttribute('data-state', 'closed')

      await warpButton.click()
      await expect(warpButton).toBeVisible()
      await expect(warpButton).toHaveAttribute('data-state', 'open')
      await expect(warpButton).toHaveAttribute('aria-pressed', 'true')

      await warpButton.click()
      await expect(warpButton).toHaveAttribute('data-state', 'closed')
      await expect(warpButton).toHaveAttribute('aria-pressed', 'false')
    })
  })

})

test.describe('Model rankings grouping', () => {
  const trend = { has_previous_period: false, requests_trend: 0, tokens_trend: null, cost_trend: null, latency_trend: 0, throughput_trend: 0 }
  const row = (fields: Record<string, unknown>) => ({
    success_count: fields.total_requests,
    success_rate: 100,
    total_tokens: 1000,
    total_cost: 0.01,
    input_cost: 0,
    output_cost: 0,
    additional_cost: 0,
    avg_latency: 500,
    throughput: 50,
    trend,
    ...fields,
  })
  const perProvider = [
    row({ model: 'gpt-6-luna', provider: 'openai', total_requests: 3 }),
    row({ model: 'gpt-6-luna-paygo', canonical_model_name: 'gpt-6-luna', provider: 'azure', total_requests: 2 }),
  ]
  const merged = [row({ model: 'gpt-6-luna', canonical_model_name: 'gpt-6-luna', provider: '', providers: ['azure', 'openai'], total_requests: 5 })]

  // Stubs the rankings and model histogram so the test does not depend on traffic through two providers.
  async function stubRankings(page: Page): Promise<string[]> {
    const groupBys: string[] = []
    await page.route(
      (url) => url.pathname.endsWith('/api/logs/rankings'),
      async (route) => {
        const groupBy = new URL(route.request().url()).searchParams.get('group_by') ?? ''
        groupBys.push(groupBy)
        await route.fulfill({ json: { rankings: groupBy === 'model' ? merged : perProvider } })
      },
    )
    await page.route(
      (url) => url.pathname.endsWith('/api/logs/histogram/models'),
      (route) => route.fulfill({ json: { buckets: [], bucket_size_seconds: 3600, models: [] } }),
    )
    return groupBys
  }

  const rows = (page: Page) => page.getByTestId('dashboard-model-rankings-table').locator('tbody tr')

  test('merges rows across providers, keeps the choice on reload and exports the providers', async ({ page }) => {
    const groupBys = await stubRankings(page)
    await page.goto('/workspace/dashboard?tab=rankings')

    await expect(page.getByTestId('dashboard-model-group-by-model_provider')).toHaveAttribute('aria-pressed', 'true')
    await expect(rows(page)).toHaveCount(2)
    await expect(page.getByTestId('dashboard-model-rankings-providers')).toHaveCount(0)

    await page.getByTestId('dashboard-model-group-by-model').click()
    await expect(page).toHaveURL(/model_group_by=model/)
    await expect(rows(page)).toHaveCount(1)
    await expect(rows(page).first()).toContainText('gpt-6-luna')
    await expect(page.getByTestId('dashboard-model-rankings-providers')).toHaveAttribute('aria-label', /Azure.*OpenAI/)
    expect(groupBys).toContain('model')

    await page.reload()
    await expect(page.getByTestId('dashboard-model-group-by-model')).toHaveAttribute('aria-pressed', 'true')
    await expect(rows(page)).toHaveCount(1)

    const download = page.waitForEvent('download')
    await page.getByTestId('dashboard-export-trigger').click()
    await page.getByTestId('export-csv-item').hover()
    await page.getByTestId('export-csv-current-tab').click()
    const csv = readFileSync(await (await download).path(), 'utf8')
    expect(csv).toContain('Providers')
    expect(csv).toContain('azure; openai')
  })
})

// Bifrost running from config.json alone has no config store. Pages served entirely by the logs
// store stay usable; the rest show the "not available" banner. The store flags come from /api/config,
// so the mode is stubbed there: the suite's servers always have a config store.
test.describe('Config-file-only mode', () => {
  async function stubStores(page: Page, stores: { is_db_connected: boolean; is_logs_connected: boolean }) {
    await page.route(
      (url) => url.pathname.endsWith('/api/config'),
      async (route) => {
        const response = await route.fetch()
        await route.fulfill({ response, json: { ...(await response.json()), ...stores } })
      },
    )
  }

  test('renders the dashboard when only the logs store is connected', async ({ page, dashboardPage }) => {
    await stubStores(page, { is_db_connected: false, is_logs_connected: true })
    await page.goto('/workspace/dashboard')
    // The heading sits in the topbar, outside the store gate, so only page content proves the gate opened.
    await expect(dashboardPage.logVolumeChart).toBeVisible()
    await expect(page.getByTestId('config-store-documentation-link')).toHaveCount(0)
  })

  test('renders MCP logs when only the logs store is connected', async ({ page }) => {
    await stubStores(page, { is_db_connected: false, is_logs_connected: true })
    // The page loads its logs only once it mounts, and a fresh database shows the empty state, so the
    // request is the marker that holds with or without data.
    const logsRequest = page.waitForResponse((r) => new URL(r.url()).pathname.endsWith('/api/mcp-logs') && r.ok())
    await page.goto('/workspace/mcp-logs')
    await logsRequest
    await expect(page.getByTestId('config-store-documentation-link')).toHaveCount(0)
  })

  test('shows the banner on pages that need the config store', async ({ page }) => {
    await stubStores(page, { is_db_connected: false, is_logs_connected: true })
    await page.goto('/workspace/providers')
    await expect(page.getByTestId('config-store-documentation-link')).toBeVisible()
  })

  test('shows the banner on the dashboard when no logs store is connected', async ({ page }) => {
    await stubStores(page, { is_db_connected: false, is_logs_connected: false })
    await page.goto('/workspace/dashboard')
    await expect(page.getByTestId('config-store-documentation-link')).toBeVisible()
  })
})

test.describe('Dashboard user ranking sources', () => {
  // Stubs the user rankings so the default source does not depend on the governance data in the database.
  // An uncapped (export) request calls `hold.onStart` and waits for `hold.released` when a hold is given,
  // so a test can act while the export request is in flight.
  async function stubUserRankings(page: Page, governanceID: string, hold?: { onStart: () => void; released: Promise<void> }) {
    await page.route(
      (url) => url.pathname.endsWith('/api/logs/rankings/by-dimension'),
      async (route) => {
        const params = new URL(route.request().url()).searchParams
        const dimension = params.get('dimension')
        const id = dimension === 'metadata_user' ? 'metadata-bob' : governanceID
        const row = {
          id, name: id, total_requests: 2, total_tokens: 25, total_cost: 0.03,
          trend: { has_previous_period: false, requests_trend: 0, tokens_trend: null, cost_trend: null },
        }
        const all = params.get('all') === 'true'
        if (all && hold) {
          hold.onStart()
          await hold.released
        }
        const rankings = all ? [row, { ...row, id: 'extra', name: 'extra' }] : [row]
        await route.fulfill({ json: { dimension, rankings } })
      },
    )
  }

  async function exportCSV(page: Page, item: 'export-csv-current-tab' | 'export-csv-all-tabs'): Promise<string> {
    const download = page.waitForEvent('download')
    await page.getByTestId('dashboard-export-trigger').click()
    await page.getByTestId('export-csv-item').hover()
    await page.getByTestId(item).click()
    return readFileSync(await (await download).path(), 'utf8')
  }

  const table = (page: Page) => page.getByTestId('dashboard-user-rankings-table')

  for (const governanceID of ['unassigned', 'governance-alice']) {
    test.describe(`with governance user ${governanceID}`, () => {
      test.beforeEach(async ({ page }) => {
        await stubUserRankings(page, governanceID)
        await page.goto('/workspace/dashboard?tab=user-rankings')
      })

      test('selects the default and exports the selected source', async ({ page }) => {
        await expect(table(page)).toContainText(governanceID === 'unassigned' ? 'metadata-bob' : governanceID)
        await page.getByTestId('dashboard-user-rankings-user').click()
        await expect(table(page)).toContainText(governanceID)
        await page.getByTestId('dashboard-user-rankings-metadata_user').click()
        await expect(table(page)).toContainText('metadata-bob')

        const csv = await exportCSV(page, 'export-csv-current-tab')
        expect(csv).toContain('metadata-bob')
        expect(csv).toContain('extra')
        expect(csv).not.toContain(governanceID)
      })
    })
  }

  test.describe('a chosen source', () => {
    test.beforeEach(async ({ page }) => {
      await stubUserRankings(page, 'governance-alice')
      await page.goto('/workspace/dashboard?tab=user-rankings')
    })

    test('survives a tab switch and an all-tabs export', async ({ page }) => {
      await expect(table(page)).toContainText('governance-alice')
      await page.getByTestId('dashboard-user-rankings-metadata_user').click()
      await expect(page).toHaveURL(/user_source=metadata_user/)

      await page.getByTestId('dashboard-tab-overview').click()
      // Tabs that don't fit collapse into an overflow menu without their testid.
      const userTab = page.getByTestId('dashboard-tab-user-rankings')
      if (await userTab.isVisible()) {
        await userTab.click()
      } else {
        await page.getByTestId('tabs-overflow-trigger').click()
        await page.getByRole('menuitem', { name: /user rankings/i }).click()
      }
      await expect(page.getByTestId('dashboard-user-rankings-metadata_user')).toHaveAttribute('aria-pressed', 'true')
      await expect(table(page)).toContainText('metadata-bob')

      const csv = await exportCSV(page, 'export-csv-all-tabs')
      const section = csv.split('# user-rankings')[1]?.split('\n# ')[0] ?? ''
      expect(section).toContain('metadata-bob')
      expect(section).toContain('extra')
      expect(section).not.toContain('governance-alice')
    })
  })

  test.describe('during an export', () => {
    let release = () => {}
    let started: Promise<void>
    test.beforeEach(async ({ page }) => {
      let markStarted = () => {}
      started = new Promise<void>((resolve) => { markStarted = resolve })
      const released = new Promise<void>((resolve) => { release = resolve })
      await stubUserRankings(page, 'governance-alice', { onStart: () => markStarted(), released })
      await page.goto('/workspace/dashboard?tab=user-rankings')
    })

    test('locks the source buttons until the export finishes', async ({ page }) => {
      const metadataButton = page.getByTestId('dashboard-user-rankings-metadata_user')
      await expect(table(page)).toContainText('governance-alice')
      await expect(metadataButton).toBeEnabled()

      const csv = exportCSV(page, 'export-csv-current-tab')
      // Check the lock while the uncapped request is in flight, not just when the export starts.
      await started
      await expect(metadataButton).toBeDisabled()
      await expect(page.getByTestId('dashboard-user-rankings-user')).toBeDisabled()
      release()

      const text = await csv
      expect(text).toContain('governance-alice')
      expect(text).toContain('extra')
      await expect(metadataButton).toBeEnabled()
    })

    test('keeps the exported source when Back changes the URL', async ({ page }) => {
      const metadataButton = page.getByTestId('dashboard-user-rankings-metadata_user')
      await expect(table(page)).toContainText('governance-alice')
      await metadataButton.click()
      await expect(page).toHaveURL(/user_source=metadata_user/)
      await expect(table(page)).toContainText('metadata-bob')

      const csv = exportCSV(page, 'export-csv-current-tab')
      await started
      await page.goBack()
      await expect(page).not.toHaveURL(/user_source=metadata_user/)
      await expect(metadataButton).toHaveAttribute('aria-pressed', 'true')
      release()

      const text = await csv
      expect(text).toContain('metadata-bob')
      expect(text).toContain('extra')
      expect(text).not.toContain('governance-alice')
      // The view follows the URL again once the export is done.
      await expect(table(page)).toContainText('governance-alice')
    })
  })
})
