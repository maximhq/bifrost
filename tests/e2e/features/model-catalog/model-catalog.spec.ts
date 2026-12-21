import type { APIRequestContext, Page } from "@playwright/test";
import { expect, test } from "../../core/fixtures/base.fixture";
import { waitForNetworkIdle } from "../../core/utils/test-helpers";

test.describe("Model Catalog - Price Precision", () => {
	test("displays sub-cent token prices accurately in table and attribute drawer", async ({ page }) => {
		const mockModel = {
			name: "gpt-4o-mini-precision-test",
			provider: "openai",
			context_length: 128000,
			max_input_tokens: 128000,
			max_output_tokens: 16384,
			// $0.075 / 1M (was previously rounded to $0.08)
			input_cost_per_token: 0.000000075,
			// $1.875 / 1M (was previously rounded to $1.88)
			output_cost_per_token: 0.000001875,
			// $0.035 / 1M (was previously rounded to $0.04)
			cache_creation_input_token_cost: 0.000000035,
			// $0.00875 / 1M (was previously rounded to $0.01)
			cache_read_input_token_cost: 0.00000000875,
			additional_attributes: {
				description: "Model for testing price precision display in E2E",
			},
		};

		// Intercept the model details API to supply the precision test model
		await page.route("**/api/models/details*", async (route) => {
			if (route.request().method() === "GET") {
				await route.fulfill({
					status: 200,
					contentType: "application/json",
					body: JSON.stringify({
						models: [mockModel],
						total: 1,
						pricing_overrides: {},
					}),
				});
			} else {
				await route.continue();
			}
		});

		// Navigate directly to the Models attribute tab
		await page.goto("/workspace/model-catalog?tab=attributes");

		// Locate the row in the catalog table
		const row = page.getByTestId("model-catalog-row-gpt-4o-mini-precision-test-openai");
		await expect(row).toBeVisible();

		// Verify per-1M sub-cent prices in the table retain accurate decimal precision
		await expect(row).toContainText("$0.075");
		await expect(row).toContainText("$1.875");
		await expect(row).toContainText("$0.035");
		await expect(row).toContainText("$0.00875");

		// Open the Attribute Drawer for this model
		await page.getByTestId("model-catalog-edit-gpt-4o-mini-precision-test-openai").click();

		// Verify the Attribute Drawer opens
		const sheet = page.getByTestId("model-catalog-attribute-sheet");
		await expect(sheet).toBeVisible();

		// Verify full price labels in the attribute drawer preserve sub-cent rates with / 1M tokens
		await expect(page.getByTestId("model-catalog-input-cost")).toHaveText("$0.075 / 1M tokens");
		await expect(page.getByTestId("model-catalog-output-cost")).toHaveText("$1.875 / 1M tokens");
		await expect(page.getByTestId("model-catalog-cache-write-cost")).toHaveText("$0.035 / 1M tokens");
		await expect(page.getByTestId("model-catalog-cache-read-cost")).toHaveText("$0.00875 / 1M tokens");
	});
});

// gpt-4o-mini is in the bundled pricing datasheet, so it is listed for openai without a live key.
const PROVIDER = 'openai'
const MODEL = 'gpt-4o-mini'
const ROW_KEY = 'gpt-4o-mini-openai'

type ModelDetailsResponse = { models: Array<{ name: string; provider: string; tags?: string[] }>; total: number }

async function modelTags(request: APIRequestContext): Promise<string[]> {
	const response = await request.get(`/api/models/details?provider=${PROVIDER}&query=${MODEL}&unfiltered=true&limit=50`)
	expect(response.ok()).toBeTruthy()
	const body = (await response.json()) as ModelDetailsResponse
	return body.models.find((m) => m.name === MODEL)?.tags ?? []
}

// MODEL is a shared bundled model, so the tests restore whatever tags it carried before they ran
// instead of clearing it.
async function setModelTags(request: APIRequestContext, tags: string[]): Promise<void> {
	const response = await request.put('/api/models/tags', { data: [{ provider: PROVIDER, model: MODEL, tags }] })
	expect(response.status()).toBe(204)
}

async function openModelSheet(page: Page): Promise<void> {
	await page.goto(`/workspace/model-catalog?tab=attributes&provider=${PROVIDER}&search=${MODEL}`)
	await waitForNetworkIdle(page)
	await page.getByTestId(`model-catalog-edit-${ROW_KEY}`).click()
	await expect(page.getByTestId('model-catalog-attribute-sheet')).toBeVisible()
}

test.describe('Model Catalog Tags', () => {
	test.describe.configure({ mode: 'serial' })

	test('should tag a model, filter the models list by tag and remove the tag', async ({ page, request }) => {
		const tag = `e2e-model-${Date.now()}`
		const originalTags = await modelTags(request)
		try {
			await openModelSheet(page)
			const tagsInput = page.getByTestId('model-catalog-tags-input')
			await tagsInput.fill(tag)
			await tagsInput.press('Enter')
			await page.getByTestId('model-catalog-attribute-submit').click()
			await expect(page.getByTestId('model-catalog-attribute-sheet')).toBeHidden()
			expect(await modelTags(request)).toEqual([...originalTags, tag].sort())

			// The row shows the tag, and the tags filter keeps only models carrying it. The cell shows
			// two tags and folds the rest into a "+N" button, so the new tag is either a visible badge
			// or listed in that button's accessible name.
			const tagsCell = page.getByTestId(`model-catalog-tags-${ROW_KEY}`)
			await expect(
				tagsCell.getByText(tag, { exact: true }).or(tagsCell.getByRole('button', { name: tag })),
			).toBeVisible()
			await page.goto(`/workspace/model-catalog?tab=attributes&tags=${tag}`)
			await waitForNetworkIdle(page)
			const rows = page.getByTestId('model-catalog-attributes-table').locator('tbody tr')
			await expect(rows).toHaveCount(1)
			await expect(page.getByTestId(`model-catalog-row-${ROW_KEY}`)).toBeVisible()

			// Removing the tag in the sheet leaves the model's original tags.
			await openModelSheet(page)
			await page.getByTestId('model-catalog-attribute-sheet').getByRole('button', { name: `Remove ${tag}` }).click()
			await page.getByTestId('model-catalog-attribute-submit').click()
			await expect(page.getByTestId('model-catalog-attribute-sheet')).toBeHidden()
			expect(await modelTags(request)).toEqual(originalTags)
		} finally {
			await setModelTags(request, originalTags)
		}
	})

	test('should reject an invalid model tag before saving', async ({ page, request }) => {
		const originalTags = await modelTags(request)
		await openModelSheet(page)
		const tagsInput = page.getByTestId('model-catalog-tags-input')
		await tagsInput.fill('bad tag')
		await tagsInput.press('Enter')
		await expect(page.getByTestId('model-catalog-tags-error')).toContainText('Invalid tag "bad tag"')
		await expect(page.getByTestId('model-catalog-attribute-submit')).toBeDisabled()
		expect(await modelTags(request)).toEqual(originalTags)
	})
})
