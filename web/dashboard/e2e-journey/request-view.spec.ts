import { readFileSync, statSync } from 'node:fs'
import { expect, test, type Page } from '@playwright/test'

// Uses the CV-02 stand's seeded rows and SQL read-back; no intercepted API responses.
interface FixtureRow { request_id: string; oracle: { model_used: string } }
interface Fixture {
  session_cookie: string
  orgs: { a: { id: string }; b: { id: string } }
  users: { both: { cookie: string } }
  rows: { served: FixtureRow; zero: FixtureRow; tenantb: FixtureRow }
}

const fixturePath = process.env.CV02_FIXTURE
if (!fixturePath) throw new Error('CV02_FIXTURE not set — run under the Go stand')
const fixture = JSON.parse(readFileSync(fixturePath, 'utf8')) as Fixture
const seedTime = statSync(fixturePath).mtimeMs

// No file-level launch options: only the registered config's Chromium launch starts on the stand host.
test.beforeEach(async ({ context, baseURL }) => {
  if (!baseURL) throw new Error('CV02_BASE_URL not set — run under the Go stand')
  await context.addCookies([{ name: fixture.session_cookie, value: fixture.users.both.cookie, url: baseURL,
    httpOnly: true, sameSite: 'Lax' }])
})

function scope(org: string, row: FixtureRow, seededAt: number, minutes: number) {
  const minute = Math.floor(seededAt / 60_000) * 60_000
  return {
    org, from: new Date(minute - minutes * 60_000).toISOString(), to: new Date(minute + 60_000).toISOString(),
    query: `request = "${row.request_id}"`,
  }
}

function hashParams(page: Page): URLSearchParams {
  return new URLSearchParams(new URL(page.url()).hash.split('?')[1])
}

async function expectTable(page: Page, applied: ReturnType<typeof scope>, row: FixtureRow) {
  await expect(page.getByRole('combobox', { name: 'Organization ID' })).toHaveValue(applied.org)
  await expect(page.getByLabel('From (UTC)')).toHaveValue(applied.from.slice(0, 16))
  await expect(page.getByLabel('To (UTC)')).toHaveValue(applied.to.slice(0, 16))
  await expect(page.getByLabel('Query (YQL)')).toHaveValue(applied.query)
  const table = page.getByRole('table', { name: 'Requests for the applied filters' })
  await expect(table.getByRole('cell', { name: row.oracle.model_used, exact: true })).toHaveCount(1)
  await expect(table.locator('tbody tr')).toHaveCount(1)
}

async function expectDetail(page: Page, row: FixtureRow) {
  const drawer = page.getByRole('dialog', { name: 'Request details' })
  await expect(drawer.getByTestId('journey-upstream')).toContainText(row.oracle.model_used)
  await expect(drawer.getByText(row.request_id, { exact: true })).toBeVisible()
}

async function verifyListRead(page: Page, applied: ReturnType<typeof scope>, row: FixtureRow) {
  const path = `/api/organizations/${applied.org}/requests`
  const response = await page.waitForResponse(res => new URL(res.url()).pathname === path)
  expect(response.status()).toBe(200)
  const query = new URL(response.url()).searchParams
  for (const key of ['from', 'to', 'query'] as const) expect(query.get(key)).toBe(applied[key])
  const { data } = await response.json()
  expect(data.map((entry: { request_id: string; model_used: string }) => [entry.request_id, entry.model_used])).toEqual(
    [[row.request_id, row.oracle.model_used]])
  expect(data[0].row_key).toMatch(/^[1-9]\d*$/)
  return data[0].row_key as string
}

// Actions > Inspect is the single history entry between the list and an open row.
async function openRowFromList(page: Page, row: FixtureRow) {
  await page.getByRole('button', { name: `Actions: ${row.request_id}`, exact: true }).press('Enter')
  await page.getByRole('menuitem', { name: 'Inspect', exact: true }).press('Enter')
  await expectDetail(page, row)
}

function expectUrlScope(page: Page, applied: ReturnType<typeof scope>) {
  const params = hashParams(page)
  for (const key of ['org', 'from', 'to', 'query'] as const) expect(params.get(key), key).toBe(applied[key])
}

