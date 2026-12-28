import { readFileSync, statSync } from 'node:fs'
import { expect, test, type Page, type Request } from '@playwright/test'

// Uses the CV-02 stand's seeded rows and SQL read-back; no intercepted API responses.
interface FixtureRow { request_id: string; oracle: { model_used: string } }
// One physical half of the twin pair: same request_id as its sibling, exact
// addressing only through row_key.
interface TwinRow { request_id: string; row_key: string; oracle: { model_used: string } }
interface Fixture {
  session_cookie: string
  orgs: { a: { id: string }; b: { id: string } }
  users: { both: { cookie: string } }
  rows: { served: FixtureRow; zero: FixtureRow; tenantb: FixtureRow }
  twin_a: TwinRow
  twin_b: TwinRow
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

async function openRowFromList(page: Page, row: FixtureRow) {
  await page.getByRole('button', { name: `Actions: ${row.request_id}`, exact: true }).press('Enter')
  await page.getByRole('menuitem', { name: 'Inspect', exact: true }).press('Enter')
  await expectDetail(page, row)
}

function expectOpenRowUrl(page: Page, applied: ReturnType<typeof scope>, row: FixtureRow, rowKey: string) {
  const params = hashParams(page)
  for (const key of ['org', 'from', 'to', 'query'] as const) expect(params.get(key), key).toBe(applied[key])
  expect(params.get('view')).toBe('inspector')
  expect(params.get('inspect')).toBe(`request:${row.request_id}`)
  expect(params.has('selected')).toBe(false)
  expect(params.getAll('row_key')).toEqual([rowKey])
}

/** Collects the drawer's detail GETs (one request-id path segment, not stats)
 * and returns the handler for page.off — the array is filled in place. */
function observeDetailReads(page: Page, reads: URL[]) {
  const collect = (request: Request) => {
    const url = new URL(request.url())
    if (/^\/api\/organizations\/[^/]+\/requests\/[^/?]+$/.test(url.pathname) && !url.pathname.endsWith('/stats')) reads.push(url)
  }
  page.on('request', collect)
  return collect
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

  // From the first open through reload, history and the carried steps: every
  // drawer read must carry the URL's exact selector — the physical row key,
  // never the correlation fallback the store answers arbitrarily.
  const detailReads: URL[] = []
  const observeDetail = observeDetailReads(page, detailReads)

  const actions = page.getByRole('button', { name: `Actions: ${served.request_id}`, exact: true })
  await openRowFromList(page, served)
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
  // Both commits go through the app's FilterBar: an in-app write is announced,
  // so the carried selection is re-checked against the new results. A raw
  // location.hash write would arrive unannounced as a deep link, which keeps
  // its selection even off-list (AC-VIEW-RELOAD pins that below).
  await page.getByLabel('Query (YQL)').fill('')
  await expect(drawer).toContainText('Loading record…')
  await expectDetail(page, served)
  expect(await drawer.getAttribute('data-mounted'), 'the drawer stayed mounted while the carried selection resolved').toBe('kept')
  expect(hashParams(page).get('view')).toBe('inspector')
  expect(hashParams(page).get('inspect')).toBe(`request:${served.request_id}`)
  // Only an in-app commit whose results exclude the row closes the drawer.
  await page.getByLabel('Query (YQL)').fill('status = 502')
  await expect(drawer).toHaveCount(0)
  await expect(page).not.toHaveURL(/[?&](view|inspect|selected|row_key)=/)
  await expectTable(page, { ...a, query: 'status = 502' }, zero)

  expect(detailReads.length, 'the drawer must have read its row').toBeGreaterThanOrEqual(1)
  for (const read of detailReads) {
    expect(read.pathname).toBe(`/api/organizations/${a.org}/requests/${served.request_id}`)
    expect(read.searchParams.getAll('row_key')).toEqual([rowKey])
  }
  page.off('request', observeDetail)

  // Same-correlation twins: two physical rows share one request_id,
  // so a correlation-only read answers arbitrarily between them while the
  // row-key read is exact. Deep-link each half by its own key: the drawer
  // must render that half's facts — never the sibling's — and the link must
  // survive without rewrite.
  for (const [twin, sibling] of [[fixture.twin_a, fixture.twin_b], [fixture.twin_b, fixture.twin_a]] as const) {
    const twinReads: URL[] = []
    const observeTwin = observeDetailReads(page, twinReads)
    const twinUrl = `#requests-explorer?${new URLSearchParams({ org: fixture.orgs.a.id, view: 'inspector', inspect: `request:${twin.request_id}`, row_key: twin.row_key })}`
    await page.goto(`/${twinUrl}`)
    await expectDetail(page, twin)
    await expect(drawer).not.toContainText(sibling.oracle.model_used)
    expect(twinReads.length, 'the twin drawer must have read its row').toBeGreaterThanOrEqual(1)
    for (const read of twinReads) {
      expect(read.pathname).toBe(`/api/organizations/${fixture.orgs.a.id}/requests/${twin.request_id}`)
      expect(read.searchParams.getAll('row_key')).toEqual([twin.row_key])
    }
    expect(new URL(page.url()).hash, 'the twin deep link survives without rewrite').toBe(twinUrl)
    page.off('request', observeTwin)
  }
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

// The Back/Forward contract also has a light twin without the Go stand:
// src/pages/requestHistory.browser.test.ts.
test('AC-VIEW-HISTORY restores the selection-free list on Back and the same inspector on Forward', async ({ page, baseURL }) => {
  const { served } = fixture.rows
  const applied = scope(fixture.orgs.a.id, served, seedTime, 10)
  const listUrl = new URL(`/#requests-explorer?${new URLSearchParams({ ...applied, view: 'table' })}`, baseURL).href
  const [rowKey] = await Promise.all([verifyListRead(page, applied, served), page.goto(listUrl)])
  await expectTable(page, applied, served)
  const drawer = page.getByRole('dialog', { name: 'Request details' })
  await expect(drawer).toHaveCount(0)
  await expect(page).toHaveURL(listUrl)

  await openRowFromList(page, served)
  expectOpenRowUrl(page, applied, served, rowKey)
  const detailUrl = page.url()

  await page.goBack()
  await expect(page).toHaveURL(listUrl)
  await expect(drawer).toHaveCount(0)
  await expect(page.getByRole('combobox', { name: 'Request view' })).toHaveCount(0)
  await expectTable(page, applied, served)
  await expect(page.getByRole('button', { name: `Actions: ${served.request_id}`, exact: true })).toBeFocused()

  await page.goForward()
  await expectDetail(page, served)
  await expect(page.getByRole('combobox', { name: 'Request view' })).toHaveValue('inspector')
  await expect(page).toHaveURL(detailUrl)
  expectOpenRowUrl(page, applied, served, rowKey)
})

test('AC-VIEW-ARRIVAL reads an arrived selected link only under the arrived org and window', async ({ page, baseURL }) => {
  const { served, tenantb } = fixture.rows
  const a = scope(fixture.orgs.a.id, served, seedTime, 10)
  const b = scope(fixture.orgs.b.id, tenantb, seedTime, 7)
  // Both rows' physical keys come from their own organizations' list reads.
  const [rowKeyB] = await Promise.all([
    verifyListRead(page, b, tenantb),
    page.goto(`/#requests-explorer?${new URLSearchParams({ ...b, view: 'table' })}`),
  ])
  await expectTable(page, b, tenantb)
  const [rowKeyA] = await Promise.all([
    verifyListRead(page, a, served),
    page.goto(`/#requests-explorer?${new URLSearchParams({ ...a, view: 'table' })}`),
  ])
  await expectTable(page, a, served)
  await openRowFromList(page, served)
  expectOpenRowUrl(page, a, served, rowKeyA)
  const orgADrawerUrl = page.url()

  // The inspector read is a scoped fetch: after arriving at a selected link
  // under a different org and window, every detail read must target the
  // arrived scope's exact selector — never the pre-arrival drawer's.
  const detailReads: URL[] = []
  observeDetailReads(page, detailReads)

  const arrivedParams = new URLSearchParams({ ...b, view: 'inspector', inspect: `request:${tenantb.request_id}`, row_key: rowKeyB })
  const arrivedUrl = new URL(`/#requests-explorer?${arrivedParams}`, baseURL).href
  await page.evaluate(hash => { location.hash = hash }, `#requests-explorer?${arrivedParams}`)
  await expectDetail(page, tenantb)
  await expectTable(page, b, tenantb)
  await expect(page).toHaveURL(arrivedUrl)
  expect(detailReads.length, 'the arrived drawer must read its own row').toBeGreaterThanOrEqual(1)
  for (const read of detailReads) {
    expect(read.pathname).toBe(`/api/organizations/${b.org}/requests/${tenantb.request_id}`)
    expect(read.searchParams.getAll('row_key')).toEqual([rowKeyB])
  }

  // Back restores the org-A selected entry as its own deep link; the drawer
  // reads org A again and the arrived URL is not rewritten.
  detailReads.length = 0
  await page.goBack()
  await expectDetail(page, served)
  await expect(page).toHaveURL(orgADrawerUrl)
  expectOpenRowUrl(page, a, served, rowKeyA)
  expect(detailReads.length).toBeGreaterThanOrEqual(1)
  for (const read of detailReads) {
    expect(read.pathname).toBe(`/api/organizations/${a.org}/requests/${served.request_id}`)
    expect(read.searchParams.getAll('row_key')).toEqual([rowKeyA])
  }

  detailReads.length = 0
  await page.goForward()
  await expectDetail(page, tenantb)
  await expect(page).toHaveURL(arrivedUrl)
  // Awaited: un-awaited, this auto-retrying assertion outlived the test body
  // and failed the case against the closing page (session-closed protocol
  // error) instead of the state it was written to pin.
  await expectTable(page, b, tenantb)
  expect(detailReads.length, 'the forward arrival must read its own row').toBeGreaterThanOrEqual(1)
  for (const read of detailReads) {
    expect(read.pathname).toBe(`/api/organizations/${b.org}/requests/${tenantb.request_id}`)
    expect(read.searchParams.getAll('row_key')).toEqual([rowKeyB])
  }
})

test('AC-VIEW-RELOAD opens an exact deep link without requiring the row to be in the list', async ({ page, baseURL }) => {
  const { served, zero } = fixture.rows
  const applied = scope(fixture.orgs.a.id, served, seedTime, 10)
  const [rowKey] = await Promise.all([
    verifyListRead(page, applied, served),
    page.goto(`/#requests-explorer?${new URLSearchParams({ ...applied, view: 'table' })}`),
  ])
  const filtered = { ...applied, query: 'status = 502' }
  const params = new URLSearchParams({ ...filtered, inspect: `request:${served.request_id}`, row_key: rowKey })
  const deepLink = new URL(`/#requests-explorer?${params.toString().replaceAll('+', '%20')}`, baseURL).href
  await page.goto(deepLink)
  await expectDetail(page, served)
  await expectTable(page, filtered, zero)
  await expect(page).toHaveURL(deepLink)

  await page.reload()
  await expectDetail(page, served)
  await expectTable(page, filtered, zero)
  await expect(page).toHaveURL(deepLink)

  // Reproducer: two history entries select the same physical row under
  // different filters. Back from the on-list entry to the off-list deep link
  // is a traversal arrival — a deep link keeps its selection even though the
  // row is not in the filtered table below.
  const onList = new URL(`/#requests-explorer?${new URLSearchParams({ ...applied, view: 'inspector',
    inspect: `request:${served.request_id}`, row_key: rowKey }).toString().replaceAll('+', '%20')}`, baseURL).href
  await page.goto(onList)
  await expectDetail(page, served)
  await expectTable(page, applied, served)
  await page.goBack()
  // Back must not erase the off-list deep link's selection: the drawer still
  // holds the same row under the deep link's own filter.
  await expectDetail(page, served)
  await expectTable(page, filtered, zero)
  await expect(page).toHaveURL(deepLink)

  await page.keyboard.press('Escape')
  await expect(page.getByRole('dialog', { name: 'Request details' })).toHaveCount(0)
  await expectTable(page, filtered, zero)
  const closed = hashParams(page)
  for (const key of ['org', 'from', 'to', 'query'] as const) expect(closed.get(key), key).toBe(filtered[key])
})
