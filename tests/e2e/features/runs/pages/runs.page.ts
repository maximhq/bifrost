import type { Locator, Page } from '@playwright/test'
import { expect } from '../../../core/fixtures/base.fixture'
import { BasePage } from '../../../core/pages/base.page'
import { waitForNetworkIdle } from '../../../core/utils/test-helpers'

export class RunsPage extends BasePage {
  constructor(page: Page) {
    super(page)
  }

  async goto(): Promise<void> {
    await this.page.goto('/workspace/evals/runs')
    await waitForNetworkIdle(this.page)
  }

  async gotoRun(id: string): Promise<void> {
    await this.page.goto(`/workspace/evals/runs?id=${id}`)
    await expect(this.page.getByTestId('run-report-page')).toBeVisible()
  }

  runId(): string {
    return new URL(this.page.url()).searchParams.get('id') ?? ''
  }

  async openNewRun(): Promise<void> {
    await this.goto()
    const emptyCreate = this.page.getByTestId('runs-empty-create-btn')
    const toolbarCreate = this.page.getByTestId('runs-create-btn')
    await expect(emptyCreate.or(toolbarCreate)).toBeVisible()
    if (await emptyCreate.isVisible()) {
      await emptyCreate.click()
    } else {
      await toolbarCreate.click()
    }
    await expect(this.page.getByTestId('run-form-sheet')).toBeVisible()
  }

  /**
   * Picks an option from a single-select EntitySelector / SearchSelect trigger.
   * Workaround: SearchSelect options (ui/components/ui/searchSelect.tsx:247) and its search input
   * (ui/components/ui/searchSelect.tsx:213) have no data-testid, and the popover does not move focus
   * into its search input, so we fill that input directly and click the matching role=option item.
   */
  async pickSearchSelectOption(triggerTestId: string, optionName: string): Promise<void> {
    await this.page.getByTestId(triggerTestId).click()
    const option = this.page.getByRole('option', { name: optionName, exact: true })
    if (!(await option.isVisible().catch(() => false))) {
      await this.page.locator('[data-slot="search-select-input"] input').last().fill(optionName)
    }
    await expect(option).toBeVisible({ timeout: 10_000 })
    await option.click()
  }

  /**
   * Picks one or more evaluators from a multi-select EvaluatorSelector trigger.
   * Workaround: EntitySelector multi-mode ComboboxItem rows (ui/components/entitySelectors/entitySelector.tsx:554)
   * and ComboboxList search input (ui/components/ui/combobox.tsx:276) have no data-testid.
   */
  async pickEvaluators(triggerTestId: string, evaluatorNames: string[]): Promise<void> {
    await this.page.getByTestId(triggerTestId).click()
    // The selector loads a page at a time, so each name is searched for rather than looked for on the first page.
    const search = this.page.locator('[cmdk-input]').last()
    for (const name of evaluatorNames) {
      await search.fill(name)
      const option = this.page.getByRole('option').filter({ hasText: name }).first()
      await expect(option).toBeVisible({ timeout: 10_000 })
      await option.click()
    }
    await this.page.keyboard.press('Escape')
  }

  /**
   * Starts a dataset run from the new run sheet and returns its ID. `track` receives the ID as soon as
   * the server created the run, so a report that then fails to open still leaves the run to cleanup.
   */
  async startDatasetRunFromUi(params: {
    runName: string
    datasetName: string
    evaluatorNames: string[]
    track: (id: string) => void
  }): Promise<string> {
    await this.openNewRun()
    await this.page.getByTestId('run-form-name-input').fill(params.runName)
    await this.page.getByTestId('run-form-target-dataset').check()
    await this.pickSearchSelectOption('run-form-dataset-select', params.datasetName)
    await this.pickEvaluators('run-form-evaluators-select', params.evaluatorNames)
    await expect(this.page.getByTestId('run-form-submit-btn')).toBeEnabled({ timeout: 15_000 })
    const createdResponse = this.page.waitForResponse(
      (response) => response.request().method() === 'POST' && new URL(response.url()).pathname === '/api/evals/runs',
    )
    await this.page.getByTestId('run-form-submit-btn').click()
    const created = await createdResponse
    expect(created.ok(), `createRun failed: ${created.status()}`).toBeTruthy()
    const id = (await created.json()).run.id as string
    params.track(id)
    await expect(this.page.getByTestId('run-report-page')).toBeVisible()
    expect(this.runId()).toBe(id)
    return id
  }