function expectOpenRowUrl(page: Page, applied: ReturnType<typeof scope>, row: FixtureRow, rowKey: string) {
  expectUrlScope(page, applied)
  const params = hashParams(page)
  expect(params.get('view')).toBe('inspector')
  expect(params.get('inspect')).toBe(`request:${row.request_id}`)
  expect(params.getAll('row_key')).toEqual([rowKey])
}

test('AC-REQUEST-VIEW restores filter, window and physical row through detail, reload and history', async ({ page }) => {
  const { served, tenantb, zero } = fixture.rows
  const a = scope(fixture.orgs.a.id, served, seedTime, 10)
  const [rowKey] = await Promise.all([
    verifyListRead(page, a, served),
    page.goto(`/#requests-explorer?${new URLSearchParams({ ...a, view: 'table' })}`),
  ])
  await expectTable(page, a, served)
  const drawer = page.getByRole('dialog', { name: 'Request details' })

  const actions = page.getByRole('button', { name: `Actions: ${served.request_id}`, exact: true })
  await actions.press('Enter')
  await page.getByRole('menuitem', { name: 'Inspect', exact: true }).press('Enter')
  await expectDetail(page, served)
  expect(hashParams(page).get('row_key')).toBe(rowKey)
  const deepLink = page.url()

  await page.keyboard.press('Escape')
  await expect(drawer).toHaveCount(0)
  // A view switch keeps the list, so the opener survives and takes the focus back.
  await expect(actions).toBeFocused()
  expect(hashParams(page).get('selected')).toBe(`request:${served.request_id}`)
  await expectTable(page, a, served)
  await page.getByRole('combobox', { name: 'Request view' }).selectOption('inspector')
  await expectDetail(page, served)
  expect(page.url()).toBe(deepLink)

  await page.reload()
  await expectDetail(page, served)
  const log = drawer.getByRole('navigation').getByRole('link', {
    name: 'Open the decision log for this request', exact: true,
  })
  await log.click()
  await expect(page.getByRole('heading', { name: 'Policy decisions', exact: true })).toBeVisible()
  await page.goBack()
  await expectDetail(page, served)
  expect(page.url()).toBe(deepLink)

  const b = scope(fixture.orgs.b.id, tenantb, seedTime, 7)
  const unknown = `#requests-explorer?${new URLSearchParams({ ...b, view: 'unknown', inspect: `request:${served.request_id}` })}`
  await page.evaluate(hash => { location.hash = hash }, unknown)
  await expectTable(page, b, tenantb)
  await expect(drawer).toHaveCount(0)
  expect(new URL(page.url()).hash).toBe(unknown)
  await page.goBack()
  await expectDetail(page, served)
  await page.goForward()
  await expectTable(page, b, tenantb)
  await expect(drawer).toHaveCount(0)

  // A carried selection keeps this drawer mounted while the new results resolve.
  await page.goBack()
  await expectDetail(page, served)
  await drawer.evaluate(node => { node.setAttribute('data-mounted', 'kept') })
  const carried = hashParams(page)
  carried.delete('query')
  await page.evaluate(hash => { location.hash = hash }, `#requests-explorer?${carried}`)
  await expect(drawer).toContainText('Loading record…')
  await expectDetail(page, served)
  expect(await drawer.getAttribute('data-mounted'), 'the drawer stayed mounted while the carried selection resolved').toBe('kept')
  expect(hashParams(page).get('view')).toBe('inspector')
  expect(hashParams(page).get('inspect')).toBe(`request:${served.request_id}`)
  // Only results that exclude the row close it.
  const excluded = hashParams(page)
  excluded.set('query', 'status = 502')
  await page.evaluate(hash => { location.hash = hash }, `#requests-explorer?${excluded}`)
  await expect(drawer).toHaveCount(0)
  await expect(page).not.toHaveURL(/[?&](view|inspect|selected|row_key)=/)
  await expectTable(page, { ...a, query: 'status = 502' }, zero)
})

