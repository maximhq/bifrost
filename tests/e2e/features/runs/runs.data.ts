export interface DatasetRowInput {
  input: string
  output: string
  expected_output: string
}

export const uniqueRunName = (label: string): string =>
  `e2e ${label} ${Date.now()}-${Math.floor(Math.random() * 1e6)}`

/**
 * 5-row dataset engineered for non-trivial, hand-verifiable pass rates and scores:
 * - Exact match (programmatic yes_no): rows 1, 2, 4 pass -> 3/5 = 60%, mean = 0.6
 * - ROUGE-1 (statistical, pass >= 0.8):
 *     row 1: '4' vs '4'                     -> 1.0 (pass)
 *     row 2: 'Paris' vs 'Paris'             -> 1.0 (pass)
 *     row 3: 'green' vs 'blue'              -> 0.0 (fail)
 *     row 4: 'Jupiter' vs 'Jupiter'         -> 1.0 (pass)
 *     row 5: 'red yellow' vs 'red blue'     -> 0.5 (fail)
 *     pass rate = 3/5 = 60%, mean = (1 + 1 + 0 + 1 + 0.5) / 5 = 0.7
 */
export const FIVE_ROW_DATASET: DatasetRowInput[] = [
  { input: 'What is 2 + 2?', output: '4', expected_output: '4' },
  { input: 'Capital of France?', output: 'Paris', expected_output: 'Paris' },
  { input: 'Color of the sky?', output: 'green', expected_output: 'blue' },
  { input: 'Largest planet?', output: 'Jupiter', expected_output: 'Jupiter' },
  { input: 'Two primary colors?', output: 'red yellow', expected_output: 'red blue' },
]

export const EXACT_MATCH_ROW_PASSES = [true, true, false, true, false]
export const ROUGE1_ROW_SCORES = [1, 1, 0, 1, 0.5]
export const ROUGE1_ROW_PASSES = [true, true, false, true, false]

export const EXPECTED_PASS_COUNT = EXACT_MATCH_ROW_PASSES.filter(Boolean).length
export const EXPECTED_FAIL_COUNT = EXACT_MATCH_ROW_PASSES.length - EXPECTED_PASS_COUNT
export const EXPECTED_PASS_RATE = Math.round((EXPECTED_PASS_COUNT / FIVE_ROW_DATASET.length) * 100)
export const EXPECTED_EXACT_MATCH_MEAN = EXPECTED_PASS_COUNT / FIVE_ROW_DATASET.length
export const EXPECTED_ROUGE1_MEAN =
  ROUGE1_ROW_SCORES.reduce((sum, score) => sum + score, 0) / ROUGE1_ROW_SCORES.length

export const EXACT_MATCH_CODE = [
  'def validate(output, expected_output):',
  '    return output == expected_output',
  '',
].join('\n')

export const NON_EMPTY_CODE = [
  'def validate(output):',
  '    return len(output.strip()) > 0',
  '',
].join('\n')

/** The output dataset v3 of the compare test puts on row 5, and the evaluator that passes only that output. */
export const ROW_FIVE_OUTPUT = 'red green'
export const ROW_FIVE_MATCH_CODE = [
  'def validate(output):',
  `    return output == '${ROW_FIVE_OUTPUT}'`,
  '',
].join('\n')

/**
 * Bounded Starlark busy-loop evaluator (~600k iterations, well under the 10M step and 5s per-row
 * sandbox limits) used across many rows so a run stays active long enough to be stopped mid-run.
 */
export const SLOW_EXACT_MATCH_CODE = [
  'def validate(output, expected_output):',
  '    acc = 0',
  '    for i in range(600000):',
  '        acc = acc + (i & 1)',
  '    return output == expected_output',
  '',
].join('\n')

export function buildBulkDatasetRows(count: number): DatasetRowInput[] {
  const rows: DatasetRowInput[] = []
  for (let i = 1; i <= count; i++) {
    const match = i % 2 === 1
    rows.push({
      input: `Question ${i}`,
      output: match ? `answer-${i}` : `wrong-${i}`,
      expected_output: `answer-${i}`,
    })
  }
  return rows
}
