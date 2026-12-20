// The real mounted Analytics Explorer and its latency-distribution section:
// scope store, read lifecycle, percentile strip, chart and table twin are the
// product's own code; only the API boundary is answered with fixtures.
import { expect, test, type Page } from '@playwright/test'

const ORG = '11111111-1111-4111-8111-111111111111'
const from = '2026-09-01T00:00:00Z'
const to = '2026-09-08T00:00:00Z'
const FILTER = 'model = model-a'

// The server's "spread" case (pkg/adminstore/latency_distribution_test.go):
// one request without a duration, 5 in [25,50), 3 in [250,500), 1 in
// [5000,10000); p50 47.5, p95 7750 and p99 9550 are that test's expectations.
const DISTRIBUTION = {
  query: { org_id: ORG, from, to, filter: FILTER },
  buckets: [
    { lower_ms: 0, upper_ms: 25, count: 0 },
    { lower_ms: 25, upper_ms: 50, count: 5 },
    { lower_ms: 50, upper_ms: 100, count: 0 },
    { lower_ms: 100, upper_ms: 250, count: 0 },
    { lower_ms: 250, upper_ms: 500, count: 3 },
    { lower_ms: 500, upper_ms: 1000, count: 0 },
    { lower_ms: 1000, upper_ms: 2500, count: 0 },
    { lower_ms: 2500, upper_ms: 5000, count: 0 },
    { lower_ms: 5000, upper_ms: 10000, count: 1 },
    { lower_ms: 10000, upper_ms: 30000, count: 0 },
    { lower_ms: 30000, upper_ms: 60000, count: 0 },
    { lower_ms: 60000, upper_ms: null, count: 0 },
  ],
  total_requests: 10,
  p50_ms: 47.5,
  p95_ms: 7750,
  p99_ms: 9550,
  percentile_method: 'linear_within_bucket',
  coverage: {
    known_duration_requests: 9, unknown_duration_requests: 1,
    sampled: false, population: 'retained_matching_rows', late_rows: null,
  },
}

function href(window: { from: string; to: string }): string {
  const query = new URLSearchParams({ org: ORG, from: window.from, to: window.to, m: 'requests', gran: 'day', chart: 'line', f: FILTER, locale: 'en' })
  return `/#analytics?${query}`
}

async function stubShell(page: Page) {
  await page.route('**/api/**', async route => {
    const url = new URL(route.request().url())
    const analytics = {
      query: { metrics: ['requests'], group_by: [], granularity: 'day', from, to, tz: '', top: 20, filter: '' },
      source: 'raw',
      columns: [{ name: 'time', type: 'time' }, { name: 'requests', type: 'number' }],
      rows: [['2026-09-02T00:00:00Z', 10]],
      totals: { requests: 10 },
      coverage: { unpriced_requests: 0, unpriced_share: null, legacy_rows: 0 },
      truncated: false,
      generated_at: to,
    }
    const json: Record<string, unknown> = {
      '/api/me': { id: 'root', name: 'Root', is_root: true, organizations: [] },
      '/api/organizations': { data: [{ id: ORG, name: 'Fixture A', currency: 'USD', timezone: 'UTC' }], pagination: { page: 1, page_size: 50, total: 1, total_pages: 1 } },
      [`/api/organizations/${ORG}`]: { id: ORG, name: 'Fixture A', currency: 'USD', timezone: 'UTC' },
      '/api/analytics/query': analytics,
      '/api/analytics/label-keys': [],
      '/api/analytics/views': [],
      '/api/analytics/savings': { top_models_by_cost: [] },
    }
    if (url.pathname in json) return route.fulfill({ json: json[url.pathname] })
    return route.fulfill({ status: 404, json: { error: 'not found' } })
  })
}

test('reads the applied scope, discloses bucket-derived percentiles and keeps the table twin equal to the chart', async ({ page }) => {
  await stubShell(page)
  const reads: URLSearchParams[] = []
  await page.route('**/api/analytics/latency/distribution?*', async route => {
    reads.push(new URL(route.request().url()).searchParams)
    await route.fulfill({ json: DISTRIBUTION })
  })
  await page.goto(href({ from, to }))
  const section = page.getByRole('region', { name: 'Latency distribution' })
  const strip = section.getByRole('group', { name: 'Latency percentiles' })
  await expect(strip).toContainText('47.5')
  await expect(strip).toContainText('7,750')
  await expect(strip).toContainText('9,550')
  await expect(strip).toContainText('Inside the bucket 25–50 ms')
  await expect(strip).toContainText('Inside the bucket 5,000–10,000 ms')
  await expect(strip).toContainText('of 10 in the window')

  // One read per applied scope at least, and every one carries that scope.
  expect(reads.length).toBeGreaterThan(0)
  for (const params of reads) expect(Object.fromEntries(params)).toEqual({ org_id: ORG, from, to, filter: FILTER })
  await expect(section).toContainText('linear_within_bucket')
  await expect(section.getByRole('status')).toContainText('1 request has no measured duration')
  await expect(section).toContainText('Complete: every retained request in this scope is counted.')
  await expect(section.getByRole('img', { name: /Requests by latency bucket\. 12 rows\./ })).toBeVisible()

  // The bars are the table's counts: three non-empty buckets in the ratio 5 : 3 : 1.
  const heights = await section.locator('.recharts-bar-rectangle path').evaluateAll(paths =>
    paths.map(path => path.getBoundingClientRect().height).filter(height => height > 0.5))
  expect(heights).toHaveLength(3)
  const [one, three, five] = [...heights].sort((a, b) => a - b)
  expect(five! / one!).toBeCloseTo(5, 0)
  expect(three! / one!).toBeCloseTo(3, 0)

  // The table twin opens from the keyboard and shows the same numbers.
  const summary = section.getByText('Data table (chart equivalent)')
  await summary.focus()
  await page.keyboard.press('Enter')
  const rows = section.getByRole('table').locator('tbody tr')
  await expect(rows).toHaveCount(12)
  await expect(rows.nth(0).getByRole('cell')).toHaveText(['0', '25', '0', '0%'])
  await expect(rows.nth(1).getByRole('cell')).toHaveText(['25', '50', '5', '55.6%'])
  await expect(rows.nth(4).getByRole('cell')).toHaveText(['250', '500', '3', '33.3%'])
  await expect(rows.nth(8).getByRole('cell')).toHaveText(['5,000', '10,000', '1', '11.1%'])
  await expect(rows.nth(11).getByRole('cell')).toHaveText(['60,000', 'No upper bound', '0', '0%'])
})

test('a window past the 93-day limit is said in words and never read', async ({ page }) => {
  await stubShell(page)
  const reads: string[] = []
  await page.route('**/api/analytics/latency/distribution?*', route => {
    reads.push(route.request().url())
    return route.fulfill({ json: DISTRIBUTION })
  })
  await page.goto(href({ from: '2026-01-01T00:00:00Z', to }))
  const section = page.getByRole('region', { name: 'Latency distribution' })
  const notice = section.getByRole('status')
  await expect(notice).toContainText('Unavailable for this window')
  await expect(notice).toContainText('The latency distribution covers at most 93 days.')
  await expect(section.getByRole('table')).toHaveCount(0)
  await expect(section.getByRole('group')).toHaveCount(0)
  expect(reads).toHaveLength(0)
})
