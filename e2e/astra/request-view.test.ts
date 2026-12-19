import assert from 'node:assert/strict'
import { readFileSync, statSync } from 'node:fs'
import { createRequire } from 'node:module'
import { test } from 'node:test'
import type * as Playwright from '../../web/dashboard/node_modules/@playwright/test/index.d.ts'

const { chromium, expect }: typeof Playwright = createRequire(new URL('../../web/dashboard/package.json', import.meta.url))('@playwright/test')

// Uses the CV-02 stand's seeded rows and SQL read-back; no intercepted API responses.
interface FixtureRow { request_id: string; oracle: { model_used: string } }
interface Fixture {
  session_cookie: string
  orgs: { a: { id: string }; b: { id: string } }
  users: { both: { cookie: string } }
  rows: { served: FixtureRow; tenantb: FixtureRow }
}

function scope(org: string, row: FixtureRow, seededAt: number, minutes: number) {
  const minute = Math.floor(seededAt / 60_000) * 60_000
  return {
    org, from: new Date(minute - minutes * 60_000).toISOString(), to: new Date(minute + 60_000).toISOString(),
    query: `request = "${row.request_id}"`,
  }
}

function hashParams(page: Playwright.Page): URLSearchParams {
  return new URLSearchParams(new URL(page.url()).hash.split('?')[1])
}

async function expectTable(page: Playwright.Page, applied: ReturnType<typeof scope>, row: FixtureRow) {
  await expect(page.getByRole('combobox', { name: 'Organization ID' })).toHaveValue(applied.org)
  await expect(page.getByLabel('From (UTC)')).toHaveValue(applied.from.slice(0, 16))
  await expect(page.getByLabel('To (UTC)')).toHaveValue(applied.to.slice(0, 16))
  await expect(page.getByLabel('Query (YQL)')).toHaveValue(applied.query)
  const table = page.getByRole('table', { name: 'Requests for the applied filters' })
  await expect(table.getByRole('cell', { name: row.oracle.model_used, exact: true })).toHaveCount(1)
  await expect(table.locator('tbody tr')).toHaveCount(1)
}

async function expectDetail(page: Playwright.Page, row: FixtureRow) {
  const drawer = page.getByRole('dialog', { name: 'Request details' })
  await expect(drawer.getByTestId('journey-upstream')).toContainText(row.oracle.model_used)
  await expect(drawer.getByText(row.request_id, { exact: true })).toBeVisible()
}

async function verifyListRead(page: Playwright.Page, applied: ReturnType<typeof scope>, row: FixtureRow) {
  const path = `/api/organizations/${applied.org}/requests`
  const response = await page.waitForResponse(res => new URL(res.url()).pathname === path)
  assert.equal(response.status(), 200)
  const query = new URL(response.url()).searchParams
  for (const key of ['from', 'to', 'query'] as const) assert.equal(query.get(key), applied[key])
  const { data } = await response.json()
  assert.deepEqual(data.map((entry: { request_id: string; model_used: string }) => [entry.request_id, entry.model_used]),
    [[row.request_id, row.oracle.model_used]])
  assert.match(data[0].row_key, /^[1-9]\d*$/)
  return data[0].row_key as string
}

async function inspectorJourney(page: Playwright.Page, url: string, fixture: Fixture, seedTime: number) {
  const { served, tenantb } = fixture.rows
  const a = scope(fixture.orgs.a.id, served, seedTime, 10)
  const [rowKey] = await Promise.all([
    verifyListRead(page, a, served),
    page.goto(`${url}/#requests-explorer?${new URLSearchParams({ ...a, view: 'table' })}`),
  ])
  await expectTable(page, a, served)

  const actions = page.getByRole('button', { name: `Actions: ${served.request_id}`, exact: true })
  await actions.press('Enter')
  await page.getByRole('menuitem', { name: 'Inspect', exact: true }).press('Enter')
  await expectDetail(page, served)
  assert.equal(hashParams(page).get('row_key'), rowKey)
  const deepLink = page.url()

  await page.keyboard.press('Escape')
  await expect(page.getByRole('dialog', { name: 'Request details' })).toHaveCount(0)
  await expect(actions).toBeFocused()
  assert.equal(hashParams(page).get('selected'), `request:${served.request_id}`)
  await expectTable(page, a, served)
  await page.getByRole('combobox', { name: 'Request view' }).selectOption('inspector')
  await expectDetail(page, served)
  assert.equal(page.url(), deepLink)

  await page.reload()
  await expectDetail(page, served)
  const log = page.getByRole('dialog', { name: 'Request details' }).getByRole('navigation').getByRole('link', {
    name: 'Open the decision log for this request', exact: true,
  })
  await log.click()
  await expect(page.getByRole('heading', { name: 'Policy decisions', exact: true })).toBeVisible()
  await page.goBack()
  await expectDetail(page, served)
  assert.equal(page.url(), deepLink)

  const b = scope(fixture.orgs.b.id, tenantb, seedTime, 7)
  const unknown = `#requests-explorer?${new URLSearchParams({ ...b, view: 'unknown', inspect: `request:${served.request_id}` })}`
  await page.evaluate(hash => { location.hash = hash }, unknown)
  await expectTable(page, b, tenantb)
  await expect(page.getByRole('dialog', { name: 'Request details' })).toHaveCount(0)
  assert.equal(new URL(page.url()).hash, unknown)
  await page.goBack()
  await expectDetail(page, served)
  await page.goForward()
  await expectTable(page, b, tenantb)
  await expect(page.getByRole('dialog', { name: 'Request details' })).toHaveCount(0)
}

test('request view restores the filter, window and physical row through detail, reload and history', { timeout: 60_000 }, async t => {
  const base = process.env.CV02_BASE_URL
  const fixturePath = process.env.CV02_FIXTURE
  assert.ok(base && fixturePath, 'CV02_BASE_URL and CV02_FIXTURE are required to run against the seeded stand')
  const url = new URL(base).origin
  const fixture = JSON.parse(readFileSync(fixturePath, 'utf8')) as Fixture
  const browser = await chromium.launch({ chromiumSandbox: true })
  t.after(() => browser.close())
  const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1440, height: 900 } })
  await page.context().addCookies([{ name: fixture.session_cookie, value: fixture.users.both.cookie, url }])
  await inspectorJourney(page, url, fixture, statSync(fixturePath).mtimeMs)
})
