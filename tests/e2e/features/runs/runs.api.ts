import type { APIRequestContext } from '@playwright/test'
import { expect } from '../../core/fixtures/base.fixture'
import type { DatasetRowInput } from './runs.data'

export interface DatasetColumn {
  id: string
  name: string
  type: string
}

export interface DatasetRow {
  id: string
  cells: Record<string, string>
}

export interface RunScore {
  status: string
  number?: number
  bool?: boolean
  string?: string
}

export interface RunResultView {
  id: string
  run_id: string
  entry_id: string
  evaluator_id: string
  status: string
  score?: RunScore
  pass?: boolean
  reasoning?: string
  error?: string
}

export interface RunEntryView {
  id: string
  run_id: string
  dataset_row_id: string
  seq: number
  attempt: number
  status: string
  output: string
  passed?: boolean | null
  error?: string
  variables: Record<string, string>
  results: RunResultView[]
}

export interface RunEvaluatorSummary {
  evaluator_id: string
  name: string
  type: string
  version: number
  total: number
  scored: number
  passed: number
  pass_rate: number
  mean?: number
  median?: number
  min?: number
  max?: number
  pending: number
  run_pass?: boolean
}

export interface RunView {
  id: string
  name: string
  status: string
  dataset_id: string
  dataset_version: number
  target_type: string
  total: number
  passed: number
  counts: Record<string, number>
  evaluators: Array<{ id: string; name: string; type: string; version: number }>
  summary?: {
    evaluators: RunEvaluatorSummary[]
  }
}

/**
 * Creates a dataset and adds its rows. `track` receives the dataset ID as soon as it exists, before
 * the rows are added, so a failed insert still leaves the dataset to the caller's cleanup.
 */
export async function createDatasetViaApi(
  request: APIRequestContext,
  name: string,
  rows: DatasetRowInput[],
  track: (id: string) => void,
): Promise<{ id: string; columns: DatasetColumn[] }> {
  const created = await request.post('/api/evals/datasets', {
    data: {
      name,
      template: 'qa',
      columns: [{ name: 'output', type: 'output' }],
    },
  })
  expect(created.ok(), `createDataset failed: ${created.status()} ${await created.text()}`).toBeTruthy()
  const dataset = (await created.json()).dataset as { id: string; columns: DatasetColumn[] }
  track(dataset.id)

  const added = await request.post(`/api/evals/datasets/${dataset.id}/rows`, {
    data: { rows },
  })
  expect(added.ok(), `addRows failed: ${added.status()} ${await added.text()}`).toBeTruthy()

  return { id: dataset.id, columns: dataset.columns }
}

export async function listDatasetRowsViaApi(
  request: APIRequestContext,
  datasetId: string,
): Promise<{ rows: DatasetRow[]; total: number }> {
  const response = await request.get(`/api/evals/datasets/${datasetId}/rows?limit=200`)
  expect(response.ok(), `listDatasetRows failed: ${response.status()} ${await response.text()}`).toBeTruthy()
  return (await response.json()) as { rows: DatasetRow[]; total: number }
}

export async function updateDatasetRowOutputAndSaveVersionViaApi(
  request: APIRequestContext,
  datasetId: string,
  rowId: string,
  outputColumnId: string,
  newOutput: string,
): Promise<number> {
  const patched = await request.patch(`/api/evals/datasets/${datasetId}/rows/${rowId}`, {
    data: {
      cells: { [outputColumnId]: newOutput },
    },
  })
  expect(patched.ok(), `patchRow failed: ${patched.status()} ${await patched.text()}`).toBeTruthy()

  const saved = await request.post(`/api/evals/datasets/${datasetId}/versions`, {
    data: {},
  })
  expect(saved.ok(), `saveVersion failed: ${saved.status()} ${await saved.text()}`).toBeTruthy()
  const body = (await saved.json()) as { version?: { number?: number } }
  const number = body.version?.number
  expect(typeof number, `saveVersion returned no version number: ${JSON.stringify(body)}`).toBe('number')
  return number as number
}

export async function deleteDatasetViaApi(request: APIRequestContext, id: string): Promise<void> {
  const response = await request.delete(`/api/evals/datasets/${id}`)
  if (!response.ok() && response.status() !== 404) {
    throw new Error(`Delete dataset ${id} failed: ${response.status()} ${await response.text()}`)
  }
}

export async function createProgrammaticEvaluatorViaApi(
  request: APIRequestContext,
  name: string,
  code: string,
  responseType: 'yes_no' | 'number' = 'yes_no',
): Promise<string> {
  const created = await request.post('/api/evals/evaluators', {
    data: {
      name,
      type: 'programmatic',
      config: {
        code,
        response_type: responseType,
      },
    },
  })
  expect(created.ok(), `createProgrammaticEvaluator failed: ${created.status()} ${await created.text()}`).toBeTruthy()
  return (await created.json()).evaluator.id as string
}

