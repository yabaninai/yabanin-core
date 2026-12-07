// Real mounted CostDashboard + AppShell scope-store regression. Synthetic API
// replies keep the test independent of a server while preserving actual UI
// controls, React subscriptions, fetch lifecycle, KPIs, and drill-link output.
import { expect, test, type Page, type Request, type Route } from '@playwright/test'

const A = '11111111-1111-4111-8111-111111111111'
const B = '22222222-2222-4222-8222-222222222222'

type ScopeObservation = {
  order: number
  kind: 'trusted-b-click' | 'fetch-start'
  path?: string
  org?: string | null
  optionId?: string
}

function isCostPath(path: string) {
  return path === '/api/analytics/cost' || /^\/api\/analytics\/[^/]*\/cost$/.test(path)
}

function costScope(path: string): string | null {
  return path.match(/^\/api\/analytics\/([^/]*)\/cost$/)?.[1] || null
}

async function routeBasicFixture(route: Route, path: string) {
  if (path === '/api/me') {
    await route.fulfill({ json: { id: 'root-fixture', name: 'Root', is_root: true, organizations: [] } })
  } else if (path === '/api/organizations') {
    await route.fulfill({ json: { data: [
      { id: A, name: 'Fixture A', currency: 'USD', timezone: 'UTC' },
      { id: B, name: 'Fixture B', currency: 'USD', timezone: 'UTC' },
    ], total: 2, page: 1, page_size: 50 } })
  } else if (/^\/api\/organizations\/[^/]+$/.test(path)) {
    const id = path.split('/').at(-1)
    await route.fulfill({ json: { id, name: id === A ? 'Fixture A' : 'Fixture B', currency: 'USD', timezone: 'UTC' } })
  } else {
    return false
  }
  return true
}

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

test('cost scope observation includes omitted and empty organization paths', () => {
  for (const path of ['/api/analytics/cost', '/api/analytics//cost']) {
    expect(isCostPath(path)).toBe(true)
    expect(costScope(path)).toBeNull()
  }
  expect(costScope(`/api/analytics/${B}/cost`)).toBe(B)
})

async function installFixtures(page: Page) {
  const bActivations: Route[][] = []
  const costPaths: string[] = []
  const dimensionOrgReads: string[] = []
  const costRequestScopes: Array<string | null> = []
  const dimensionalRequestScopes: Array<string | null> = []
  await page.addInitScript((bOrg) => {
    const trace: ScopeObservation[] = []
    let order = 0
    const record = (observation: Omit<ScopeObservation, 'order'>) => {
      trace.push({ ...observation, order: ++order })
    }
    ;(window as Window & { __costScopeTrace?: ScopeObservation[] }).__costScopeTrace = trace
    document.addEventListener('click', event => {
      if (!event.isTrusted || !(event.target instanceof Element)) return
      const option = event.target.closest('[role="option"]')
      if (option?.id === `org-switcher-option-${bOrg}`) {
        record({ kind: 'trusted-b-click', optionId: option.id })
      }
    }, true)
    const originalFetch = window.fetch
    window.fetch = function (input, init) {
      const rawURL = input instanceof Request ? input.url : String(input)
      const url = new URL(rawURL, location.href)
      if (url.pathname === '/api/analytics/cost' || /^\/api\/analytics\/[^/]*\/cost$/.test(url.pathname)) {
        const org = url.pathname.match(/^\/api\/analytics\/([^/]*)\/cost$/)?.[1] || null
        record({ kind: 'fetch-start', path: url.pathname, org })
      } else if (url.pathname === '/api/admin/dimensions/components') {
        record({ kind: 'fetch-start', path: url.pathname, org: url.searchParams.get('org_id') })
      }
      return originalFetch.call(this, input, init)
    }
  }, B)
  page.on('request', request => {
    const url = new URL(request.url())
    if (isCostPath(url.pathname)) {
      costRequestScopes.push(costScope(url.pathname))
    }
    if (url.pathname === '/api/admin/dimensions/components') {
      dimensionalRequestScopes.push(url.searchParams.get('org_id'))
    }
  })
  let failB = false
  let failedBReads = 0
  async function costResponse(route: Route, path: string) {
    const isB = path === `/api/analytics/${B}/cost`
    const activation = bActivations.at(-1)
    if (isB && activation) {
      activation.push(route)
      return
    }
    if (isB && failB) {
      failedBReads += 1
      await route.fulfill({ status: 503, json: { error: 'fixture B unavailable' } })
      return
    }
    await route.fulfill({ json: isB ? report(82.17, 'fixture-b-old') : report(41.23, 'fixture-a') })
  }
  async function routeAnalyticsFixture(route: Route, path: string, url: URL) {
    if (isCostPath(path)) {
      costPaths.push(path)
      await costResponse(route, path)
    } else if (path === '/api/admin/dimensions/components') {
      const org = url.searchParams.get('org_id')
      dimensionOrgReads.push(org ?? '')
      const request = url.searchParams.get('request_id')
      await route.fulfill({ json: { org_id: org, tenant_id: org, ...(request ? { request_id: request } : {}), components: [], total: 0 } })
    } else {
      return false
    }
    return true
  }
  await page.route('**/api/**', async route => {
    const url = new URL(route.request().url())
    const path = url.pathname
    if (await routeBasicFixture(route, path)) return
    if (await routeAnalyticsFixture(route, path, url)) return
    await route.fulfill({ status: 200, json: {} })
  })
  return {
    costPaths,
    dimensionOrgReads,
    costRequestScopes,
    dimensionalRequestScopes,
    scopeTrace: () => page.evaluate(() => (window as Window & { __costScopeTrace?: ScopeObservation[] }).__costScopeTrace ?? []),
    failBReads: () => { failB = true },
    failedBReads: () => failedBReads,
    holdBActivation: () => {
      const held: Route[] = []
      bActivations.push(held)
      return held
    },
  }
}

