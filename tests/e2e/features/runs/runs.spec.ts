import { expect, test } from '../../core/fixtures/base.fixture'
import { RunsPage } from './pages/runs.page'
import {
  createDatasetRunViaApi,
  createDatasetViaApi,
  createHumanEvaluatorViaApi,
  createProgrammaticEvaluatorViaApi,
  deleteDatasetViaApi,
  deleteEvaluatorViaApi,
  getRunEntriesViaApi,
  getRunViaApi,
  installStatisticalEvaluatorViaApi,
  listDatasetRowsViaApi,
  stopAndDeleteRunViaApi,
  updateDatasetRowOutputAndSaveVersionViaApi,
  updateHumanEvaluatorViaApi,
} from './runs.api'
import {
  buildBulkDatasetRows,
  EXACT_MATCH_CODE,
  EXACT_MATCH_ROW_PASSES,
  EXPECTED_EXACT_MATCH_MEAN,
  EXPECTED_FAIL_COUNT,
  EXPECTED_PASS_COUNT,
  EXPECTED_PASS_RATE,
  EXPECTED_ROUGE1_MEAN,
  FIVE_ROW_DATASET,
  NON_EMPTY_CODE,
  ROUGE1_ROW_PASSES,
  ROUGE1_ROW_SCORES,
  ROW_FIVE_MATCH_CODE,
  ROW_FIVE_OUTPUT,
  SLOW_EXACT_MATCH_CODE,
  uniqueRunName,
} from './runs.data'