  async waitForStatus(status: string, timeout = 60_000): Promise<void> {
    await expect(this.page.getByTestId('run-status-tag')).toContainText(new RegExp(status, 'i'), { timeout })
  }

  entryRow(oneBasedIndex: number): Locator {
    return this.page.getByTestId(`run-entry-row-${oneBasedIndex}`)
  }

  evaluatorRow(name: string): Locator {
    return this.page.getByTestId(`run-evaluator-row-${name}`)
  }

  async openEntryRow(oneBasedIndex: number): Promise<void> {
    await this.entryRow(oneBasedIndex).click()
    await expect(this.page.getByTestId('run-entry-panel')).toBeVisible()
  }

  async closeEntryPanel(): Promise<void> {
    await this.page.getByTestId('run-entry-close-btn').click()
    await expect(this.page.getByTestId('run-entry-panel')).toBeHidden()
  }

  async addEvaluatorsOnReport(evaluatorNames: string[]): Promise<void> {
    await this.page.getByTestId('run-add-evaluators-btn').click()
    await expect(this.page.getByTestId('run-add-evaluators-dialog')).toBeVisible()
    await this.pickEvaluators('run-add-evaluators-select', evaluatorNames)
    await expect(this.page.getByTestId('run-add-evaluators-submit-btn')).toBeEnabled()
    await this.page.getByTestId('run-add-evaluators-submit-btn').click()
    await expect(this.page.getByTestId('run-add-evaluators-dialog')).toBeHidden()
  }

  async submitHumanYesNoReview(evaluatorName: string, approve: boolean, note?: string): Promise<void> {
    const card = this.page.getByTestId(`run-entry-result-${evaluatorName}`)
    await expect(card).toBeVisible()
    if (note !== undefined) {
      await card.getByTestId('run-review-note-input').fill(note)
    }
    const btn = card.getByTestId(approve ? 'run-review-yes-btn' : 'run-review-no-btn')
    await expect(btn).toBeEnabled()
    await btn.click()
  }

  async submitHumanScoreReview(evaluatorName: string, score: string, note?: string): Promise<void> {
    const card = this.page.getByTestId(`run-entry-result-${evaluatorName}`)
    await expect(card).toBeVisible()
    if (note !== undefined) {
      await card.getByTestId('run-review-note-input').fill(note)
    }
    const input = card.getByTestId('run-review-score-input')
    await expect(input).toBeEnabled()
    await input.fill(score)
    const saveBtn = card.getByTestId('run-review-save-btn')
    await expect(saveBtn).toBeEnabled()
    await saveBtn.click()
  }

  async selectRunsInList(runNames: string[]): Promise<void> {
    await this.goto()
    for (const name of runNames) {
      await this.page.getByTestId('runs-search-input').fill(name)
      const checkbox = this.page.getByTestId(`run-select-${name}`)
      await expect(checkbox).toBeVisible({ timeout: 10_000 })
      await checkbox.click()
    }
  }

  async selectRunsForCompare(runNames: string[]): Promise<void> {
    await this.selectRunsInList(runNames)
    await expect(this.page.getByTestId('runs-selected-count')).toContainText(String(runNames.length))
    await expect(this.page.getByTestId('runs-compare-btn')).toBeEnabled()
    await this.page.getByTestId('runs-compare-btn').click()
    await expect(this.page.getByTestId('run-compare-page')).toBeVisible()
  }
}
