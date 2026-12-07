// Real mounted CostDashboard + AppShell scope-store regression. Synthetic API
// replies keep the test independent of a server while preserving actual UI
// controls, React subscriptions, fetch lifecycle, KPIs, and drill-link output.
import { expect, test, type Page, type Route } from '@playwright/test'

const A = 'org-cost-fixture-a'
const B = 'org-cost-fixture-b'

function report(total: number, model: string) {
  return {
    total_cost_usd: total,
    counterfactual_cost: total * 1.5,
    savings_usd: total / 2,
    savings_percent: 50,
    request_count: 2,
    avg_cost_per_request: total / 2,
    by_model: [{ model_name: model, total_cost: total, request_count: 2 }],
    by_day: [],
    pricing: { coverage_status: 'complete', unpriced_share: 0, unpriced_models: [] },
  }
}

async function installFixtures(page: Page) {
  const held: Route[] = []
  let holdNextB = false
  await page.route('**/api/**', async route => {
    const url = new URL(route.request().url())
    const path = url.pathname
    if (path === '/api/me') {
      await route.fulfill({ json: { id: 'root-fixture', name: 'Root', is_root: true, organizations: [] } })
    } else if (path === '/api/organizations') {
      await route.fulfill({ json: { data: [
        { id: A, name: 'Fixture A', currency: 'USD', timezone: 'UTC' },
        { id: B, name: 'Fixture B', currency: 'USD', timezone: 'UTC' },
      ], total: 2, page: 1, page_size: 50 } })
    } else if (path === `/api/analytics/${A}/cost` || path === `/api/analytics/${B}/cost`) {
      if (path === `/api/analytics/${B}/cost` && holdNextB) {
        holdNextB = false
        held.push(route)
        return
      }
      const isB = path === `/api/analytics/${B}/cost`
      await route.fulfill({ json: isB ? report(82.17, 'fixture-b-old') : report(41.23, 'fixture-a') })
    } else if (/^\/api\/organizations\/[^/]+$/.test(path)) {
      const id = path.split('/').at(-1)
      await route.fulfill({ json: { id, name: id === A ? 'Fixture A' : 'Fixture B', currency: 'USD', timezone: 'UTC' } })
    } else if (path.includes('/dimensional')) {
      await route.fulfill({ json: { data: [], total: 0 } })
    } else {
      await route.fulfill({ status: 200, json: {} })
    }
  })
  return {
    armB: () => { holdNextB = true },
    held,
  }
}

async function chooseShellOrg(page: Page, name: string) {
  await page.getByRole('button', { name: 'Org switcher' }).click()
  await page.getByRole('option', { name, exact: true }).click()
}

test('clear and reselect while an old B report is held never exposes prior KPIs or drill links', async ({ page }) => {
  const fixture = await installFixtures(page)
  await page.goto(`/#cost?org=${A}`)
  await expect(page.getByLabel('Cost & Savings')).toContainText('$41.23')
  await chooseShellOrg(page, 'Fixture B')
  await expect(page.getByLabel('Cost & Savings')).toContainText('$82.17')
  await expect(page.getByRole('link', { name: 'fixture-b-old' })).toHaveAttribute('href', new RegExp(`org=${B}`))

  fixture.armB()
  await page.getByRole('button', { name: 'Reset scope' }).click()
  await expect(page.getByLabel('Cost & Savings')).toHaveCount(0)
  await expect(page.getByRole('link', { name: 'fixture-b-old' })).toHaveCount(0)

  await chooseShellOrg(page, 'Fixture B')
  await expect.poll(() => fixture.held.length, { timeout: 5_000 }).toBe(1)
  // Keep the reactivated B read held while proving no old B report is visible.
  await expect(page.getByLabel('Cost & Savings')).toHaveCount(0)
  await expect(page.getByRole('link', { name: 'fixture-b-old' })).toHaveCount(0)
  // Release the synthetic B response only after the blank/loading state was
  // observed through the mounted page.
  await fixture.held[0]!.fulfill({ json: report(999.99, 'fixture-b-current') })
  await expect(page.getByLabel('Cost & Savings')).toContainText('$999.99')
  await expect(page.getByRole('link', { name: 'fixture-b-current' })).toHaveAttribute('href', new RegExp(`org=${B}`))
})