test.describe('Eval runs end-to-end', () => {
  const runIds: string[] = []
  const datasetIds: string[] = []
  const evaluatorIds: string[] = []

  test.afterEach(async ({ request }) => {
    // Delete runs first: a dataset cannot be removed while a run references it. A run a failed test
    // left active is stopped first, since an active run cannot be deleted.
    for (const id of runIds.splice(0)) {
      await stopAndDeleteRunViaApi(request, id).catch((err) => console.error(`[CLEANUP] run ${id}:`, err))
    }
    for (const id of datasetIds.splice(0)) {
      await deleteDatasetViaApi(request, id).catch((err) => console.error(`[CLEANUP] dataset ${id}:`, err))
    }
    for (const id of evaluatorIds.splice(0)) {
      await deleteEvaluatorViaApi(request, id).catch((err) => console.error(`[CLEANUP] evaluator ${id}:`, err))
    }
  })

  test('steps 1-4: creates dataset and keyless evaluators, runs via dashboard UI, and verifies per-entry scores and summary pass rate', async ({
    page,
    request,
  }) => {
    const runsPage = new RunsPage(page)

    // Step 1: Create 5-row dataset via API (3 exact matches, 2 mismatches -> 60% pass rate).
    const datasetName = uniqueRunName('dataset-5rows')
    const { id: datasetId } = await createDatasetViaApi(request, datasetName, FIVE_ROW_DATASET, (id) => datasetIds.push(id))

    // Step 2: Create/install two keyless evaluators:
    // - programmatic exact match (boolean yes/no -> 3/5 = 60%, mean = 0.6)
    // - statistical ROUGE-1 built-in (numeric scores [1, 1, 0, 1, 0.5] -> 3/5 = 60%, mean = 0.7)
    const exactMatchName = uniqueRunName('exact-match')
    const rougeName = uniqueRunName('rouge-1')
    const exactMatchId = await createProgrammaticEvaluatorViaApi(request, exactMatchName, EXACT_MATCH_CODE, 'yes_no')
    evaluatorIds.push(exactMatchId)
    const rougeId = await installStatisticalEvaluatorViaApi(request, 'rouge_1', rougeName)
    evaluatorIds.push(rougeId)

    // Step 3: Start a run with target `dataset` from the dashboard UI.
    const runName = uniqueRunName('full-run')
    const runId = await runsPage.startDatasetRunFromUi({
      runName,
      datasetName,
      evaluatorNames: [exactMatchName, rougeName],
      track: (id) => runIds.push(id),
    })

    // Step 4: Wait for completion and verify summary + per-entry scores & verdicts.
    await runsPage.waitForStatus('completed')

    const run = await getRunViaApi(request, runId)
    expect(run.status).toBe('completed')
    expect(run.total).toBe(FIVE_ROW_DATASET.length)
    expect(run.passed).toBe(EXPECTED_PASS_COUNT)
    expect(run.counts.completed).toBe(FIVE_ROW_DATASET.length)
    expect(run.dataset_version).toBe(1)

    // Summary cards (hand-computed pass rate = 60%, 3 of 5 rows passed).
    await expect(page.getByTestId('run-card-pass-rate')).toContainText(`${EXPECTED_PASS_RATE}%`)
    await expect(page.getByTestId('run-card-pass-rate')).toContainText(`${EXPECTED_PASS_COUNT} of ${FIVE_ROW_DATASET.length}`)
    await expect(page.getByTestId('run-card-entries')).toContainText(`${FIVE_ROW_DATASET.length}`)

    // Evaluator breakdown table assertions using per-metric cell testids.
    const exactRow = runsPage.evaluatorRow(exactMatchName)
    await expect(exactRow.getByTestId(`run-evaluator-pass-rate-${exactMatchName}`)).toContainText(`${EXPECTED_PASS_RATE}%`)
    await expect(exactRow.getByTestId(`run-evaluator-mean-${exactMatchName}`)).toContainText(String(EXPECTED_EXACT_MATCH_MEAN))
    await expect(exactRow.getByTestId(`run-evaluator-scored-${exactMatchName}`)).toContainText(
      `${FIVE_ROW_DATASET.length} / ${FIVE_ROW_DATASET.length}`,
    )
    // Default run pass rule is >= 80%; 60% fails at run level.
    await expect(exactRow.getByTestId(`run-evaluator-verdict-${exactMatchName}`)).toContainText(/fail/i)

    const rougeRow = runsPage.evaluatorRow(rougeName)
    await expect(rougeRow.getByTestId(`run-evaluator-pass-rate-${rougeName}`)).toContainText(`${EXPECTED_PASS_RATE}%`)
    await expect(rougeRow.getByTestId(`run-evaluator-mean-${rougeName}`)).toContainText(String(EXPECTED_ROUGE1_MEAN))
    await expect(rougeRow.getByTestId(`run-evaluator-scored-${rougeName}`)).toContainText(
      `${FIVE_ROW_DATASET.length} / ${FIVE_ROW_DATASET.length}`,
    )
    await expect(rougeRow.getByTestId(`run-evaluator-verdict-${rougeName}`)).toContainText(/fail/i)

    // Entries table: verify column headers & per-entry scores + pass/fail tones via ResultCell testids.
    await expect(page.getByTestId(`run-entries-head-${exactMatchName}`)).toContainText(String(EXPECTED_EXACT_MATCH_MEAN))
    await expect(page.getByTestId(`run-entries-head-${rougeName}`)).toContainText(String(EXPECTED_ROUGE1_MEAN))

    for (let i = 0; i < FIVE_ROW_DATASET.length; i++) {
      const row = runsPage.entryRow(i + 1)
      await expect(row).toBeVisible()
      await expect(row).toContainText(FIVE_ROW_DATASET[i].input)
      await expect(row).toContainText(FIVE_ROW_DATASET[i].output)

      const exactCell = row.getByTestId(`run-entry-cell-${exactMatchName}`)
      const rougeCell = row.getByTestId(`run-entry-cell-${rougeName}`)
      await expect(exactCell).toHaveAttribute('data-tone', EXACT_MATCH_ROW_PASSES[i] ? 'pass' : 'fail')
      await expect(rougeCell).toHaveAttribute('data-tone', ROUGE1_ROW_PASSES[i] ? 'pass' : 'fail')
      await expect(rougeCell).toHaveText(new RegExp(`^${String(ROUGE1_ROW_SCORES[i]).replace('.', '\\.')}(?![.\\d])`))
    }

    // Verify per-entry details via EntryPanel for both a passing row (row 1) and failing row (row 5 with 0.5 ROUGE-1).
    await runsPage.openEntryRow(1)
    await expect(page.getByTestId('run-entry-status')).toContainText(/completed/i)
    await expect(page.getByTestId('run-entry-verdict')).toContainText(/pass/i)
    await expect(page.getByTestId('run-entry-attempt')).toContainText('1')
    await expect(page.getByTestId('run-entry-field-input')).toContainText(FIVE_ROW_DATASET[0].input)
    await expect(page.getByTestId('run-entry-field-output')).toContainText(FIVE_ROW_DATASET[0].output)
    await expect(page.getByTestId('run-entry-field-expected')).toContainText(FIVE_ROW_DATASET[0].expected_output)
    await expect(page.getByTestId(`run-entry-result-${exactMatchName}`)).toContainText(/pass/i)
    await expect(page.getByTestId(`run-entry-result-${rougeName}`)).toContainText('1')
    await runsPage.closeEntryPanel()

    await runsPage.openEntryRow(5)
    await expect(page.getByTestId('run-entry-status')).toContainText(/completed/i)
    await expect(page.getByTestId('run-entry-verdict')).toContainText(/fail/i)
    await expect(page.getByTestId('run-entry-field-output')).toContainText(FIVE_ROW_DATASET[4].output)
    await expect(page.getByTestId(`run-entry-result-${exactMatchName}`)).toContainText(/fail/i)
    await expect(page.getByTestId(`run-entry-result-${rougeName}`)).toContainText('0.5')
    await runsPage.closeEntryPanel()

    // Filter to not-passed entries and confirm exactly the 2 failing rows appear: dataset rows 3 and 5.
    await page.getByTestId('run-entries-filter-notPassed').click()
    const failingRows = FIVE_ROW_DATASET.filter((_, i) => !EXACT_MATCH_ROW_PASSES[i])
    expect(failingRows).toHaveLength(EXPECTED_FAIL_COUNT)
    for (let i = 0; i < failingRows.length; i++) {
      await expect(runsPage.entryRow(i + 1)).toContainText(failingRows[i].input)
    }
    await expect(runsPage.entryRow(EXPECTED_FAIL_COUNT + 1)).toHaveCount(0)

    // At a phone width the filter tabs that do not fit move into the overflow menu instead of
    // running past the report.
    await page.setViewportSize({ width: 320, height: 800 })
    await expect(page.getByTestId('tabs-overflow-trigger')).toBeVisible()
    const reportBox = await page.getByTestId('run-report-page').boundingBox()
    for (const filterTab of await page.locator('[data-testid^="run-entries-filter-"]:visible').all()) {
      const box = await filterTab.boundingBox()
      expect((box?.x ?? 0) + (box?.width ?? 0)).toBeLessThanOrEqual((reportBox?.x ?? 0) + (reportBox?.width ?? 0) + 1)
    }
  })

  test('step 5a & 5b: stops an active run mid-run, reruns stopped entries, and reruns a single entry', async ({
    page,
    request,
  }) => {
    test.setTimeout(120_000)
    const runsPage = new RunsPage(page)

    // Pre-warm the runs route so navigating to the active run opens immediately while it is still running.
    await runsPage.goto()

    // 50 rows with a bounded Starlark busy-loop keeps the run active for ~15s.
    const bulkRows = buildBulkDatasetRows(50)
    const datasetName = uniqueRunName('slow-dataset')
    const { id: datasetId } = await createDatasetViaApi(request, datasetName, bulkRows, (id) => datasetIds.push(id))

    const slowEvalName = uniqueRunName('slow-exact')
    const slowEvalId = await createProgrammaticEvaluatorViaApi(request, slowEvalName, SLOW_EXACT_MATCH_CODE, 'yes_no')
    evaluatorIds.push(slowEvalId)

    const runName = uniqueRunName('stoppable-run')
    const started = await createDatasetRunViaApi(request, runName, datasetId, [slowEvalId])
    runIds.push(started.id)

    await runsPage.gotoRun(started.id)
    const stopBtn = page.getByTestId('run-stop-btn')
    await expect(stopBtn).toBeVisible({ timeout: 10_000 })
    // While the run is active, Add evaluators is hidden.
    await expect(page.getByTestId('run-add-evaluators-btn')).toHaveCount(0)
    await stopBtn.click()

    await runsPage.waitForStatus('stopped', 30_000)

    const stoppedRun = await getRunViaApi(request, started.id)
    expect(stoppedRun.status).toBe('stopped')
    expect((stoppedRun.counts.stopped ?? 0) > 0 || (stoppedRun.counts.completed ?? 0) < bulkRows.length).toBeTruthy()

    // Once settled, Add evaluators becomes available on the stopped run.
    await expect(page.getByTestId('run-add-evaluators-btn')).toBeVisible({ timeout: 15_000 })

    // Step 5b (part 1): Rerun stopped entries via the "Rerun failed" button on the report.
    const rerunFailedBtn = page.getByTestId('run-rerun-failed-btn')
    await expect(rerunFailedBtn).toBeVisible({ timeout: 10_000 })
    await rerunFailedBtn.click()

    await runsPage.waitForStatus('completed', 90_000)
    // Once all entries complete, Rerun failed is hidden.
    await expect(rerunFailedBtn).toHaveCount(0)
    const finishedRun = await getRunViaApi(request, started.id)
    expect(finishedRun.status).toBe('completed')
    expect(finishedRun.counts.completed).toBe(bulkRows.length)
    expect(finishedRun.passed).toBe(25) // odd indices 1,3,...,49 match -> 25 / 50 = 50%

    // Step 5b (part 2): Rerun a single entry from EntryPanel and confirm its attempt goes up by one while
    // the other rows stay as they were. Row 1 may already be past attempt 1 if the stop cut it short.
    const entriesBefore = (await getRunEntriesViaApi(request, started.id)).entries
    const firstBefore = entriesBefore.find((e) => e.seq === 1)!
    const secondBefore = entriesBefore.find((e) => e.seq === 2)!
    const attemptText = (attempt: number) => new RegExp(`\\b${attempt}\\b`)
    await runsPage.openEntryRow(1)
    await expect(page.getByTestId('run-entry-attempt')).toContainText(attemptText(firstBefore.attempt))
    await expect(page.getByTestId('run-entry-rerun-btn')).toBeVisible()
    await page.getByTestId('run-entry-rerun-btn').click()

    await expect
      .poll(
        async () => {
          const entries = await getRunEntriesViaApi(request, started.id)
          const first = entries.entries.find((e) => e.seq === 1)
          return first?.attempt === firstBefore.attempt + 1 && first?.status === 'completed'
        },
        { timeout: 60_000 },
      )
      .toBe(true)

    await expect(page.getByTestId('run-entry-attempt')).toContainText(attemptText(firstBefore.attempt + 1), { timeout: 15_000 })
    await runsPage.waitForStatus('completed', 60_000)
    const secondAfter = (await getRunEntriesViaApi(request, started.id)).entries.find((e) => e.seq === 2)
    expect(secondAfter).toMatchObject({ attempt: secondBefore.attempt, status: secondBefore.status })
    expect((await getRunViaApi(request, started.id)).counts.completed).toBe(bulkRows.length)
  })

  test('step 5c: adds an evaluator to a finished run and scores stored outputs without rerunning target', async ({
    page,
    request,
  }) => {
    const runsPage = new RunsPage(page)

    const datasetName = uniqueRunName('add-eval-ds')
    const { id: datasetId } = await createDatasetViaApi(request, datasetName, FIVE_ROW_DATASET, (id) => datasetIds.push(id))

    const exactMatchName = uniqueRunName('initial-exact')
    const exactMatchId = await createProgrammaticEvaluatorViaApi(request, exactMatchName, EXACT_MATCH_CODE, 'yes_no')
    evaluatorIds.push(exactMatchId)

    const nonEmptyName = uniqueRunName('added-non-empty')
    const nonEmptyId = await createProgrammaticEvaluatorViaApi(request, nonEmptyName, NON_EMPTY_CODE, 'yes_no')
    evaluatorIds.push(nonEmptyId)

    const run = await createDatasetRunViaApi(request, uniqueRunName('add-eval-run'), datasetId, [exactMatchId])
    runIds.push(run.id)

    await runsPage.gotoRun(run.id)
    await runsPage.waitForStatus('completed')
    await expect(runsPage.evaluatorRow(exactMatchName)).toContainText(`${EXPECTED_PASS_RATE}%`)
    await expect(runsPage.evaluatorRow(nonEmptyName)).toHaveCount(0)

    // Adding an evaluator scores the stored outputs: no entry is run again.
    const entryAttempts = async () =>
      (await getRunEntriesViaApi(request, run.id)).entries
        .map((e) => ({ id: e.id, attempt: e.attempt }))
        .sort((a, b) => a.id.localeCompare(b.id))
    const attemptsBefore = await entryAttempts()

    // Add second evaluator via the Add Evaluators dialog.
    await runsPage.addEvaluatorsOnReport([nonEmptyName])

    // Wait until the added evaluator has scored all 5 rows and the run returns to completed.
    await expect
      .poll(
        async () => {
          const latest = await getRunViaApi(request, run.id)
          const addedSummary = latest.summary?.evaluators.find((e) => e.evaluator_id === nonEmptyId)
          return latest.status === 'completed' && addedSummary?.scored === FIVE_ROW_DATASET.length
        },
        { timeout: 60_000 },
      )
      .toBe(true)
    expect(await entryAttempts()).toEqual(attemptsBefore)

    await runsPage.waitForStatus('completed')
    await expect(runsPage.evaluatorRow(nonEmptyName)).toContainText('100%')
    await expect(runsPage.evaluatorRow(nonEmptyName)).toContainText(`${FIVE_ROW_DATASET.length} / ${FIVE_ROW_DATASET.length}`)
    await expect(runsPage.evaluatorRow(nonEmptyName)).toContainText(/pass/i)
    await expect(page.getByTestId(`run-entries-head-${nonEmptyName}`)).toBeVisible()

    // Original evaluator results stay intact (still 60%, 3/5 passed overall).
    await expect(runsPage.evaluatorRow(exactMatchName)).toContainText(`${EXPECTED_PASS_RATE}%`)
    await expect(page.getByTestId('run-card-pass-rate')).toContainText(`${EXPECTED_PASS_RATE}%`)
  })

  test('step 5d: submits a human review and overrides the result, updating entry verdict and summary pass rate', async ({
    page,
    request,
  }) => {
    const runsPage = new RunsPage(page)

    const datasetName = uniqueRunName('review-ds')
    const { id: datasetId } = await createDatasetViaApi(request, datasetName, FIVE_ROW_DATASET, (id) => datasetIds.push(id))

    const exactMatchName = uniqueRunName('review-exact')
    const exactMatchId = await createProgrammaticEvaluatorViaApi(request, exactMatchName, EXACT_MATCH_CODE, 'yes_no')
    evaluatorIds.push(exactMatchId)

    const humanEvalName = uniqueRunName('human-check')
    const humanEvalId = await createHumanEvaluatorViaApi(request, humanEvalName, 'yes_no')
    evaluatorIds.push(humanEvalId)

    const run = await createDatasetRunViaApi(request, uniqueRunName('review-run'), datasetId, [exactMatchId, humanEvalId])
    runIds.push(run.id)

    await runsPage.gotoRun(run.id)
    await runsPage.waitForStatus('completed')

    // Confirm initially row 1 passed exact-match while human evaluator is awaiting review.
    await runsPage.openEntryRow(1)
    const humanCard = page.getByTestId(`run-entry-result-${humanEvalName}`)
    await expect(humanCard).toContainText(/waiting/i)
    await expect(humanCard.getByTestId('run-review-form')).toBeVisible()
    // A yes_no human evaluator renders only Yes/No controls, not a free-text score input.
    await expect(humanCard.getByTestId('run-review-yes-btn')).toBeEnabled()
    await expect(humanCard.getByTestId('run-review-no-btn')).toBeEnabled()
    await expect(humanCard.getByTestId('run-review-score-input')).toHaveCount(0)
    await expect(humanCard.getByTestId('run-review-save-btn')).toHaveCount(0)

    // First review: mark row 1 as Yes (Pass).
    await runsPage.submitHumanYesNoReview(humanEvalName, true, 'Initial approval')
    await expect(page.getByTestId(`run-entry-result-${humanEvalName}`)).toContainText(/pass/i)
    await expect(page.getByTestId(`run-entry-result-${humanEvalName}`)).toContainText('Initial approval')
    await expect(page.getByTestId('run-entry-verdict')).toContainText(/pass/i)

    // Verify pass rate is still 60% (3/5) when row 1 passes both exact match and human review.
    await expect
      .poll(async () => (await getRunViaApi(request, run.id)).passed, { timeout: 15_000 })
      .toBe(EXPECTED_PASS_COUNT)

    // Override that same human review result to No (Fail).
    await runsPage.submitHumanYesNoReview(humanEvalName, false, 'Overridden to fail')
    await expect(page.getByTestId(`run-entry-result-${humanEvalName}`)).toContainText(/fail/i)
    await expect(page.getByTestId(`run-entry-result-${humanEvalName}`)).toContainText('Overridden to fail')
    await expect(page.getByTestId('run-entry-verdict')).toContainText(/fail/i)

    await runsPage.closeEntryPanel()

    // Summary pass rate drops from 3/5 (60%) to 2/5 (40%) because row 1 now fails the human evaluator.
    const expectedOverriddenPassed = EXPECTED_PASS_COUNT - 1
    const expectedOverriddenRate = Math.round((expectedOverriddenPassed / FIVE_ROW_DATASET.length) * 100)
    await expect
      .poll(async () => (await getRunViaApi(request, run.id)).passed, { timeout: 15_000 })
      .toBe(expectedOverriddenPassed)

    await expect(page.getByTestId('run-card-pass-rate')).toContainText(`${expectedOverriddenRate}%`)
    const passRate = runsPage.evaluatorRow(humanEvalName).getByTestId(`run-evaluator-pass-rate-${humanEvalName}`)
    await expect(passRate).toHaveText(/^\s*0%\s*$/)
  })

  test('step 5e: compares two runs on the same dataset (side-by-side compare page and inline baseline)', async ({
    page,
    request,
  }) => {
    const runsPage = new RunsPage(page)

    // Dataset v1: 3/5 exact match (60%), ROUGE-1 mean = 0.7.
    const datasetName = uniqueRunName('compare-ds')
    const { id: datasetId, columns } = await createDatasetViaApi(request, datasetName, FIVE_ROW_DATASET, (id) => datasetIds.push(id))

    const exactMatchName = uniqueRunName('compare-exact')
    const exactMatchId = await createProgrammaticEvaluatorViaApi(request, exactMatchName, EXACT_MATCH_CODE, 'yes_no')
    evaluatorIds.push(exactMatchId)

    // A second evaluator that improves on a different row than the first: it passes only the output
    // dataset v3 puts on row 5, so against v1 its improved rows are not the exact-match evaluator's.
    const rowFiveName = uniqueRunName('compare-row5')
    const rowFiveId = await createProgrammaticEvaluatorViaApi(request, rowFiveName, ROW_FIVE_MATCH_CODE, 'yes_no')
    evaluatorIds.push(rowFiveId)

    const runAName = uniqueRunName('baseline-v1')
    const runA = await createDatasetRunViaApi(request, runAName, datasetId, [exactMatchId, rowFiveId])
    runIds.push(runA.id)
    await expect.poll(async () => (await getRunViaApi(request, runA.id)).status, { timeout: 60_000 }).toBe('completed')

    // Fix row 3 ('green' -> 'blue') and save dataset v2: now 4/5 exact match (80%, +0.2 mean delta, 1 improved).
    const outputCol = columns.find((col) => col.name === 'output')
    expect(outputCol).toBeDefined()
    const { rows } = await listDatasetRowsViaApi(request, datasetId)
    const row3 = rows[2]
    expect(row3).toBeDefined()
    const v2 = await updateDatasetRowOutputAndSaveVersionViaApi(request, datasetId, row3.id, outputCol!.id, 'blue')
    expect(v2).toBe(2)
    // Fix row 5's output too (v3): only the second evaluator passes it, so it improves on row 5 alone.
    const row5 = rows[4]
    expect(row5).toBeDefined()
    const v3 = await updateDatasetRowOutputAndSaveVersionViaApi(request, datasetId, row5.id, outputCol!.id, ROW_FIVE_OUTPUT)
    expect(v3).toBe(3)

    const runBName = uniqueRunName('candidate-v2')
    const runB = await createDatasetRunViaApi(request, runBName, datasetId, [exactMatchId, rowFiveId], v3)
    runIds.push(runB.id)
    await expect.poll(async () => (await getRunViaApi(request, runB.id)).status, { timeout: 60_000 }).toBe('completed')

    // A second run on v3, with the same scores as run B: against it nothing improved.
    const runCName = uniqueRunName('candidate-v2-again')
    const runC = await createDatasetRunViaApi(request, runCName, datasetId, [exactMatchId, rowFiveId], v3)
    runIds.push(runC.id)
    await expect.poll(async () => (await getRunViaApi(request, runC.id)).status, { timeout: 60_000 }).toBe('completed')

    // Side-by-side compare page from RunsList.
    await runsPage.selectRunsForCompare([runAName, runBName])
    await expect(page.getByTestId('run-compare-legend')).toContainText(runAName)
    await expect(page.getByTestId('run-compare-legend')).toContainText(runBName)

    const avgBlock = page.getByTestId(`run-compare-average-${exactMatchName}`)
    await expect(avgBlock).toContainText('0.6')
    await expect(avgBlock).toContainText('0.8')
    await expect(avgBlock).toContainText('+0.2')

    for (let i = 1; i <= FIVE_ROW_DATASET.length; i++) {
      await expect(page.getByTestId(`run-compare-row-${i}`)).toBeVisible()
    }

    // Inline baseline comparison inside Run B's report.
    await runsPage.gotoRun(runB.id)
    await runsPage.pickSearchSelectOption('run-baseline-select', runAName)
    await expect(page.getByTestId(`run-entries-head-baseline-${exactMatchName}`)).toContainText('+0.2')
    await expect(page.getByTestId(`run-entries-improved-${exactMatchName}`)).toContainText('1')

    await page.getByTestId(`run-entries-improved-${exactMatchName}`).click()
    await expect(runsPage.entryRow(1)).toContainText('Color of the sky?')
    await expect(runsPage.entryRow(2)).toHaveCount(0)
    await expect(page.getByTestId('run-entry-baseline-score').first()).toContainText('+1')

    // The rows are narrowed to one evaluator's changes, which the toolbar says and can clear.
    const scope = page.getByTestId('run-entries-evaluator-scope')
    await expect(scope).toContainText(exactMatchName)
    await page.getByTestId('run-entries-evaluator-scope-clear-btn').click()
    await expect(scope).toHaveCount(0)
    await expect(page.getByTestId('run-entries-filter-better')).toHaveAttribute('data-state', 'active')
    // Without the scope, both evaluators' improved rows are listed.
    await expect(runsPage.entryRow(1)).toContainText('Color of the sky?')
    await expect(runsPage.entryRow(2)).toContainText('Two primary colors?')
    await expect.poll(() => new URL(page.url()).searchParams.has('evaluator')).toBe(false)

    // Picking another baseline drops the scope, since its counts were against the previous one.
    await page.getByTestId(`run-entries-improved-${exactMatchName}`).click()
    await expect(scope).toContainText(exactMatchName)
    await runsPage.pickSearchSelectOption('run-baseline-select', runCName)
    await expect(scope).toHaveCount(0)
    await expect.poll(() => new URL(page.url()).searchParams.has('evaluator')).toBe(false)
    await expect(page.getByTestId(`run-entries-improved-${exactMatchName}`)).toHaveCount(0)

    await page.getByTestId('run-baseline-clear-btn').click()
    await expect(page.getByTestId(`run-entries-head-baseline-${exactMatchName}`)).toHaveCount(0)
  })

  test('scale human evaluator renders only the numeric score control and submits a valid review', async ({
    page,
    request,
  }) => {
    const runsPage = new RunsPage(page)

    const datasetName = uniqueRunName('scale-review-ds')
    const { id: datasetId } = await createDatasetViaApi(request, datasetName, FIVE_ROW_DATASET.slice(0, 2), (id) => datasetIds.push(id))

    const scaleEvalName = uniqueRunName('human-scale')
    const scaleEvalId = await createHumanEvaluatorViaApi(request, scaleEvalName, 'scale')
    evaluatorIds.push(scaleEvalId)

    const run = await createDatasetRunViaApi(request, uniqueRunName('scale-review-run'), datasetId, [scaleEvalId])
    runIds.push(run.id)
    // The evaluator moves on to a yes/no version after the run pinned the scale one: the review
    // still takes the pinned version's score.
    await updateHumanEvaluatorViaApi(request, scaleEvalId, scaleEvalName, 'yes_no')

    await runsPage.gotoRun(run.id)
    await runsPage.waitForStatus('completed')

    await runsPage.openEntryRow(1)
    const scaleCard = page.getByTestId(`run-entry-result-${scaleEvalName}`)
    await expect(scaleCard).toContainText(/waiting/i)
    await expect(scaleCard.getByTestId('run-review-score-input')).toBeEnabled()
    await expect(scaleCard.getByTestId('run-review-save-btn')).toBeVisible()
    await expect(scaleCard.getByTestId('run-review-yes-btn')).toHaveCount(0)
    await expect(scaleCard.getByTestId('run-review-no-btn')).toHaveCount(0)

    // Default 1-5 scale passes at >= 4.
    await runsPage.submitHumanScoreReview(scaleEvalName, '4', 'Meets rubric')
    await expect(scaleCard).toContainText('4')
    await expect(scaleCard).toContainText(/pass/i)
    await expect(scaleCard).toContainText('Meets rubric')
    await expect(page.getByTestId('run-entry-verdict')).toContainText(/pass/i)

    await runsPage.closeEntryPanel()
    await expect(runsPage.evaluatorRow(scaleEvalName).getByTestId(`run-evaluator-mean-${scaleEvalName}`)).toContainText('4')
  })

  test('runs list hides Rerun failed on an all-passing run and disables Compare across different datasets', async ({
    page,
    request,
  }) => {
    const runsPage = new RunsPage(page)

    const dsAName = uniqueRunName('list-ds-a')
    const { id: dsAId } = await createDatasetViaApi(request, dsAName, FIVE_ROW_DATASET.slice(0, 2), (id) => datasetIds.push(id))

    const dsBName = uniqueRunName('list-ds-b')
    const { id: dsBId } = await createDatasetViaApi(request, dsBName, FIVE_ROW_DATASET.slice(0, 2), (id) => datasetIds.push(id))

    const nonEmptyName = uniqueRunName('list-non-empty')
    const nonEmptyId = await createProgrammaticEvaluatorViaApi(request, nonEmptyName, NON_EMPTY_CODE, 'yes_no')
    evaluatorIds.push(nonEmptyId)

    const runA1Name = uniqueRunName('all-passing-a1')
    const runA1 = await createDatasetRunViaApi(request, runA1Name, dsAId, [nonEmptyId])
    runIds.push(runA1.id)

    const runA2Name = uniqueRunName('all-passing-a2')
    const runA2 = await createDatasetRunViaApi(request, runA2Name, dsAId, [nonEmptyId])
    runIds.push(runA2.id)

    const runBName = uniqueRunName('other-dataset-b')
    const runB = await createDatasetRunViaApi(request, runBName, dsBId, [nonEmptyId])
    runIds.push(runB.id)

    for (const id of [runA1.id, runA2.id, runB.id]) {
      await expect.poll(async () => (await getRunViaApi(request, id)).status, { timeout: 60_000 }).toBe('completed')
    }

    await runsPage.goto()
    await page.getByTestId('runs-search-input').fill(runA1Name)
    await expect(page.getByTestId(`run-row-${runA1Name}`)).toBeVisible({ timeout: 10_000 })

    // Open row actions menu on an all-passing run: Export CSV is present, Rerun failed is hidden.
    await page.getByTestId(`run-actions-${runA1Name}`).click()
    await expect(page.getByTestId(`run-export-${runA1Name}`)).toBeVisible()
    await expect(page.getByTestId(`run-rerun-failed-${runA1Name}`)).toHaveCount(0)
    await page.keyboard.press('Escape')

    // Select two runs from different datasets: Compare stays disabled with a reason tooltip.
    await runsPage.selectRunsInList([runA1Name, runBName])
    await expect(page.getByTestId('runs-selected-count')).toContainText('2')
    await expect(page.getByTestId('runs-compare-btn')).toBeDisabled()
    const disabledWrapper = page.getByTestId('runs-compare-disabled-reason')
    await expect(disabledWrapper).toHaveAttribute('title', /same dataset/i)
    await disabledWrapper.hover()
    await expect(page.getByRole('tooltip')).toContainText(/same dataset/i)

    // Unselect runB and select runA2 (same dataset as runA1): Compare becomes enabled.
    await page.getByTestId(`run-select-${runBName}`).click()
    await page.getByTestId('runs-search-input').fill(runA2Name)
    await expect(page.getByTestId(`run-select-${runA2Name}`)).toBeVisible({ timeout: 10_000 })
    await page.getByTestId(`run-select-${runA2Name}`).click()
    await expect(page.getByTestId('runs-selected-count')).toContainText('2')
    await expect(page.getByTestId('runs-compare-btn')).toBeEnabled()
  })

  test('a run whose human evaluator was deleted can still be reviewed from its own copy of the evaluator', async ({ page, request }) => {
    const runsPage = new RunsPage(page)

    const datasetName = uniqueRunName('deleted-eval-ds')
    const { id: datasetId } = await createDatasetViaApi(request, datasetName, FIVE_ROW_DATASET.slice(0, 2), (id) => datasetIds.push(id))

    const humanEvalName = uniqueRunName('human-deleted')
    const humanEvalId = await createHumanEvaluatorViaApi(request, humanEvalName, 'yes_no')
    evaluatorIds.push(humanEvalId)

    const run = await createDatasetRunViaApi(request, uniqueRunName('deleted-eval-run'), datasetId, [humanEvalId])
    runIds.push(run.id)

    // The evaluator is gone before the run is opened: only the config the run copied is left.
    await deleteEvaluatorViaApi(request, humanEvalId)
    await runsPage.gotoRun(run.id)
    await runsPage.waitForStatus('completed')
    await runsPage.openEntryRow(1)

    const card = page.getByTestId(`run-entry-result-${humanEvalName}`)
    await expect(card.getByTestId('run-review-yes-btn')).toBeEnabled({ timeout: 15_000 })
    await expect(card.getByTestId('run-review-versions-retry-btn')).toHaveCount(0)
    const reviewResponse = page.waitForResponse((r) => r.request().method() === 'PUT' && r.url().includes(`/api/evals/runs/${run.id}/entries/`))
    await card.getByTestId('run-review-yes-btn').click()
    expect((await reviewResponse).status()).toBe(200)
    await expect
      .poll(
        async () => {
          const entry = (await getRunEntriesViaApi(request, run.id)).entries.find((e) => e.seq === 1)
          return entry?.results.find((r) => r.evaluator_id === humanEvalId)?.status
        },
        { timeout: 30_000 },
      )
      .toBe('completed')
  })

  test('a review names the attempt the sheet shows, and one the entry was rerun past is refused and reloaded', async ({
    page,
    request,
  }) => {
    test.setTimeout(120_000)
    const runsPage = new RunsPage(page)

    const datasetName = uniqueRunName('attempt-review-ds')
    const { id: datasetId } = await createDatasetViaApi(request, datasetName, FIVE_ROW_DATASET.slice(0, 2), (id) => datasetIds.push(id))

    const humanEvalName = uniqueRunName('human-attempt')
    const humanEvalId = await createHumanEvaluatorViaApi(request, humanEvalName, 'yes_no')
    evaluatorIds.push(humanEvalId)

    const run = await createDatasetRunViaApi(request, uniqueRunName('attempt-review-run'), datasetId, [humanEvalId])
    runIds.push(run.id)

    await runsPage.gotoRun(run.id)
    await runsPage.waitForStatus('completed')
    await runsPage.openEntryRow(1)
    const card = page.getByTestId(`run-entry-result-${humanEvalName}`)
    await expect(page.getByTestId('run-entry-attempt')).toContainText(/\b1\b/)
    await expect(card.getByTestId('run-review-yes-btn')).toBeEnabled()

    // The entry is rerun behind the open sheet, which still shows attempt 1.
    const first = (await getRunEntriesViaApi(request, run.id)).entries.find((e) => e.seq === 1)!
    const rerun = await request.post(`/api/evals/runs/${run.id}/rerun`, { data: { entry_ids: [first.id] } })
    expect(rerun.ok(), `rerun failed: ${rerun.status()} ${await rerun.text()}`).toBeTruthy()

    // The attempt moves when a worker claims the entry. Review only once it has, so the 409 comes
    // from the stale attempt and not from the click landing before the claim.
    await expect
      .poll(
        async () => {
          const claimed = (await getRunEntriesViaApi(request, run.id)).entries.find((e) => e.seq === 1)
          return { attempt: claimed?.attempt, result: claimed?.results.find((r) => r.evaluator_id === humanEvalId)?.status }
        },
        { timeout: 60_000 },
      )
      .toEqual({ attempt: 2, result: 'awaiting_review' })
    await expect(page.getByTestId('run-entry-attempt')).toContainText(/\b1\b/)

    const reviewRequest = page.waitForRequest((r) => r.method() === 'PUT' && r.url().includes(`/api/evals/runs/${run.id}/entries/`))
    const reviewResponse = page.waitForResponse((r) => r.request().method() === 'PUT' && r.url().includes(`/api/evals/runs/${run.id}/entries/`))
    await card.getByTestId('run-review-yes-btn').click()
    expect((await reviewRequest).postDataJSON()).toMatchObject({ score: true, attempt: 1 })
    expect((await reviewResponse).status()).toBe(409)

    // The user is told, and the sheet reads the entry again instead of scoring the new attempt.
    await expect(page.getByText(/rerun since it was loaded/i)).toBeVisible()
    await expect(page.getByTestId('run-entry-attempt')).toContainText(/\b2\b/, { timeout: 30_000 })
    // Once the rerun settles, attempt 2's human result is still waiting: the refused review scored nothing.
    await expect
      .poll(
        async () => {
          const after = (await getRunEntriesViaApi(request, run.id)).entries.find((e) => e.seq === 1)
          return { attempt: after?.attempt, result: after?.results.find((r) => r.evaluator_id === humanEvalId)?.status }
        },
        { timeout: 60_000 },
      )
      .toEqual({ attempt: 2, result: 'awaiting_review' })
  })

  test('review waits while the open entry cannot be refreshed', async ({ page, request }) => {
    const runsPage = new RunsPage(page)

    const datasetName = uniqueRunName('blocked-review-ds')
    const { id: datasetId } = await createDatasetViaApi(request, datasetName, FIVE_ROW_DATASET.slice(0, 2), (id) => datasetIds.push(id))

    const humanEvalName = uniqueRunName('human-blocked')
    const humanEvalId = await createHumanEvaluatorViaApi(request, humanEvalName, 'yes_no')
    evaluatorIds.push(humanEvalId)

    const run = await createDatasetRunViaApi(request, uniqueRunName('blocked-review-run'), datasetId, [humanEvalId])
    runIds.push(run.id)

    await runsPage.gotoRun(run.id)
    await runsPage.waitForStatus('completed')
    await runsPage.openEntryRow(1)
    const card = page.getByTestId(`run-entry-result-${humanEvalName}`)
    await expect(card.getByTestId('run-review-yes-btn')).toBeEnabled()

    // Synthetic failure: the entries refresh fails, and the review is refused as stale, which asks for that refresh.
    const entriesRoute = `**/api/evals/runs/${run.id}/entries?**`
    const reviewRoute = `**/api/evals/runs/${run.id}/entries/*/results/*`
    await page.route(entriesRoute, (route) => route.fulfill({ status: 500, json: { error: { message: 'unavailable' } } }))
    await page.route(reviewRoute, (route) => route.fulfill({ status: 409, json: { error: { message: 'stale' } } }))
    await card.getByTestId('run-review-yes-btn').click()

    await expect(page.getByTestId('run-entry-refresh-error')).toBeVisible({ timeout: 15_000 })
    await expect(card.getByTestId('run-review-blocked')).toBeVisible()
    await expect(card.getByTestId('run-review-yes-btn')).toBeDisabled()
    await expect(card.getByTestId('run-review-no-btn')).toBeDisabled()

    await page.unroute(entriesRoute)
    await page.unroute(reviewRoute)
    await page.getByTestId('run-entry-refresh-retry-btn').click()
    await expect(page.getByTestId('run-entry-refresh-error')).toHaveCount(0)
    await expect(card.getByTestId('run-review-blocked')).toHaveCount(0)
    await expect(card.getByTestId('run-review-yes-btn')).toBeEnabled()
  })
})