test('plain-query org deep link outranks remembered Cost org for analytics and dimensions', async ({ page }) => {
  const fixture = await installFixtures(page)
  let release!: () => void
  const hold = new Promise<void>(resolve => { release = resolve })
  let directoryRequested = false
  await page.route('**/api/organizations?*', async route => {
    directoryRequested = true
    await hold
    await route.fulfill({ json: { data: [{ id: B, name: 'Fixture B', currency: 'USD', timezone: 'UTC' }], total: 2, page: 1, page_size: 1 } })
  })
  await page.addInitScript(([key, value]) => localStorage.setItem(key, value), ['yabanin.orgScope.v1', B])
  await page.goto(`/?org=${A}&provider=fixture-provider#cost`)

  await expect(page.getByLabel('Cost & Savings')).toContainText('$41.23')
  await expect.poll(() => directoryRequested).toBe(true)
  release()
  await expect(page.getByRole('button', { name: 'Org switcher' })).toBeVisible()
  await page.getByRole('button', { name: 'Org switcher' }).click()
  const shellListbox = page.getByRole('listbox', { name: 'Org switcher' })
  const optionB = shellListbox.getByRole('option', { name: 'Fixture B', exact: true })
  await expect(optionB).toBeVisible()
  await expect(optionB).toHaveAttribute('aria-selected', 'false')
  expect(fixture.costPaths).toContain(`/api/analytics/${A}/cost`)
  expect(fixture.costPaths).not.toContain(`/api/analytics/${B}/cost`)
  expect(fixture.dimensionOrgReads).toContain(A)
  expect(fixture.dimensionOrgReads).not.toContain(B)
  expect(fixture.costRequestScopes).toContain(A)
  expect(fixture.costRequestScopes).not.toContain(B)
  expect(fixture.costRequestScopes).not.toContain('')
  expect(fixture.costRequestScopes).not.toContain(null)
  expect(fixture.dimensionalRequestScopes).toContain(A)
  expect(fixture.dimensionalRequestScopes).not.toContain(B)
  expect(fixture.dimensionalRequestScopes).not.toContain('')
  expect(fixture.dimensionalRequestScopes).not.toContain(null)
  await page.getByRole('button', { name: 'Org switcher' }).click()
  await expect(page.getByLabel('Cost & Savings')).toContainText('$41.23')
  await expect.poll(() => fixture.dimensionOrgReads.length).toBeGreaterThan(0)
  await chooseShellOrg(page, 'Fixture B')
  await expect(page.getByLabel('Cost & Savings')).toContainText('$82.17')
  await expect.poll(() => fixture.dimensionOrgReads.includes(B)).toBe(true)
  const trace = await fixture.scopeTrace()
  const bClick = trace.find(event => event.kind === 'trusted-b-click' && event.optionId === `org-switcher-option-${B}`)
  expect(bClick).toBeDefined()
  expect(trace.some(event => event.kind === 'fetch-start' && event.path === `/api/analytics/${B}/cost` && event.order > bClick!.order)).toBe(true)
  expect(trace.some(event => event.kind === 'fetch-start' && event.path === '/api/admin/dimensions/components' && event.org === B && event.order > bClick!.order)).toBe(true)
  expect(fixture.costPaths).toContain(`/api/analytics/${B}/cost`)
  expect(fixture.costRequestScopes).toContain(B)
  expect(fixture.costRequestScopes).not.toContain('')
  expect(fixture.costRequestScopes).not.toContain(null)
  expect(fixture.dimensionalRequestScopes).toContain(B)
  expect(fixture.dimensionalRequestScopes).not.toContain('')
  expect(fixture.dimensionalRequestScopes).not.toContain(null)
})

