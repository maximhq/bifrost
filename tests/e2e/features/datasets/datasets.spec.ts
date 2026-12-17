import { expect, test } from '../../core/fixtures/base.fixture'
import { expectListLoadError } from '../../core/utils/test-helpers'
import { DatasetsPage } from './pages/datasets.page'

const createdIds: string[] = []
const uniqueName = (label: string) => `e2e ${label} ${Date.now()}-${Math.floor(Math.random() * 1e6)}`

const CSV = 'input,expected_output,persona\n"hello, world",hi,admin\nsecond question,second answer,guest\n'

test.describe('Datasets', () => {
  test.afterEach(async ({ request }) => {
    for (const id of [...createdIds]) {
      try {
        await DatasetsPage.deleteViaApi(request, id)
      } catch (e) {
        console.error(`[CLEANUP] Failed to delete dataset ${id}:`, e)
      }
    }
    createdIds.length = 0
  })

  test('should show the load error instead of the empty state when datasets fail to load', async ({ datasetsPage, page }) => {
    await datasetsPage.goto()
    await expectListLoadError(page, '/api/evals/datasets', 'datasets-load-error', 'datasets-empty-state')
  })

  test('should create a dataset from a template and list it in the sidebar', async ({ datasetsPage, page, request }) => {
    const name = uniqueName('template')
    const id = await datasetsPage.create(name, 'qa', (created) => createdIds.push(created))

    const dataset = await DatasetsPage.getViaApi(request, id)
    expect(dataset.columns.map((column: { name: string }) => column.name)).toEqual(['input', 'expected_output'])
    await expect(datasetsPage.grid).toBeVisible()

    // Opening the screen selects nothing. The sidebar finds the dataset and opens it.
    await datasetsPage.goto()
    await expect(page.getByTestId('datasets-none-selected')).toBeVisible()
    await page.getByTestId('datasets-search-input').fill(name)
    await page.getByTestId(`dataset-row-${name}`).click()
    await expect(page.getByTestId('dataset-detail-page')).toBeVisible()
    expect(datasetsPage.datasetId()).toBe(id)
  })

  test('should file a dataset under a folder and keep it when the folder is deleted', async ({ datasetsPage, page, request }) => {
    const name = uniqueName('filed')
    const folder = uniqueName('folder')
    const id = await datasetsPage.create(name, 'qa', (created) => createdIds.push(created))

    await page.getByTestId('datasets-add-menu').click()
    await page.getByTestId('datasets-create-folder-btn').click()
    await page.getByTestId('dataset-folder-name-input').fill(folder)
    await page.getByTestId('dataset-folder-submit-btn').click()
    await expect(page.getByTestId(`dataset-folder-${folder}`)).toBeVisible()

    const folders = await (await request.get('/api/evals/datasets/folders')).json()
    const folderId = folders.folders.find((item: { name: string }) => item.name === folder).id
    const moved = await request.put(`/api/evals/datasets/${id}/folder`, { data: { folder_id: folderId } })
    expect(moved.ok()).toBeTruthy()
    await datasetsPage.gotoDataset(id)
    // The folder of the selected dataset opens on its own.
    await expect(page.getByTestId(`dataset-row-${name}`)).toBeVisible()

    await page.getByTestId(`dataset-folder-${folder}`).hover()
    await page.getByTestId(`dataset-folder-actions-${folder}`).click()
    await page.getByTestId('dataset-folder-delete').click()
    await page.getByTestId('dataset-folder-delete-confirm-btn').click()
    await expect(page.getByTestId(`dataset-folder-${folder}`)).toHaveCount(0)
    await expect(page.getByTestId(`dataset-row-${name}`)).toBeVisible()
    expect((await DatasetsPage.getViaApi(request, id)).folder_id).toBeUndefined()
  })

  test('should import a CSV, save it as a version and keep that version after an edit', async ({ datasetsPage, page, request }) => {
    const id = await datasetsPage.create(uniqueName('import'), 'csv', (created) => createdIds.push(created))

    // Starting from a CSV opens the import step. The header becomes the columns.
    await datasetsPage.importCsv(CSV)
    const dataset = await DatasetsPage.getViaApi(request, id)
    expect(dataset.columns.map((column: { name: string }) => column.name)).toEqual(['input', 'expected_output', 'persona'])
    expect(dataset.head_version).toBe(1)

    const imported = await DatasetsPage.rowsViaApi(request, id)
    expect(imported.total).toBe(2)
    const inputColumn = dataset.columns[0].id
    expect(imported.rows[0].cells[inputColumn]).toBe('hello, world')

    // Delete a row through the API, then save the draft from the page.
    const deleted = await request.post(`/api/evals/datasets/${id}/rows/delete`, { data: { row_ids: [imported.rows[0].id] } })
    expect(deleted.ok()).toBeTruthy()
    await datasetsPage.gotoDataset(id)
    await expect(datasetsPage.saveVersionBtn).toBeEnabled()
    await datasetsPage.saveVersionBtn.click()
    await expect(datasetsPage.saveVersionBtn).toBeDisabled()

    // The save created version 2 from the draft, which holds the one remaining row.
    await expect.poll(async () => (await DatasetsPage.getViaApi(request, id)).head_version).toBe(2)
    expect((await DatasetsPage.rowsViaApi(request, id, 2)).total).toBe(1)
    expect((await DatasetsPage.rowsViaApi(request, id)).total).toBe(1)
    expect((await DatasetsPage.rowsViaApi(request, id, 1)).total).toBe(2)

    // An old version opens read-only.
    await datasetsPage.versionPicker.click()
    await page.getByTestId('dataset-version-option-1').click()
    await expect(page.getByTestId('dataset-readonly-banner')).toBeVisible()
    await expect(datasetsPage.saveVersionBtn).toBeDisabled()
  })

  const csvFile = (name: string, csv: string) => ({ name, mimeType: 'text/csv', buffer: Buffer.from(csv) })
  const PREVIEW_ROUTE = '**/api/evals/datasets/*/import/preview'

  test('should keep Import disabled when the replacement file fails to preview', async ({ datasetsPage, page }) => {
    const id = await datasetsPage.create(uniqueName('import-preview-fails'), 'qa', (created) => createdIds.push(created))
    await datasetsPage.openImport()
    const fileInput = page.getByTestId('dataset-import-file-input')
    await fileInput.setInputFiles(csvFile('first.csv', 'input,expected_output\na,b\n'))
    await expect(page.getByTestId('dataset-import-submit-btn')).toBeEnabled()

    await page.route(PREVIEW_ROUTE, (route) => route.fulfill({ status: 400, contentType: 'application/json', body: '{"error":{"message":"bad file"}}' }))
    await fileInput.setInputFiles(csvFile('second.csv', 'expected_output,input\nb,a\n'))
    await expect(page.getByTestId('dataset-import-error')).toBeVisible()
    await expect(page.getByTestId('dataset-import-target-0')).toHaveCount(0)
    await expect(page.getByTestId('dataset-import-submit-btn')).toBeDisabled()
  })

  test('should map a file from the preview of the file that is still selected', async ({ datasetsPage, page }) => {
    const id = await datasetsPage.create(uniqueName('import-stale-preview'), 'qa', (created) => createdIds.push(created))
    await datasetsPage.openImport()

    let release: () => void = () => undefined
    const gate = new Promise<void>((resolve) => {
      release = resolve
    })
    let calls = 0
    await page.route(PREVIEW_ROUTE, async (route) => {
      calls += 1
      if (calls === 1) await gate
      await route.continue()
    })
    const fileInput = page.getByTestId('dataset-import-file-input')
    await fileInput.setInputFiles(csvFile('a.csv', 'stale_header,other\n1,2\n'))
    await fileInput.setInputFiles(csvFile('b.csv', 'current_header,other\n1,2\n'))
    await expect(page.getByTestId('dataset-import-dialog').getByText('current_header')).toBeVisible()
    release()
    await page.waitForTimeout(500)
    await expect(page.getByTestId('dataset-import-dialog').getByText('current_header')).toBeVisible()
    await expect(page.getByTestId('dataset-import-dialog').getByText('stale_header')).toHaveCount(0)
  })

  test('should map a file with no header row by position and offer every field of its widest record', async ({ datasetsPage, page, request }) => {
    const id = await datasetsPage.create(uniqueName('import-headerless'), 'qa', (created) => createdIds.push(created))
    await datasetsPage.openImport()
    const fileInput = page.getByTestId('dataset-import-file-input')
    await fileInput.setInputFiles(csvFile('first.csv', 'input,expected_output\na,b\n'))
    await expect(page.getByTestId('dataset-import-target-0')).toBeVisible()
    await page.getByTestId('dataset-import-header-checkbox').click()

    // The first record has one field and the next has two: both positions can be mapped,
    // and the first record's value is not taken as a column name.
    await fileInput.setInputFiles(csvFile('headerless.csv', 'persona\nb,c\n'))
    await expect(page.getByTestId('dataset-import-target-1')).toBeVisible()
    const isImport = (url: string) => url.includes('/import') && !url.includes('/preview')
    const imported = page.waitForRequest((request) => isImport(request.url()) && request.method() === 'POST')
    const answered = page.waitForResponse((response) => isImport(response.url()) && response.request().method() === 'POST')
    await page.getByTestId('dataset-import-submit-btn').click()
    // The client sends the header flag and the mapping as query parameters; the body is the CSV text.
    const params = new URL((await imported).url()).searchParams
    expect(params.get('has_header')).toBe('false')
    const mapping: { index: number; column_id?: string; name?: string }[] = JSON.parse(params.get('mapping') ?? '[]')
    const byIndex = new Map(mapping.map((entry) => [entry.index, entry]))
    expect(byIndex.get(0)?.column_id).toBeTruthy()
    expect(byIndex.get(1)?.column_id).toBeTruthy()
    expect(byIndex.get(0)?.name).toBeUndefined()
    expect((await answered).ok()).toBeTruthy()

    // The second record holds its second field in the column the second position maps to.
    const rows = await DatasetsPage.rowsViaApi(request, id)
    const second = rows.rows.find((row: { cells: Record<string, unknown> }) => row.cells[byIndex.get(1)!.column_id!] === 'c')
    expect(second).toBeTruthy()
    expect(second.cells[byIndex.get(0)!.column_id!]).toBe('b')
  })

  test('should import a CSV dropped on the drop zone', async ({ datasetsPage, page, request }) => {
    const id = await datasetsPage.create(uniqueName('import-drop'), 'qa', (created) => createdIds.push(created))
    await datasetsPage.openImport()
    const dataTransfer = await page.evaluateHandle((csv) => {
      const transfer = new DataTransfer()
      transfer.items.add(new File([csv], 'dropped.csv', { type: 'text/csv' }))
      return transfer
    }, CSV)
    await page.getByTestId('dataset-import-dropzone').dispatchEvent('drop', { dataTransfer })
    await expect(page.getByTestId('dataset-import-target-0')).toBeVisible()
    await page.getByTestId('dataset-import-submit-btn').click()
    await expect(page.getByTestId('dataset-import-dialog')).toBeHidden()
    const dropped = await DatasetsPage.rowsViaApi(request, id)
    expect(dropped.total).toBe(2)
    const columns: { id: string; name: string }[] = (await DatasetsPage.getViaApi(request, id)).columns
    const columnId = (name: string) => columns.find((column) => column.name === name)?.id ?? ''
    const read = (row: { cells: Record<string, string> }) => [row.cells[columnId('input')], row.cells[columnId('expected_output')], row.cells[columnId('persona')]]
    expect(columnId('persona')).not.toBe('')
    expect(dropped.rows.map(read)).toEqual(
      expect.arrayContaining([
        ['hello, world', 'hi', 'admin'],
        ['second question', 'second answer', 'guest'],
      ]),
    )
  })

  test('should restore an earlier version from the history', async ({ datasetsPage, page, request }) => {
    const id = await datasetsPage.create(uniqueName('restore'), 'csv', (created) => createdIds.push(created))
    await datasetsPage.importCsv(CSV)
    const rows = await DatasetsPage.rowsViaApi(request, id)
    await request.post(`/api/evals/datasets/${id}/rows/delete`, { data: { row_ids: rows.rows.map((row: { id: string }) => row.id) } })
    await request.post(`/api/evals/datasets/${id}/versions`, { data: {} })
    expect((await DatasetsPage.rowsViaApi(request, id)).total).toBe(0)

    await datasetsPage.gotoDataset(id)
    await datasetsPage.openActions()
    await page.getByTestId('dataset-history-btn').click()
    await page.getByTestId('dataset-history-version-1').click()
    await page.getByTestId('dataset-version-restore-btn').click()
    await page.getByTestId('dataset-version-confirm-btn').click()

    await expect.poll(async () => (await DatasetsPage.rowsViaApi(request, id)).total).toBe(2)
    const dataset = await DatasetsPage.getViaApi(request, id)
    expect(dataset.head_version).toBe(3)
  })

  test('should offer a retry when the first page of rows fails to load', async ({ datasetsPage, page, request }) => {
    const id = await datasetsPage.create(uniqueName('retry'), 'csv', (created) => createdIds.push(created))
    await datasetsPage.importCsv(CSV)
    expect((await DatasetsPage.rowsViaApi(request, id)).total).toBe(2)

    // The first read of the rows fails; every later one goes through.
    let failed = false
    await page.route('**/api/evals/datasets/*/rows?*', async (route) => {
      if (!failed && route.request().method() === 'GET') {
        failed = true
        await route.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ error: { message: 'rows unavailable' } }) })
        return
      }
      await route.continue()
    })
    await datasetsPage.gotoDataset(id)
    const retry = page.getByTestId('dataset-grid-retry-btn')
    await expect(retry).toBeVisible()
    await retry.click()
    await expect(page.getByTestId('dataset-grid-load-error')).toHaveCount(0)
    await expect(datasetsPage.grid).toBeVisible()
  })

  test('should keep a reopened Add to dataset dialog open when an earlier request finishes', async ({ datasetsPage, logsPage, page }) => {
    const name = uniqueName('curate')
    const id = await datasetsPage.create(name, 'qa', (created) => createdIds.push(created))

    // One synthetic log, so the logs table has a row whatever the gateway logged.
    const timestamp = new Date().toISOString()
    await page.route((url) => url.pathname === '/api/logs', async (route) => {
      if (route.request().method() !== 'GET') return route.continue()
      await route.fulfill({ json: {
        logs: [{
          id: `synthetic-curate-${Date.now()}`, object: 'chat.completion', timestamp, created_at: timestamp,
          provider: 'openai', model: 'synthetic-model', number_of_retries: 0, fallback_index: 0, status: 'success',
          stream: false, latency: 120, cost: 0, input_history: [], responses_input_history: [],
        }],
        pagination: { limit: 50, offset: 0, sort_by: 'timestamp', order: 'desc' },
        stats: { total_requests: 1, success_rate: 100, user_facing_success_rate: 100, user_facing_total_requests: 1, average_latency: 120, total_tokens: 0, prompt_tokens: 0, completion_tokens: 0, total_cost: 0 },
        has_logs: true,
      } })
    })
    // The add is held until the dialog has been closed and opened again.
    let release: () => void = () => {}
    const held = new Promise<void>((resolve) => { release = resolve })
    await page.route(`**/api/evals/datasets/${id}/rows/from-logs`, async (route) => {
      await held
      await route.fulfill({ json: { rows_added: 1, skipped: [] } })
    })

    await logsPage.goto()
    const openDialog = async () => {
      await page.getByTestId('log-actions-btn').first().click()
      await page.getByTestId('log-add-to-dataset-menu-item').click()
      await expect(page.getByTestId('add-to-dataset-dialog')).toBeVisible()
    }
    await openDialog()
    await page.getByTestId('add-to-dataset-select').click()
    await page.getByRole('option', { name }).click()
    const answered = page.waitForResponse((response) => response.url().includes(`/api/evals/datasets/${id}/rows/from-logs`))
    await page.getByTestId('add-to-dataset-submit-btn').click()
    await page.getByTestId('add-to-dataset-cancel-btn').click()
    await expect(page.getByTestId('add-to-dataset-dialog')).toHaveCount(0)

    await openDialog()
    release()
    await answered
    await expect(page.getByTestId('add-to-dataset-dialog')).toBeVisible()
    await expect(page.getByTestId('add-to-dataset-submit-btn')).toBeVisible()
  })

  test('should create a split and export the dataset', async ({ datasetsPage, page, request }) => {
    const id = await datasetsPage.create(uniqueName('split'), 'csv', (created) => createdIds.push(created))
    await datasetsPage.importCsv(CSV)
    await datasetsPage.createSplit('smoke')
    expect((await DatasetsPage.getViaApi(request, id)).splits).toHaveLength(1)

    const downloadPromise = page.waitForEvent('download')
    await datasetsPage.openActions()
    await page.getByTestId('dataset-export-csv').click()
    const download = await downloadPromise
    expect(download.suggestedFilename()).toMatch(/\.csv$/)

    const exported = await request.get(`/api/evals/datasets/${id}/export`)
    expect(await exported.text()).toBe(CSV)
  })
})
