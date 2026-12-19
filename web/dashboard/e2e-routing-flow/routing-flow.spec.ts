import { expect, test, type Page } from '@playwright/test'
import type { RoutingFlowRow } from '../src/api/routing'

const A = '11111111-1111-4111-8111-111111111111'
const B = '22222222-2222-4222-8222-222222222222'
const from = '2026-09-01T10:00:00.123456Z'
const to = '2026-09-01T11:00:00Z'
const requested = 'alias+recorded'
const query = new URLSearchParams({ from, to, locale: 'en', flow_model_requested: requested })
const href = (org: string) => `/#routing-map?org=${org}&${query}`

const terminal: RoutingFlowRow = {
  route: '/chat', agent_id: null, model_requested: requested, model_used: 'used-a', provider: null,
  attribution: 'client_terminal', terminal_rows: 7, attributed_rows: 7, unattributed_rows: 0,
}
const cached: RoutingFlowRow = { ...terminal, attribution: 'cache', terminal_rows: 3, attributed_rows: 0, unattributed_rows: 3 }
const unknown: RoutingFlowRow = {
  ...terminal, route: '/unlinked', model_used: null, attribution: 'terminal_unknown',
  terminal_rows: 1, attributed_rows: 0, unattributed_rows: 1,
}
const firstRows = [terminal, cached, ...Array.from({ length: 23 }, (_, i) => ({
  ...unknown, route: `/tail-${String(i).padStart(2, '0')}`,
}))]
const coverage = {
  terminal_rows: 34, attributed_rows: 7, unattributed_rows: 27, attribution_share: 7 / 34,
  client_calls_exact: false, provider_identity: 'not_recorded',
}
const empty = { ...coverage, terminal_rows: 0, attributed_rows: 0, unattributed_rows: 0, attribution_share: null }

function flowPage(offset: number) {
  return {
    org_id: A, from, to, model_requested: requested, limit: 25, offset, coverage,
    rows: offset === 0 ? firstRows : [unknown], next_offset: offset === 0 ? 25 : null,
  }
}

async function stubRoutingShell(page: Page) {
  await page.route('**/api/**', async route => {
    const url = new URL(route.request().url())
    const org_id = url.searchParams.get('org_id')
    const map = { org_id, models: [{
      model_name: 'used-a', display_name: 'Configured model', provider: 'registry-only-provider', tier: 'standard',
      enabled: true, failover_models: [], tier_pool: [],
    }], aliases: [], rules: [], warnings: [] }
    const responses: Record<string, object> = {
      '/api/me': { id: 'root', name: 'Root', is_root: true, organizations: [] },
      '/api/organizations': { data: [{ id: A, name: 'Fixture A' }, { id: B, name: 'Fixture B' }] },
      '/api/routing/map': map,
      '/api/routing/actual': {
        org_id, from, to, period: '1h', edges: [], coverage: { total_requests: 0, attributed_requests: 0, unattributed_requests: 0, share: 0 },
      },
      '/api/providers/health': { org_id, from, to, period: '1h', providers: [] },
      '/api/routing/snapshot': { org_id, captured_at: to, map, active_overrides: [] },
    }
    const json = responses[url.pathname]
    if (json) return route.fulfill({ json })
    return route.fulfill({ status: 404, json: { error: 'not found' } })
  })
}