async function chooseShellOrg(page: Page, name: string) {
  await page.getByRole('button', { name: 'Org switcher' }).click()
  const option = page.getByRole('listbox', { name: 'Org switcher' }).getByRole('option', { name, exact: true })
  await expect(option).toBeVisible()
  await option.click()
}

test('reset and reselect B hides the previously displayed report until the new read completes', async ({ page }) => {
  const fixture = await installFixtures(page)
  await page.goto(`/#cost?org=${B}`)
  await expect(page.getByLabel('Cost & Savings')).toContainText('$82.17')
  await expect(page.getByRole('link', { name: 'fixture-b-old' })).toHaveAttribute('href', new RegExp(`org=${B}`))
  await page.getByRole('button', { name: 'Reset scope' }).click()
  await expect(page.getByLabel('Cost & Savings')).toHaveCount(0)
  const currentB = fixture.holdBActivation()
  await chooseShellOrg(page, 'Fixture B')
  await expect.poll(() => currentB.length).toBeGreaterThan(0)
  await expect(page.getByLabel('Cost & Savings')).toHaveCount(0)
  await expect(page.getByRole('link', { name: 'fixture-b-old' })).toHaveCount(0)
  await Promise.all(currentB.map(route => route.fulfill({ json: report(999.99, 'fixture-b-current') })))
  await expect(page.getByLabel('Cost & Savings')).toContainText('$999.99')
  await expect(page.getByRole('link', { name: 'fixture-b-current' })).toHaveAttribute('href', new RegExp(`org=${B}`))
})

test('shell clear cancels an explicit pending B retry before a new B read', async ({ page }) => {
  const fixture = await installFixtures(page)
  fixture.failBReads()
  const terminal = new Map<Request, 'finished' | 'failed'>()
  page.on('requestfinished', request => terminal.set(request, 'finished'))
  page.on('requestfailed', request => terminal.set(request, 'failed'))
  await page.goto(`/#cost?org=${A}`)
  await expect(page.getByLabel('Cost & Savings')).toContainText('$41.23')
  await chooseShellOrg(page, 'Fixture B')
  const retry = page.getByRole('button', { name: 'Retry', exact: true })
  await expect(retry).toBeVisible()
  expect(fixture.failedBReads()).toBeGreaterThan(0)
  const provider = await page.getByLabel('Provider', { exact: true }).elementHandle()
  expect(provider).not.toBeNull()
  const oldB = fixture.holdBActivation()
  await retry.click()
  await expect.poll(() => oldB.length, { timeout: 5_000 }).toBe(1)
  await expect(retry).toHaveCount(0)
  expect(await provider!.evaluate(element => element.isConnected)).toBe(true)
  const pendingBRequest = oldB[0].request()
  expect(new URL(pendingBRequest.url()).pathname).toBe(`/api/analytics/${B}/cost`)
  expect(terminal.has(pendingBRequest)).toBe(false)
  await expect(page.getByLabel('Cost & Savings')).toHaveCount(0)
  const costReadsBeforeClear = fixture.costPaths.length
  const dimensionReadsBeforeClear = fixture.dimensionOrgReads.length
  await chooseShellOrg(page, 'All organizations')
  await expect(page.getByLabel('Cost & Savings')).toHaveCount(0)
  await expect.poll(() => terminal.get(pendingBRequest)).toBe('failed')
  expect(pendingBRequest.failure()?.errorText).toMatch(/abort/i)
  expect(oldB).toHaveLength(1)
  expect(fixture.costPaths).toHaveLength(costReadsBeforeClear)
  expect(fixture.dimensionOrgReads).toHaveLength(dimensionReadsBeforeClear)
  expect(fixture.costRequestScopes).not.toContain('')
  expect(fixture.costRequestScopes).not.toContain(null)
  expect(fixture.dimensionalRequestScopes).not.toContain('')
  expect(fixture.dimensionalRequestScopes).not.toContain(null)

  const replacementB = fixture.holdBActivation()
  await chooseShellOrg(page, 'Fixture B')
  await expect.poll(() => replacementB.length, { timeout: 5_000 }).toBeGreaterThan(0)
  await expect(page.getByLabel('Cost & Savings')).toHaveCount(0)
  await expect(page.getByRole('link', { name: 'fixture-b-old' })).toHaveCount(0)

  await Promise.all(replacementB.map(route => route.fulfill({ json: report(999.99, 'fixture-b-current') })))
  await expect(page.getByLabel('Cost & Savings')).toContainText('$999.99')
  await expect(page.getByRole('link', { name: 'fixture-b-current' })).toHaveAttribute('href', new RegExp(`org=${B}`))
  expect(fixture.costRequestScopes).not.toContain('')
  expect(fixture.costRequestScopes).not.toContain(null)
  expect(fixture.dimensionalRequestScopes).not.toContain('')
  expect(fixture.dimensionalRequestScopes).not.toContain(null)
})

