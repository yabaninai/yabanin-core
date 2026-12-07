// Real mounted CostDashboard + AppShell scope-store regression. Synthetic API
// replies keep the test independent of a server while preserving actual UI
// controls, React subscriptions, fetch lifecycle, KPIs, and drill-link output.
import { expect, test, type Page, type Route } from '@playwright/test'

const A = '11111111-1111-4111-8111-111111111111'
const B = '22222222-2222-4222-8222-222222222222'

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
  async function costResponse(route: Route, path: string) {
    const isB = path === `/api/analytics/${B}/cost`
    if (isB && holdNextB) {
      holdNextB = false
      held.push(route)
      return
    }
    await route.fulfill({ json: isB ? report(82.17, 'fixture-b-old') : report(41.23, 'fixture-a') })
  }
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
      await costResponse(route, path)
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

test('same shell selection cancels a queued Cost org draft and stale blur', async ({ page }) => {
  await page.clock.install()
  await installFixtures(page)
  await page.goto(`/#cost?org=${B}`)
  await expect(page.getByLabel('Cost & Savings')).toContainText('$82.17')
  await page.getByLabel('Organization', { exact: true }).selectOption(A)
  await chooseShellOrg(page, 'Fixture B')
  await page.clock.fastForward(400)
  await expect(page.getByLabel('Cost & Savings')).toContainText('$82.17')
  await expect(page).toHaveURL(new RegExp(`org=${B}`))
  await page.getByLabel('Provider', { exact: true }).fill('fixture-provider')
  await page.getByLabel('Provider', { exact: true }).blur()
  await page.clock.fastForward(400)
  await expect(page).toHaveURL(new RegExp(`org=${B}`))
  await expect(page).toHaveURL(/provider=fixture-provider/)
})

test('period changes preserve an explicitly cleared org', async ({ page }) => {
  await installFixtures(page)
  await page.goto(`/#cost?org=${B}`)
  await expect(page.getByLabel('Cost & Savings')).toContainText('$82.17')
  await page.getByRole('button', { name: 'Reset scope' }).click()
  await expect(page).toHaveURL(/org=/)
  await page.getByRole('button', { name: 'Reporting window' }).click()
  await page.locator('#period-preset-option-30d').click()
  await expect(page).toHaveURL(/org=(?:&|$)/)
})

test('priced provider and days changes retain dimensional filter and page', async ({ page }) => {
  await installFixtures(page)
  const seen: string[] = []
  await page.route('**/api/admin/dimensions/components?*', async route => {
    const q = new URL(route.request().url()).searchParams
    const request = q.get('request_id') ?? ''
    const pageNumber = q.get('page') ?? '1'
    seen.push(`${request}:${pageNumber}`)
    await route.fulfill({ json: {
      org_id: B, tenant_id: B, ...(request ? { request_id: request } : {}), total: 51,
      components: [{ event_id: `event-${pageNumber}`, component_id: 'component', request_id: request || 'other',
        tenant_id: B, meter: 'energy', unit: 'Wh', quantity: '3', precision: 'exact' }],
    } })
  })
  await page.goto(`/#cost?org=${B}`)
  await expect(page.getByLabel('Cost & Savings')).toContainText('$82.17')
  await page.getByLabel('Request ID (optional)').fill('request-42')
  await page.getByRole('button', { name: 'Apply filter' }).click()
  await page.getByRole('button', { name: 'Next page' }).click()
  await expect.poll(() => seen.at(-1)).toBe('request-42:2')
  await page.getByLabel('Provider', { exact: true }).fill('fixture-provider')
  await page.getByLabel('Provider', { exact: true }).blur()
  await expect(page).toHaveURL(/provider=fixture-provider/)
  await page.getByText('Days', { exact: true }).locator('..').locator('select').selectOption('7')
  await expect(page.getByLabel('Request ID (optional)')).toHaveValue('request-42')
  await expect(page.getByRole('button', { name: 'Previous page' })).toBeEnabled()
  expect(seen.at(-1)).toBe('request-42:2')
})

test('bare Cost URL permits delayed single-org auto-selection', async ({ page }) => {
  await installFixtures(page)
  let release!: () => void
  const hold = new Promise<void>(resolve => { release = resolve })
  await page.route('**/api/organizations?*', async route => {
    await hold
    await route.fulfill({ json: { data: [{ id: B, name: 'Fixture B', currency: 'USD', timezone: 'UTC' }], total: 1, page: 1, page_size: 50 } })
  })
  await page.goto('/#cost')
  await expect(page.getByLabel('Provider', { exact: true })).toBeVisible()
  expect(new URL(page.url()).hash).not.toMatch(/[?&]org=/)
  release()
  await expect(page.getByLabel('Cost & Savings')).toContainText('$82.17')
  await expect(page).toHaveURL(new RegExp(`org=${B}`))
})