test('renders one cursor page, keeps all three counts, and never uses the configured provider', async ({ page }) => {
  const seen: Record<string, string>[] = []
  await stubRoutingShell(page)
  await page.route('**/api/routing/flow?*', async route => {
    const params = new URL(route.request().url()).searchParams
    seen.push(Object.fromEntries(params))
    await route.fulfill({ json: flowPage(Number(params.get('offset'))) })
  })
  await page.goto(href(A))
  const flow = page.getByRole('region', { name: 'Traffic flow', exact: true })
  const table = flow.getByRole('table', { name: 'Traffic flow transitions' })
  const chart = flow.getByRole('img', { name: 'Recorded terminal flow diagram' })
  await expect(chart).toBeVisible()
  await expect(chart.locator('path')).toHaveCount(25)
  await expect(table.locator('tbody tr')).toHaveCount(25)
  await expect(table.locator('tbody tr').nth(0).getByRole('cell')).toHaveText([
    '/chat', 'unknown', 'alias+recorded', 'used-a', 'unknown', 'Reconciled client terminal', '7', '7', '0',
  ])
  await expect(table.locator('tbody tr').nth(1).getByRole('cell')).toHaveText([
    '/chat', 'unknown', 'alias+recorded', 'used-a', 'unknown', 'Cache hit', '3', '0', '3',
  ])
  await expect(page.getByTestId('routing-health')).toBeVisible()
  await expect(page.getByRole('cell', { name: 'registry-only-provider', exact: true }).first()).toBeVisible()
  await expect(flow).not.toContainText('registry-only-provider')
  await expect(flow).toContainText('Full window coverage: 34 terminal rows · 7 attributed rows · 27 unattributed rows.')
  await expect(flow).toContainText('This page only: 33 terminal rows · 7 attributed rows · 26 unattributed rows.')

  const next = flow.getByRole('button', { name: 'Next page' })
  await next.focus()
  await page.keyboard.press('Enter')
  await expect(next).toBeFocused()
  await expect(next).toBeDisabled()
  await expect(chart.locator('path')).toHaveCount(1)
  await expect(table.locator('tbody tr')).toHaveCount(1)
  await expect(table.getByRole('cell', { name: '/unlinked' })).toBeVisible()
  await expect(flow).toContainText('This page only: 1 terminal rows · 0 attributed rows · 1 unattributed rows.')
  const first = { org_id: A, from, to, limit: '25', offset: '0', model_requested: requested }
  expect(seen.filter(q => q.offset === '0')).not.toHaveLength(0)
  for (const q of seen.filter(q => q.offset === '0')) expect(q).toEqual(first)
  expect(seen.filter(q => q.offset !== '0')).toEqual([{ ...first, offset: '25' }])
})

test('switching organizations clears the page cursor and never shows prior rows on denial or empty retry', async ({ page }) => {
  const seen: string[] = []
  let deny = true
  let releaseDenial!: () => void
  const holdDenial = new Promise<void>(resolve => { releaseDenial = resolve })
  await stubRoutingShell(page)
  await page.route('**/api/routing/flow?*', async route => {
    const params = new URL(route.request().url()).searchParams
    const org = params.get('org_id')
    const offset = params.get('offset')
    seen.push(`${org}:${offset}`)
    if (org === A) return route.fulfill({ json: flowPage(Number(offset)) })
    if (deny) {
      await holdDenial
      return route.fulfill({ status: 404, json: { error: 'not found' } })
    }
    return route.fulfill({ json: { ...flowPage(0), org_id: B, rows: [], next_offset: null, coverage: empty } })
  })
  await page.goto(href(A))
  const flow = page.getByRole('region', { name: 'Traffic flow', exact: true })
  await flow.getByRole('button', { name: 'Next page' }).click()
  await expect(flow.getByRole('cell', { name: '/unlinked' })).toBeVisible()
  await page.getByRole('combobox', { name: 'Organization', exact: true }).selectOption(B)
  await expect.poll(() => seen.includes(`${B}:0`)).toBe(true)
  await expect(flow.getByRole('status').filter({ hasText: 'Loading' })).toBeVisible()
  await expect(flow.getByRole('table')).toHaveCount(0)
  releaseDenial()
  await expect(flow.getByRole('status').filter({ hasText: 'Failed to load' })).toBeVisible()
  await expect(flow.getByRole('table')).toHaveCount(0)
  await expect(flow.getByRole('img')).toHaveCount(0)
  deny = false
  await flow.getByRole('button', { name: 'Retry' }).click()
  await expect(flow).toContainText('No terminal rows were recorded for the selected window and filters.')
  await expect(flow).toContainText('Attribution share: not applicable.')
  await expect(flow.getByRole('img')).toHaveCount(0)
  expect([...new Set(seen)]).toEqual([`${A}:0`, `${A}:25`, `${B}:0`])
})