test('same shell selection cancels a queued Cost org draft; fresh provider blur commits', async ({ page }) => {
  await page.clock.pauseAt(new Date('2026-12-07T12:00:00Z'))
  await installFixtures(page)
  await page.goto(`/#cost?org=${B}`)
  await expect(page.getByLabel('Cost & Savings')).toContainText('$82.17')
  await page.getByLabel('Organization', { exact: true }).selectOption(A)
  await expect(page.getByLabel('Organization', { exact: true })).toHaveValue(A)
  await chooseShellOrg(page, 'Fixture B')
  await page.clock.fastForward(400)
  await expect(page.getByLabel('Cost & Savings')).toContainText('$82.17')
  await expect(page).toHaveURL(new RegExp(`org=${B}`))
  const provider = page.getByLabel('Provider', { exact: true })
  const originalProvider = await provider.elementHandle()
  expect(originalProvider).not.toBeNull()
  await provider.fill('fixture-provider')
  await originalProvider!.evaluate(element => {
    if (!element.isConnected) throw new Error('the original provider input was replaced before blur')
    ;(element as HTMLInputElement).blur()
  })
  await expect(page).toHaveURL(new RegExp(`org=${B}`))
  await expect(page).toHaveURL(/provider=fixture-provider/)
  await page.clock.fastForward(400)
  await expect(page).toHaveURL(/provider=fixture-provider/)
})

test('period changes preserve an explicitly cleared org', async ({ page }) => {
  const fixture = await installFixtures(page)
  await page.goto(`/#cost?org=${B}`)
  await expect(page.getByLabel('Cost & Savings')).toContainText('$82.17')
  await page.getByRole('button', { name: 'Reset scope' }).click()
  await expect(page).toHaveURL(/org=/)
  await page.getByRole('button', { name: 'Reporting window' }).click()
  const periodListbox = page.getByRole('listbox', { name: 'Reporting window' })
  await periodListbox.locator('#period-preset-option-30d').click()
  await expect(page.getByRole('button', { name: 'Reporting window' })).toContainText('30 days')
  await expect(page).toHaveURL(/(?:\?|&)period=30d(?:&|$)/)
  await expect(page).toHaveURL(/(?:\?|&)org=(?:&|$)/)
  await page.reload()
  await expect(page.getByRole('button', { name: 'Reporting window' })).toContainText(/30 days/i)
  await expect(page).toHaveURL(/(?:\?|&)period=30d(?:&|$)/)
  await expect(page).toHaveURL(/(?:\?|&)org=(?:&|$)/)
  expect(fixture.costRequestScopes).not.toContain('')
  expect(fixture.costRequestScopes).not.toContain(null)
  expect(fixture.dimensionalRequestScopes).not.toContain('')
  expect(fixture.dimensionalRequestScopes).not.toContain(null)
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
  const dimensional = page.getByRole('region', { name: 'Dimensional observations' })
  await dimensional.getByLabel('Request ID (optional)').fill('request-42')
  await dimensional.getByRole('button', { name: 'Apply request filter', exact: true }).click()
  await page.getByRole('button', { name: 'Next page' }).click()
  await expect.poll(() => seen.at(-1)).toBe('request-42:2')
  await page.getByLabel('Provider', { exact: true }).fill('fixture-provider')
  await page.getByLabel('Provider', { exact: true }).blur()
  await expect(page).toHaveURL(/provider=fixture-provider/)
  await page.getByText('Days', { exact: true }).locator('..').locator('select').selectOption('7')
  await expect(dimensional.getByLabel('Request ID (optional)')).toHaveValue('request-42')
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