test('AC-REJECTED-FILTER blocks list and stats reads until the link filter is corrected', async ({ page }) => {
  const { served } = fixture.rows
  const applied = scope(fixture.orgs.a.id, served, seedTime, 10)
  const params = new URLSearchParams({ org: applied.org, from: applied.from, to: applied.to,
    model: `alpha" AND model = "beta's`, view: 'table' })
  const reads: URL[] = []
  page.on('request', request => {
    const url = new URL(request.url())
    if (/^\/api\/organizations\/[^/]+\/requests(?:\/stats)?$/.test(url.pathname)) reads.push(url)
  })

  await page.clock.install()
  await page.goto(`/#requests-explorer?${params}`)
  await expect(page.getByRole('status').filter({ hasText: 'This link contains an invalid query.' })).toBeVisible()
  await page.getByRole('button', { name: 'Refresh now', exact: true }).click()
  // Advance past the automatic read's debounce as well as attempting manual refresh.
  await page.clock.runFor(1_000)
  expect(reads).toEqual([])
  await expect(page.getByRole('table', { name: 'Requests for the applied filters' })).toHaveCount(0)
  await expect(page.getByRole('group', { name: 'Applied-scope metrics' })).toHaveCount(0)

  await Promise.all([
    verifyListRead(page, applied, served),
    page.getByLabel('Query (YQL)').fill(applied.query),
  ])
  await expectTable(page, applied, served)
  expect(reads.map(url => url.pathname).sort()).toEqual([
    `/api/organizations/${applied.org}/requests`, `/api/organizations/${applied.org}/requests/stats`,
  ])
  for (const url of reads) expect(url.searchParams.get('query')).toBe(applied.query)
})

test('AC-VIEW-HISTORY returns from an opened row to the same list on Back and reopens that row on Forward', async ({ page }) => {
  const { served } = fixture.rows
  const a = scope(fixture.orgs.a.id, served, seedTime, 10)
  const [rowKey] = await Promise.all([
    verifyListRead(page, a, served),
    page.goto(`/#requests-explorer?${new URLSearchParams({ ...a, view: 'table' })}`),
  ])
  await expectTable(page, a, served)
  const drawer = page.getByRole('dialog', { name: 'Request details' })
  // The chooser exists only for a selected row, so the list state is read from the hash.
  const view = page.getByRole('combobox', { name: 'Request view' })
  await expect(drawer).toHaveCount(0)
  expectUrlScope(page, a)
  const listParams = hashParams(page)
  expect(listParams.get('view')).toBe('table')
  for (const key of ['inspect', 'selected', 'row_key']) expect(listParams.has(key), key).toBe(false)
  const listUrl = page.url()

  await openRowFromList(page, served)
  expectOpenRowUrl(page, a, served, rowKey)
  await expect(view).toHaveValue('inspector')
  const detailUrl = page.url()
  expect(detailUrl).not.toBe(listUrl)

  await page.goBack()
  await expect(drawer).toHaveCount(0)
  await expectTable(page, a, served)
  expect(hashParams(page).get('view')).toBe('table')
  expect(page.url()).toBe(listUrl)

  await page.goForward()
  await expectDetail(page, served)
  await expect(view).toHaveValue('inspector')
  expect(page.url()).toBe(detailUrl)
})

test('AC-VIEW-RELOAD reopens the deep-linked row after a reload with the list scope intact', async ({ page }) => {
  const { served } = fixture.rows
  const a = scope(fixture.orgs.a.id, served, seedTime, 10)
  const [rowKey] = await Promise.all([
    verifyListRead(page, a, served),
    page.goto(`/#requests-explorer?${new URLSearchParams({ ...a, view: 'table' })}`),
  ])
  await expectTable(page, a, served)
  await openRowFromList(page, served)
  expectOpenRowUrl(page, a, served, rowKey)
  const deepLink = page.url()

  await page.reload()
  await expectDetail(page, served)
  expect(page.url()).toBe(deepLink)
  expectOpenRowUrl(page, a, served, rowKey)
  // Closing the drawer shows the list the row was opened from.
  await page.keyboard.press('Escape')
  await expect(page.getByRole('dialog', { name: 'Request details' })).toHaveCount(0)
  await expectTable(page, a, served)
  expectUrlScope(page, a)
})
