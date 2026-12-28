import assert from 'node:assert/strict'
import { after, before, describe, test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { chromium, expect, type Browser, type Page } from '@playwright/test'
import { build } from 'vite'
import { DEFAULT_READ_TIMEOUT_MS } from '../api/transport.ts'

// Real Chromium over the real explorer page; every /api call is a Playwright
// route shaped like the admin API contract. Covers AC-VIEW-HISTORY's product
// behavior: Back/Forward must close the drawer on a selection-free URL, keep
// each history entry's exact selection and filters (an off-list deep link
// never degrades to a carried selection), cancel in-flight detail reads on a
// scope transition, and open a direct URL load with the entry's filters
// intact. It is the light twin of the Back/Forward cases in
// e2e-journey/request-view.spec.ts (AC-VIEW-HISTORY), which need the Go stand.
// Registered in package.json "test:browser".
// This file launches Chromium without the Chrome sandbox; the gate's sandboxed
// authority for this page is requestInspector.browser.test.ts.

const origin = 'http://dashboard.test'
const LIST_URL = `${origin}/#requests-explorer?org=A&view=table`
const DEEP_LINK = `${origin}/#requests-explorer?org=A&inspect=request:r1&row_key=17`
const Q2 = 'status >= 400'
const detail = {
  request_id: 'r1', org_id: 'A', model_requested: 'demo', model_used: 'detail-model', method: 'POST',
  status_code: 200, tokens_in: 1, tokens_out: 2, duration_ms: 5, cost_in_usd: 0,
  created_at: '2026-12-02T10:00:00Z', counterfactual_cost_usd: 0, home_region: 'us',
  tool_calls: [], tool_call_invocations: [], first_token_ms: null, attempt_count: null, retry_count: null,
}
const sibling = { ...detail, request_id: 'r2', model_used: 'sibling-model' }
const mkRow = (requestId: string, rowKey: string, model: string) => ({
  ...detail, request_id: requestId, row_key: rowKey, model_used: model,
})
// Off-list deep link: the unfiltered first page does NOT carry r1, only r2.
const UNFILTERED = [mkRow('r2', '18', 'sibling-model')]
const FILTERED = [mkRow('r1', '17', 'detail-model'), mkRow('r2', '18', 'sibling-model')]
const listPage = (rows: object[]) => ({ data: rows, pagination: { total: rows.length, total_pages: 1, page: 1 } })

let browser: Browser
let script: string

// The page entry is a virtual module under src/pages so relative imports and
// the dashboard tsconfig (automatic JSX) apply to it.
const ENTRY = '\0request-history-harness'
const harness = `
  import { createRoot } from 'react-dom/client'
  import { RequestExplorerPage } from './RequestExplorerPage'
  import { applyRequestQuery } from '../hooks/useRequestView'
  import '../i18n/index'
  ;(window as unknown as Record<string, unknown>).appQuery = (query: string) => applyRequestQuery(query)
  const root = createRoot(document.body.appendChild(document.createElement('main')))
  root.render(<RequestExplorerPage />)`

async function bundleHarness(): Promise<string> {
  const entryId = fileURLToPath(new URL('./requestHistory.harness.tsx', import.meta.url))
  const result = await build({
    root: fileURLToPath(new URL('../../', import.meta.url)),
    configFile: false, logLevel: 'error',
    plugins: [{
      name: 'request-history-harness',
      resolveId: (id: string) => id === ENTRY ? entryId : undefined,
      load: (id: string) => id === entryId ? harness : undefined,
    }],
    define: { 'process.env.NODE_ENV': '"production"' },
    build: {
      write: false, minify: false, sourcemap: false, emptyOutDir: false, copyPublicDir: false,
      lib: { entry: ENTRY, formats: ['iife'], name: 'RequestHistoryHarness' },
      rollupOptions: { input: ENTRY },
    },
  })
  const outputs = Array.isArray(result) ? result : 'output' in result ? [result] : []
  const chunk = outputs.flatMap(out => out.output).find(file => file.type === 'chunk' && file.isEntry)
  if (!chunk || chunk.type !== 'chunk') throw new Error('harness entry chunk is missing')
  return chunk.code
}

function barrier() {
  let release!: () => void
  const promise = new Promise<void>(resolve => { release = resolve })
  return { promise, release }
}

async function preparePage(page: Page): Promise<void> {
  await page.route(`${origin}/`, route => route.fulfill({ contentType: 'text/html', body: '<!doctype html><title>History</title>' }))
  // Routes match LIFO (last registration wins), so the 404 catch-all goes in
  // first and every specific route below overrides it. Exact regex routes: a
  // glob '?' is a single-char wildcard, so querystrings must be matched
  // literally. The list answers by committed filter: the unfiltered window
  // does not carry r1, the filtered one does — that difference is what makes
  // r1's deep link off-list and r1's filtered-list click a carried match.
  await page.route(/\/api\//, route => route.fulfill({ status: 404, json: {} }))
  await page.route(/\/api\/me$/, route => route.fulfill({ json: { id: 'tester', is_root: false } }))
  await page.route(/\/api\/organizations\/A\/requests\/stats/, route => route.fulfill({
    json: { total_requests: 2, success_rate: 1, average_latency_ms: 5, p95_latency_ms: 5, total_tokens_in: 3, total_tokens_out: 4, total_cost_usd: 0 },
  }))
  await page.route(/\/api\/organizations\/A\/requests\/r1\?row_key=17$/, route => route.fulfill({ json: detail }))
  await page.route(/\/api\/organizations\/A\/requests\/r2\?row_key=18$/, route => route.fulfill({ json: sibling }))
  await page.route(/\/api\/organizations\/A\/requests\/r1\?row_key=18$/, route => route.fulfill({ json: sibling }))
  await page.route(/\/api\/organizations\/A\/requests\/r2\?row_key=17$/, route => route.fulfill({ json: detail }))
  await page.route(/\/api\/organizations\/A\/requests\?/, route => {
    const query = new URL(route.request().url()).searchParams.get('query') ?? ''
    return route.fulfill({ json: listPage(query.includes('status') ? FILTERED : UNFILTERED) })
  })
  await page.route(/\/api\/organizations\/A\/policy-decisions/, route => route.fulfill({ json: { data: [], pagination: { total: 0, total_pages: 1, page: 1 } } }))
}

function hashParams(page: Page): Promise<Record<string, string | string[]>> {
  return page.evaluate(() => {
    const params = new URLSearchParams(location.hash.split('?')[1] ?? '')
    return Object.fromEntries([...new Set(params.keys())].map(key =>
      // row_key is a multi-value URL parameter by contract: always an array.
      [key, key === 'row_key' ? params.getAll(key) : params.get(key) ?? '']))
  })
}

const drawer = (page: Page) => page.getByRole('dialog', { name: 'Request details' })
const row = (page: Page, model: string) => page.getByRole('row').filter({ hasText: model })

async function expectUrl(page: Page, expected: Record<string, string | string[]>): Promise<void> {
  assert.deepEqual(await hashParams(page), expected)
}

async function boot(page: Page, url: string): Promise<void> {
  await page.goto(url)
  await page.addScriptTag({ content: script })
}

async function commitQuery(page: Page, query: string): Promise<void> {
  await page.evaluate(q => {
    type WithQuery = Window & typeof globalThis & { appQuery: (query: string) => void }
    ;(window as WithQuery).appQuery(q)
  }, query)
}

describe('request view history in real Chromium over a mocked admin API', () => {
  before(async () => {
    script = await bundleHarness()
    browser = await chromium.launch()
  })
  after(async () => { await browser?.close() })

  test('Back to the selection-free list closes the drawer and Forward reopens the row', async t => {
    const page = await browser.newPage({ reducedMotion: 'reduce' })
    t.after(() => page.close())
    await preparePage(page)
    await boot(page, LIST_URL)
    await expect(drawer(page)).toHaveCount(0)
    await row(page, 'sibling-model').click()
    await expect(drawer(page)).toContainText('sibling-model')
    const opened = await hashParams(page)
    assert.equal(opened.view, 'inspector')
    assert.equal(opened.inspect, 'request:r2')
    assert.deepEqual(opened.row_key, ['18'])

    await page.goBack()
    await expect(drawer(page)).toHaveCount(0)
    await expectUrl(page, { org: 'A', view: 'table' })

    await page.goForward()
    await expect(drawer(page)).toContainText('sibling-model')
    assert.deepEqual(await hashParams(page), opened)
  })

  test('Back to an off-list deep link keeps its selection and filters while the twin entry keeps its own', async t => {
    const page = await browser.newPage({ reducedMotion: 'reduce' })
    t.after(() => page.close())
    await preparePage(page)
    // Entry 1: the off-list deep link — the unfiltered list cannot show r1.
    await boot(page, DEEP_LINK)
    await expect(drawer(page)).toContainText('detail-model')
    await expect(row(page, 'sibling-model')).toBeVisible()

    // Entry 2: click the visible row, then carry the drawer through an
    // in-app filter commit (replaceState — same history entry).
    await row(page, 'sibling-model').click()
    await expect(drawer(page)).toContainText('sibling-model')
    await commitQuery(page, Q2)
    await expect(row(page, 'detail-model')).toBeVisible()
    await expect(drawer(page)).toContainText('sibling-model')
    const twinParams = await hashParams(page)
    assert.equal(twinParams.view, 'inspector')
    assert.equal(twinParams.inspect, 'request:r2')
    assert.equal(twinParams.query, Q2)

    // Entry 3: the same row id r1, now selected from the filtered list.
    await row(page, 'detail-model').click()
    await expect(drawer(page)).toContainText('detail-model')
    const filteredParams = await hashParams(page)
    assert.equal(filteredParams.inspect, 'request:r1')
    assert.equal(filteredParams.query, Q2)

    // Back: the twin entry keeps its own selection and filters.
    await page.goBack()
    await expect(drawer(page)).toContainText('sibling-model')
    assert.deepEqual(await hashParams(page), twinParams)
    // Back again: the off-list deep link keeps deep-link rights — the
    // drawer must show r1 under the unfiltered URL, never erase the link.
    await page.goBack()
    await expect(row(page, 'sibling-model')).toBeVisible()
    await expectUrl(page, { org: 'A', inspect: 'request:r1', row_key: ['17'] })
    await expect(drawer(page)).toContainText('detail-model')

    // Forward replays both entries with their exact states.
    await page.goForward()
    await expect(drawer(page)).toContainText('sibling-model')
    assert.deepEqual(await hashParams(page), twinParams)
    await page.goForward()
    await expect(drawer(page)).toContainText('detail-model')
    assert.deepEqual(await hashParams(page), filteredParams)
  })

  test('a detail read still in flight over the previous scope aborts and never repopulates', async t => {
    const page = await browser.newPage({ reducedMotion: 'reduce' })
    const held = barrier()
    t.after(async () => { held.release(); await page.close() })
    await preparePage(page)
    let heldSeen = false
    await page.route('**/api/organizations/A/requests/r2?row_key=18', async route => {
      if (!heldSeen) { heldSeen = true; await held.promise }
      try { await route.fulfill({ json: sibling }) } catch { /* the read was aborted */ }
    })
    await boot(page, LIST_URL)
    await expect(row(page, 'sibling-model')).toBeVisible()
    await row(page, 'sibling-model').click()
    await expect(drawer(page)).toBeVisible()
    // Traverse back while the detail read is held: it must abort, the drawer
    // must close, and releasing the read must not repopulate anything.
    // Prompt, not eventual: the transport's own read timeout aborts the fetch
    // too and emits the same event, so the wait is kept to a third of that
    // timeout and the abort is required well inside it.
    const aborted = page.waitForEvent('requestfailed', {
      timeout: DEFAULT_READ_TIMEOUT_MS / 3,
      predicate: req => req.url().includes('/requests/r2'),
    })
    const traversedAt = Date.now()
    await page.goBack()
    await expect(drawer(page)).toHaveCount(0)
    await aborted
    assert.ok(Date.now() - traversedAt < 2_000, 'the flight is aborted at the traversal')
    held.release()
    await page.evaluate(() => new Promise<void>(resolve =>
      requestAnimationFrame(() => requestAnimationFrame(() => resolve()))))
    await expect(drawer(page)).toHaveCount(0)
    await expectUrl(page, { org: 'A', view: 'table' })
  })

  test('a direct load of a filtered-list selection opens the inspector with the entry filters intact', async t => {
    const page = await browser.newPage({ reducedMotion: 'reduce' })
    t.after(() => page.close())
    await preparePage(page)
    const directUrl = `${origin}/#requests-explorer?org=A&period=7d&query=${encodeURIComponent(Q2)}&view=inspector&inspect=request:r1&row_key=17`
    await boot(page, directUrl)
    await expect(drawer(page)).toContainText('detail-model')
    await expect(row(page, 'sibling-model')).toBeVisible()
    await expectUrl(page, {
      org: 'A', period: '7d', query: Q2, view: 'inspector', inspect: 'request:r1', row_key: ['17'],
    })
  })
})