export async function installStatisticalEvaluatorViaApi(
  request: APIRequestContext,
  builtinKey: string,
  name: string,
): Promise<string> {
  const installed = await request.post(`/api/evals/catalog/${builtinKey}/install`, {
    data: { name },
  })
  expect(installed.ok(), `installStatisticalEvaluator(${builtinKey}) failed: ${installed.status()} ${await installed.text()}`).toBeTruthy()
  return (await installed.json()).evaluator.id as string
}

export async function createHumanEvaluatorViaApi(
  request: APIRequestContext,
  name: string,
  evaluationType: 'yes_no' | 'scale' = 'yes_no',
): Promise<string> {
  const created = await request.post('/api/evals/evaluators', {
    data: {
      name,
      type: 'human',
      config: {
        evaluation_type: evaluationType,
        instructions: 'Review the output against the expected output.',
      },
    },
  })
  expect(created.ok(), `createHumanEvaluator failed: ${created.status()} ${await created.text()}`).toBeTruthy()
  return (await created.json()).evaluator.id as string
}

/**
 * Saves a human evaluator with another evaluation type. A changed config is stored as a new version,
 * so runs started before keep the version they pinned.
 */
export async function updateHumanEvaluatorViaApi(
  request: APIRequestContext,
  id: string,
  name: string,
  evaluationType: 'yes_no' | 'scale',
): Promise<void> {
  const updated = await request.put(`/api/evals/evaluators/${id}`, {
    data: {
      name,
      type: 'human',
      config: {
        evaluation_type: evaluationType,
        instructions: 'Review the output against the expected output.',
      },
    },
  })
  expect(updated.ok(), `updateHumanEvaluator failed: ${updated.status()} ${await updated.text()}`).toBeTruthy()
}

export async function deleteEvaluatorViaApi(request: APIRequestContext, id: string): Promise<void> {
  const response = await request.delete(`/api/evals/evaluators/${id}`)
  if (!response.ok() && response.status() !== 404) {
    throw new Error(`Delete evaluator ${id} failed: ${response.status()} ${await response.text()}`)
  }
}

export async function createDatasetRunViaApi(
  request: APIRequestContext,
  name: string,
  datasetId: string,
  evaluatorIds: string[],
  datasetVersion = 0,
): Promise<RunView> {
  const created = await request.post('/api/evals/runs', {
    data: {
      name,
      dataset_id: datasetId,
      dataset_version: datasetVersion,
      target: { type: 'dataset' },
      evaluators: evaluatorIds.map((id) => ({ id })),
    },
  })
  expect(created.ok(), `createDatasetRun failed: ${created.status()} ${await created.text()}`).toBeTruthy()
  return (await created.json()).run as RunView
}

export async function getRunViaApi(request: APIRequestContext, id: string): Promise<RunView> {
  const response = await request.get(`/api/evals/runs/${id}`)
  expect(response.ok(), `getRun failed: ${response.status()} ${await response.text()}`).toBeTruthy()
  return (await response.json()).run as RunView
}

export async function getRunEntriesViaApi(
  request: APIRequestContext,
  id: string,
): Promise<{ entries: RunEntryView[]; total: number }> {
  const response = await request.get(`/api/evals/runs/${id}/entries?limit=200`)
  expect(response.ok(), `getRunEntries failed: ${response.status()} ${await response.text()}`).toBeTruthy()
  return (await response.json()) as { entries: RunEntryView[]; total: number }
}

export async function deleteRunViaApi(request: APIRequestContext, id: string): Promise<void> {
  const response = await request.delete(`/api/evals/runs/${id}`)
  if (!response.ok() && response.status() !== 404) {
    throw new Error(`Delete run ${id} failed: ${response.status()} ${await response.text()}`)
  }
}

/**
 * Deletes a run, stopping it first when it is still queued or running: the API refuses to delete an
 * active run, which would otherwise leave the run and its dataset behind after a failed test.
 */
export async function stopAndDeleteRunViaApi(request: APIRequestContext, id: string): Promise<void> {
  try {
    await deleteRunViaApi(request, id)
    return
  } catch {
    // Still active: stop it, wait for it to settle, then delete it.
  }
  await request.post(`/api/evals/runs/${id}/stop`)
  await expect
    .poll(async () => (await getRunViaApi(request, id)).status, { timeout: 30_000 })
    .not.toMatch(/^(queued|running)$/)
  await deleteRunViaApi(request, id)
}
