import assert from 'node:assert/strict'
import { after, before, describe, test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { chromium, expect, type Browser, type Page } from '@playwright/test'
import { build } from 'vite'
import type { RequestAttemptPage } from '../api/requests'

// Real Chromium over the real inspector components; every /api and /auth call is a Playwright route shaped like the admin API contract. These controls prove the dashboard's fail-closed behavior only — the server's grant binding and retention enforcement are tested in Go.
// Registered in package.json "test:browser" (the mandatory dashboard-browser gate), never in the unit "test" list, which must run without a browser runtime.

const origin = 'http://dashboard.test'
const url = `${origin}/#requests-explorer?org=A&inspect=request:r1&row_key=17`
// The row as the admin API answers it, with every field it always sends.
const detail = {
  request_id: 'r1', org_id: 'A', model_requested: 'demo', model_used: 'demo', method: 'POST',
  status_code: 200, tokens_in: 1, tokens_out: 2, duration_ms: 5, cost_in_usd: 0,
  created_at: '2026-12-02T10:00:00Z', counterfactual_cost_usd: 0, home_region: 'us',
  tool_calls: [], first_token_ms: null, attempt_count: null, retry_count: null,
  response_view: { status: 'partial', reason: 'capture_limit', content: 'served answer',
    tool_calls: [{ index: 0, name: 'envelope-call' }] },
  tool_call_invocations: [{ seq: 1, tool_name: 'recorded-call', call_id: 'c1', arguments: 'recorded args' }],
}
const original = { messages: [{ role: 'user', content: 'question one' }, { role: 'user', content: 'question two' }] }
// The admin API's own refusal messages and the dashboard copy that names them.
const AMBIGUOUS = 'request payload grant target is ambiguous; bind one physical row'
const RETENTION_DISABLED = 'original payload retention is disabled'
const AMBIGUOUS_COPY = 'The stored upstream request and response were not disclosed: this request id is shared by more than one stored row, so no single row can be disclosed. Any processed response already visible in the inspector is unaffected.'
const RETENTION_COPY = 'The stored upstream request and response were not disclosed: original payload retention is disabled for this organization. Any processed response already visible in the inspector is unaffected.'
const FAILED_COPY = 'Failed to load'
const MISSING_ROW_TITLE = 'No visible row matches this selection'
const DETAIL_UNAVAILABLE_TITLE = 'Request details unavailable'
const DETAIL_UNAVAILABLE_COPY = 'The request selection was rejected or its details could not be loaded. Policy decisions below are a separate record and may still be available.'
const META_READ = 'GET /api/organizations/A/requests/r1?row_key=17'
const GRANT_ISSUE = 'POST /api/root/payload-grants'
const GRANT_URL = '**/api/root/payload-grants'
const SCOPED_READ = 'GET /api/organizations/A/requests/r1?scope=payload.read_originals&row_key=17'
const SCOPED_URL = '**/api/organizations/A/requests/r1?scope=payload.read_originals&row_key=17'
const TOKEN = 'a3f1e2d3c4b5a697'.repeat(4)
const ATTEMPT_URL = '**/api/organizations/A/requests/r1/attempts?*'
const ATTEMPT_CURSOR = 'a8d0ef87-fe07-4c4f-ab0b-68fd173eec27'
const ATTEMPT_FIRST: RequestAttemptPage = {
  schema_version: 1, coverage: 'partial', invocation_id: '176c0cb0-10f9-4aaa-a8f5-b1e2dcf6cefd', next_cursor: ATTEMPT_CURSOR,
  attempts: [{ ordinal: 1, hop: 1, pass: 1, candidate_id: 'recorded-primary', provider: 'fixture-a', model_requested: 'demo/chat',
    outcome: 'executed', no_send: false, http_status: 503, termination: 'upstream_error', error_class: 'upstream',
    start_ms: 10, first_byte_ms: null, end_ms: 90 }],
}
const ATTEMPT_NEXT: RequestAttemptPage = {
  schema_version: 1, coverage: 'partial', invocation_id: '176c0cb0-10f9-4aaa-a8f5-b1e2dcf6cefd',
  attempts: [
    { ordinal: 2, hop: 2, pass: 1, candidate_id: 'recorded-overlap', provider: 'fixture-b', model_requested: 'demo/chat',
      outcome: 'executed', no_send: false, http_status: 200, termination: 'completed', error_class: '',
      start_ms: 40, first_byte_ms: 50, end_ms: 100 },
    { ordinal: 4, hop: 3, pass: 1, candidate_id: 'recorded-refusal', provider: 'fixture-c', model_requested: 'demo/chat',
      outcome: 'not_executed', no_send: true, http_status: null, termination: 'policy_denied', error_class: 'policy',
      start_ms: 80, first_byte_ms: null, end_ms: null },
  ],
}
const decision = (policy: string, org = 'A') => ({
  id: policy, org_id: org, request_id: 'r1', policy_id: policy, policy_version: 3,
  mode: 'enforce', verdict: 'deny', findings: [], findings_valid: true,
  duration_ms: 1, created_at: '2026-12-02T10:00:00Z',
})
const decisionPage = (rows: object[]) => ({ data: rows, pagination: { total: rows.length, total_pages: 1, page: 1 } })
function barrier() {
  let release!: () => void
  const promise = new Promise<void>(resolve => { release = resolve })
  return { promise, release }
}
async function observeResponseBodies(page: Page) {
  await page.addInitScript(() => {
    const bodies: string[] = []
    Object.assign(window, { inspectorBodies: bodies })
    const text = Response.prototype.text
    const json = Response.prototype.json
    Response.prototype.text = async function () {
      const value = await text.call(this)
      bodies.push(value)
      return value
    }
    Response.prototype.json = async function () {
      const value: unknown = await json.call(this)
      bodies.push(JSON.stringify(value))
      return value
    }
  })
}
async function settleBody(page: Page, canary: string) {
  await page.waitForFunction(value => (window as unknown as { inspectorBodies: string[] }).inspectorBodies.some(body => body.includes(value)), canary)
  await page.evaluate(() => new Promise<void>(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))))
}
let browser: Browser
let script: string

// The page entry is a virtual module under src/pages so relative imports and
// the dashboard tsconfig (automatic JSX) apply to it.
const ENTRY = '\0request-inspector-harness'
const harness = `
  import { lazy, Suspense } from 'react'
  import { createRoot } from 'react-dom/client'
  import { ChunkErrorBoundary } from '../components/ChunkErrorBoundary'
  import { RequestExplorerPage } from './RequestExplorerPage'
  import { RequestInspector } from '../components/astra/RequestInspector'
  import '../i18n/index'
  const BrokenPage = lazy(() => Promise.reject(new Error('stale chunk')))
  const root = createRoot(document.body.appendChild(document.createElement('main')))
  if (location.hash === '#signature') {
    window.renderSignature = (status, verifying, enabled) => root.render(
      <RequestInspector record={{ id: 'signature-row' }} verify={{ status, verifying, onVerify: enabled ? () => { window.verifyCalls++ } : undefined }} />)
    window.verifyCalls = 0
    window.renderSignature('unverified', false, false)
  } else root.render(location.hash === '#stale' ? <ChunkErrorBoundary><Suspense><BrokenPage /></Suspense></ChunkErrorBoundary> : <RequestExplorerPage />)`

async function bundleHarness(): Promise<string> {
  const entryId = fileURLToPath(new URL('./requestInspector.harness.tsx', import.meta.url))
  const result = await build({
    root: fileURLToPath(new URL('../../', import.meta.url)),
    configFile: false, logLevel: 'error',
    plugins: [{
      name: 'request-inspector-harness',
      resolveId: (id: string) => id === ENTRY ? entryId : undefined,
      load: (id: string) => id === entryId ? harness : undefined,
    }],
    define: { 'process.env.NODE_ENV': '"production"' },
    build: {
      write: false, minify: false, sourcemap: false, emptyOutDir: false, copyPublicDir: false,
      lib: { entry: ENTRY, formats: ['iife'], name: 'RequestInspectorHarness' },
      rollupOptions: { input: ENTRY },
    },
  })
  const outputs = Array.isArray(result) ? result : 'output' in result ? [result] : []
  const chunk = outputs.flatMap(out => out.output).find(file => file.type === 'chunk' && file.isEntry)
  if (!chunk || chunk.type !== 'chunk') throw new Error('harness entry chunk is missing')
  return chunk.code
}

async function prepareInspector(page: Page, isRoot: boolean, row: object = detail) {
  await page.route(`${origin}/`, route => route.fulfill({ contentType: 'text/html', body: '<!doctype html><title>Inspector</title>' }))
  await page.route('**/api/**', route => route.fulfill({ status: 404, json: {} }))
  await page.route('**/api/me', route => route.fulfill({ json: { id: 'tester', is_root: isRoot } }))
  await page.route('**/requests/r1?row_key=17', route => route.fulfill({ json: row }))
  await page.route('**/requests/r1/attempts?*', route => route.fulfill({ json: { schema_version: 1, coverage: 'unknown' } }))
}

async function openInspector(page: Page) {
  await page.goto(url)
  await page.addScriptTag({ content: script })
}

// Every grant issuance and request-detail read the page makes, in order.
function recordPayloadCalls(page: Page): string[] {
  const calls: string[] = []
  page.on('request', request => {
    const { pathname, search } = new URL(request.url())
    if (pathname.endsWith('/payload-grants') || pathname.endsWith('/requests/r1')) calls.push(`${request.method()} ${pathname}${search}`)
  })
  return calls
}

async function allowCsrf(page: Page) {
  await page.route('**/auth/csrf', route => route.fulfill({ json: { csrf_token: 'csrf' } }))
}

function grantIssued(token: string) {
  return { status: 201, json: {
    grant_id: 'grant-fixture', payload_grant: token, org_id: 'A', request_id: 'r1', expires_at: '2026-12-02T00:01:00Z',
  } }
}

// Opens the inspector as root, issues a grant and discloses `row`; returns
// every payload-related call the page made.
async function disclose(page: Page, row: object): Promise<string[]> {
  const calls = recordPayloadCalls(page)
  await prepareInspector(page, true)
  await allowCsrf(page)
  await page.route(GRANT_URL, route => route.fulfill(grantIssued(TOKEN)))
  await page.route(SCOPED_URL, route => {
    assert.equal(route.request().headers()['x-request-payload-grant'], TOKEN)
    return route.fulfill({ json: row })
  })
  await openInspector(page)
  await page.getByTestId('request-exchange').getByRole('button').click()
  return calls
}

// Every surface the operator can read: the DOM, the URL and the tab title.
async function leaked(page: Page, secret: string): Promise<string[]> {
  return page.evaluate(s => [document.documentElement.outerHTML, location.href, document.title]
    .filter(text => text.includes(s)), secret)
}

// Captured while original retention was off: no processed snapshot at all.
const bareRow = {
  request_id: 'r1', org_id: 'A', model_requested: 'demo', model_used: 'demo', method: 'POST',
  status_code: 200, tokens_in: 1, tokens_out: 2, duration_ms: 5, cost_in_usd: 0,
  created_at: '2026-12-02T10:00:00Z', counterfactual_cost_usd: 0, home_region: 'us',
  tool_calls: [], tool_call_invocations: [], first_token_ms: null, attempt_count: null, retry_count: null,
}
// Each refusal as the admin API answers it, over a row with no processed snapshot.
const REFUSALS = [
  { name: 'shared request id (409)', issue: { status: 409, json: { error: AMBIGUOUS } }, copy: AMBIGUOUS_COPY, reads: [META_READ, GRANT_ISSUE] },
  { name: 'disabled retention (403)', issue: grantIssued(TOKEN), copy: RETENTION_COPY, reads: [META_READ, GRANT_ISSUE, SCOPED_READ] },
]

describe('request inspector in real Chromium over a mocked admin API', () => {
  before(async () => {
    script = await bundleHarness()
    browser = await chromium.launch({ chromiumSandbox: true })
  })
  after(async () => { await browser?.close() })

  test('keyboard reads the table and appends the next sealed page to the same waterfall', async t => {
    const page = await browser.newPage({ reducedMotion: 'reduce' })
    const next = barrier()
    t.after(async () => { next.release(); await page.close() })
    await prepareInspector(page, false)
    const queries: string[] = []
    await page.route(ATTEMPT_URL, async route => {
      const { search } = new URL(route.request().url())
      queries.push(search)
      if (search === '?row_key=17') return route.fulfill({ json: ATTEMPT_FIRST })
      await next.promise
      return route.fulfill({ json: ATTEMPT_NEXT })
    })
    await openInspector(page)
    const dialog = page.getByRole('dialog')
    const section = dialog.getByRole('region', { name: 'Attempts', exact: true })
    await expect(section.getByText('Some attempt telemetry was not captured. Only recorded data is shown.')).toBeVisible()
    const scrollRegion = section.getByRole('region', { name: 'Recorded attempts' })
    const table = scrollRegion.getByRole('table', { name: 'Recorded attempts' })
    await expect(table.getByRole('rowheader')).toHaveText(['1'])
    await expect(table.getByText('Duration: 80 ms')).toBeVisible()
    await scrollRegion.focus()
    await page.keyboard.press('Tab')
    const more = section.getByRole('button', { name: 'Load more attempts' })
    await expect(more).toBeFocused()
    await page.keyboard.press('Enter')
    await expect(section.getByRole('button', { name: 'Loading attempts…' })).toBeFocused()
    await page.keyboard.press('Enter')
    next.release()
    const last = section.getByRole('button', { name: 'No more pages' })
    await expect(last).toBeFocused()
    await expect(last).toBeDisabled()
    await expect(table.getByRole('rowheader')).toHaveText(['1', '2', '4'])
    const refusal = table.getByRole('row').filter({ hasText: 'recorded-refusal' })
    await expect(refusal.getByRole('cell').last()).toHaveText('Yes')
    await expect(refusal.getByText('End: Not recorded')).toBeVisible()
    await expect(section.getByTestId('attempt-span-1')).toHaveAttribute('style', 'left: 10%; width: 80%;')
    await expect(section.getByTestId('attempt-span-2')).toHaveAttribute('style', 'left: 40%; width: 60%;')
    await expect(section.getByTestId('attempt-span-4')).toHaveCount(0)
    assert.deepEqual(queries, ['?row_key=17', '?row_key=17&cursor=a8d0ef87-fe07-4c4f-ab0b-68fd173eec27'])
    await page.keyboard.press('Escape')
    await expect(dialog).toHaveCount(0)
  })

  const cases = [
    { name: 'unknown', status: 200, json: { schema_version: 1, coverage: 'unknown' },
      message: 'Attempt telemetry was not captured or is no longer available for this request.' },
    { name: 'partial without rows', status: 200, json: { schema_version: 1, coverage: 'partial', invocation_id: ATTEMPT_FIRST.invocation_id },
      message: 'Some attempt telemetry was not captured. Only recorded data is shown.' },
    { name: 'measured zero', status: 200, json: { schema_version: 1, coverage: 'complete', invocation_id: ATTEMPT_FIRST.invocation_id },
      message: 'The completed capture recorded zero attempts.' },
    { name: 'forbidden', status: 403, json: { error: 'forbidden' },
      message: 'You do not have permission to read attempt telemetry for this request.' },
  ]

  for (const { name, message, status, json } of cases) {
    test(`attempts shows a distinct notice with no empty chart for ${name}`, async t => {
      const page = await browser.newPage()
      t.after(() => page.close())
      await prepareInspector(page, false, { ...detail, attempt_count: 7, retry_count: 6 })
      await page.route(ATTEMPT_URL, route => route.fulfill({ status, json }))
      await openInspector(page)
      const section = page.getByRole('region', { name: 'Attempts', exact: true })
      await expect(section.getByRole('status').filter({ hasText: message })).toBeVisible()
      await expect(section.getByRole('table')).toHaveCount(0)
      await expect(section.getByTestId('attempt-waterfall')).toHaveCount(0)
    })
  }

  test('paging failure stays distinct from missing capture and a refused retry clears the old page', async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    await prepareInspector(page, false)
    let reads = 0
    await page.route(ATTEMPT_URL, route => {
      const answers = [
        { status: 200, json: ATTEMPT_FIRST },
        { status: 503, json: { error: 'attempt storage unavailable' } },
        { status: 403, json: { error: 'forbidden' } },
      ]
      return route.fulfill(answers[reads++])
    })
    await openInspector(page)
    const section = page.getByRole('region', { name: 'Attempts', exact: true })
    await section.getByRole('button', { name: 'Load more attempts' }).click()
    await expect(section.getByText('Could not load more attempts. Only previously loaded rows are shown.')).toBeVisible()
    await expect(section.getByRole('rowheader')).toHaveText(['1'])
    await section.getByRole('button', { name: 'Retry' }).click()
    await expect(section.getByText('You do not have permission to read attempt telemetry for this request.')).toBeVisible()
    await expect(section.getByRole('table')).toHaveCount(0)
    await expect(section.getByTestId('attempt-waterfall')).toHaveCount(0)
    assert.equal(reads, 3)
  })

  test('a correlation-only selection does not fetch attempts for an arbitrary sibling', async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    await prepareInspector(page, false)
    await page.route('**/api/organizations/A/requests/r1', route => route.fulfill({ json: detail }))
    const reads: string[] = []
    page.on('request', request => {
      if (new URL(request.url()).pathname.endsWith('/attempts')) reads.push(request.url())
    })
    await page.goto(`${origin}/#requests-explorer?org=A&inspect=request:r1`)
    await page.addScriptTag({ content: script })
    const section = page.getByRole('region', { name: 'Attempts', exact: true })
    await expect(section.getByText('Attempt capture cannot be checked from this link. Select a specific row in Requests.')).toBeVisible()
    await expect(section.getByRole('table')).toHaveCount(0)
    assert.deepEqual(reads, [])
  })

  test('changing the physical row discards the old table and cursor', async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    await prepareInspector(page, false)
    await page.route('**/requests/r1?row_key=18', route => route.fulfill({ json: detail }))
    const queries: string[] = []
    await page.route(ATTEMPT_URL, route => {
      const { search } = new URL(route.request().url())
      queries.push(search)
      return route.fulfill({ json: search === '?row_key=17' ? ATTEMPT_FIRST : { schema_version: 1, coverage: 'unknown' } })
    })
    await openInspector(page)
    const section = page.getByRole('region', { name: 'Attempts', exact: true })
    await expect(section.getByText('Candidate: recorded-primary')).toBeVisible()
    await page.evaluate(() => { location.hash = '#requests-explorer?org=A&inspect=request:r1&row_key=18' })
    await expect(section.getByText('Attempt telemetry was not captured or is no longer available for this request.')).toBeVisible()
    await expect(section.getByRole('table')).toHaveCount(0)
    await expect(section.getByRole('button', { name: 'Load more attempts' })).toHaveCount(0)
    assert.deepEqual(queries, ['?row_key=17', '?row_key=18'])
  })

  test('signature action preserves disabled, pending and result states', async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    await page.route(`${origin}/`, route => route.fulfill({ contentType: 'text/html', body: '<!doctype html><title>Inspector</title>' }))
    await page.goto(`${origin}/#signature`)
    await page.addScriptTag({ content: script })
    const button = page.getByRole('button', { name: 'Verify signature' })
    await expect(button).toBeDisabled()
    await expect(page.getByText(/Signature verified|Verification failed/)).toHaveCount(0)
    const render = (status: string, verifying: boolean, enabled: boolean) => page.evaluate(args => {
      (window as unknown as { renderSignature: (...args: [string, boolean, boolean]) => void }).renderSignature(...args)
    }, [status, verifying, enabled] as [string, boolean, boolean])
    await render('unverified', false, true)
    await expect(button).toBeEnabled()
    await button.click()
    assert.equal(await page.evaluate(() => (window as unknown as { verifyCalls: number }).verifyCalls), 1)
    await render('unverified', true, true)
    await expect(page.getByRole('button', { name: 'Verifying…' })).toBeDisabled()
    await expect(page.getByText(/Signature verified|Verification failed/)).toHaveCount(0)
    await render('valid', false, true)
    await expect(page.getByText('Signature verified — the recorded claim is intact (this does not prove physical inference location).')).toBeVisible()
    await render('invalid', false, true)
    await expect(page.getByText('Verification failed — do not trust this attestation.')).toBeVisible()
    await expect(page.getByText(/Signature verified/)).toHaveCount(0)
  })

  test('late sibling and organization decisions and details cannot replace the current selection', { timeout: 15000 }, async t => {
    const page = await browser.newPage()
    const first = barrier(), second = barrier(), firstSeen = barrier(), secondSeen = barrier()
    const firstDetail = barrier(), secondDetail = barrier(), firstDetailSeen = barrier(), secondDetailSeen = barrier()
    t.after(async () => { first.release(); second.release(); firstDetail.release(); secondDetail.release(); await page.close() })
    await observeResponseBodies(page)
    await prepareInspector(page, true)
    const calls: string[] = []
    page.on('request', request => {
      const u = new URL(request.url())
      if (u.pathname.endsWith('/requests/r1') || u.pathname.endsWith('/policy-decisions')) {
        calls.push(`${request.method()} ${u.pathname}${u.search}`)
      }
    })
    let aDecisions = 0
    await page.route('**/api/organizations/A/policy-decisions?*', async route => {
      const n = ++aDecisions
      if (n === 1) { firstSeen.release(); await first.promise }
      if (n === 3) { secondSeen.release(); await second.promise }
      const policy = ['old-sibling-decision', 'current-sibling-decision', 'old-org-decision'][n - 1]
      await route.fulfill({ json: decisionPage([decision(policy)]) })
    })
    await page.route('**/api/organizations/B/policy-decisions?*', route => route.fulfill({
      json: decisionPage([decision('current-org-decision', 'B')]),
    }))
    await page.route('**/api/organizations/A/requests/r1?row_key=17', async route => {
      firstDetailSeen.release(); await firstDetail.promise
      await route.fulfill({ json: { ...detail, model_used: 'old-sibling-model' } })
    })
    await page.route('**/api/organizations/A/requests/r1?row_key=18', async route => {
      await route.fulfill({ json: { ...detail, model_used: 'current-sibling-model' } })
    })
    await page.route('**/api/organizations/A/requests/r1?row_key=19', async route => {
      secondDetailSeen.release(); await secondDetail.promise
      await route.fulfill({ json: { ...detail, model_used: 'old-org-model' } })
    })
    await page.route('**/api/organizations/B/requests/r1?row_key=19', route => route.fulfill({
      json: { ...detail, org_id: 'B', model_used: 'current-org-model' },
    }))
    await openInspector(page)
    await Promise.all([firstSeen.promise, firstDetailSeen.promise])
    await expect(page.getByTestId('inspector-decisions-loading')).toBeVisible()
    await page.evaluate(() => { location.hash = '#requests-explorer?org=A&inspect=request:r1&row_key=18' })
    const drawer = page.getByRole('dialog')
    const preview = page.getByTestId('inspector-policy-decisions')
    await expect(drawer).toContainText('current-sibling-model')
    await expect(preview).toContainText('current-sibling-decision @v3')
    first.release(); firstDetail.release()
    await Promise.all([settleBody(page, 'old-sibling-decision'), settleBody(page, 'old-sibling-model')])
    await expect(drawer).toContainText('current-sibling-model')
    await expect(preview).toContainText('current-sibling-decision @v3')
    await expect(drawer).not.toContainText('old-sibling-model')
    await expect(preview).not.toContainText('old-sibling-decision')
    await page.evaluate(() => { location.hash = '#requests-explorer?org=A&inspect=request:r1&row_key=19' })
    await Promise.all([secondSeen.promise, secondDetailSeen.promise])
    await expect(page.getByTestId('inspector-decisions-loading')).toBeVisible()
    await expect(drawer).not.toContainText('current-sibling-model')
    await page.evaluate(() => { location.hash = '#requests-explorer?org=B&inspect=request:r1&row_key=19' })
    await expect(drawer).toContainText('current-org-model')
    await expect(preview).toContainText('current-org-decision @v3')
    second.release(); secondDetail.release()
    await Promise.all([settleBody(page, 'old-org-decision'), settleBody(page, 'old-org-model')])
    await expect(drawer).toContainText('current-org-model')
    await expect(preview).toContainText('current-org-decision @v3')
    await expect(drawer).not.toContainText('old-org-model')
    await expect(preview).not.toContainText('old-org-decision')
    assert.deepEqual(calls.filter(c => c.includes('/requests/r1')), [
      META_READ, 'GET /api/organizations/A/requests/r1?row_key=18',
      'GET /api/organizations/A/requests/r1?row_key=19', 'GET /api/organizations/B/requests/r1?row_key=19',
    ])
    const decisionQuery = '?page=1&page_size=50&entity=decisions&request_id=r1'
    assert.deepEqual(calls.filter(c => c.includes('/policy-decisions?')), [
      ...Array(3).fill(`GET /api/organizations/A/policy-decisions${decisionQuery}`),
      `GET /api/organizations/B/policy-decisions${decisionQuery}`,
    ])
  })

  test('missing detail still shows correlated decisions, failure and retry with bounded preview', { timeout: 15000 }, async t => {
    const page = await browser.newPage()
    const retry = barrier(), retrySeen = barrier()
    t.after(async () => { retry.release(); await page.close() })
    await page.route(`${origin}/`, route => route.fulfill({ contentType: 'text/html', body: '<!doctype html><title>Inspector</title>' }))
    await page.route('**/api/**', route => route.fulfill({ status: 418, json: { error: 'unexpected route' } }))
    await page.route('**/api/me', route => route.fulfill({ json: { id: 'tester', is_root: true } }))
    const detailCalls = recordPayloadCalls(page)
    await page.route('**/api/organizations/A/requests/r1?row_key=17', route => route.fulfill({ status: 404, json: {} }))
    const calls: string[] = []
    await page.route('**/api/organizations/A/policy-decisions?*', async route => {
      const u = new URL(route.request().url())
      calls.push(`${route.request().method()} ${u.pathname}${u.search}`)
      if (calls.length === 1) { await route.fulfill({ status: 503, json: {} }); return }
      retrySeen.release(); await retry.promise
      const rows = [decision('applied'), { ...decision('shadow'), mode: 'shadow', verdict: 'allow', findings_valid: false },
        decision('third'), decision('fourth'), decision('fifth'), decision('hidden-sixth')]
      await route.fulfill({ json: decisionPage(rows) })
    })
    await openInspector(page)
    const drawer = page.getByRole('dialog')
    const preview = page.getByTestId('inspector-policy-decisions')
    await expect(drawer).toContainText(MISSING_ROW_TITLE)
    await expect(preview).toContainText('These evaluations match the request ID, not a specific request-log row.')
    await expect(preview).toContainText('Failed to load the policy decisions for this request.')
    await preview.getByRole('button', { name: 'Retry' }).click()
    await retrySeen.promise
    await expect(page.getByTestId('inspector-decisions-loading')).toBeVisible()
    await expect(preview).not.toContainText('applied @v3')
    retry.release()
    await expect(preview.getByTestId('inspector-decision-row')).toHaveCount(5)
    await expect(preview).toContainText('applied @v3')
    await expect(preview).toContainText('Applied action: deny')
    await expect(preview).toContainText('Shadow finding (would-have, not applied): allow')
    await expect(preview).toContainText('Detector detail unreadable (legacy record) — the verdict above still stands.')
    await expect(preview).toContainText('More evaluations exist in the decision log.')
    await expect(preview).not.toContainText('hidden-sixth')
    await expect(preview.getByTestId('inspector-decisions-open-log')).toHaveAttribute('href', '#policy-decisions?org=A&request=r1')
    assert.deepEqual(calls, Array(2).fill('GET /api/organizations/A/policy-decisions?page=1&page_size=50&entity=decisions&request_id=r1'))
    assert.deepEqual(detailCalls, [META_READ])
    await expect(drawer).toContainText(MISSING_ROW_TITLE)
    await expect(drawer).not.toContainText('served answer')
    await expect(drawer.getByTestId('request-exchange')).toHaveCount(0)
  })

  test('clicking a physical sibling binds the detail and raw record, and privacy removes it', { timeout: 15000 }, async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    await prepareInspector(page, true)
    const rows = [
      { ...detail, row_key: '17', model_used: 'list-first', cost_usd: 0 },
      { ...detail, row_key: '18', model_used: 'list-second', cost_usd: 0 },
    ]
    await page.route('**/api/organizations/A/requests?*', route => route.fulfill({ json: decisionPage(rows) }))
    const calls = recordPayloadCalls(page)
    await page.route('**/api/organizations/A/requests/r1?row_key=18', route => route.fulfill({
      json: { ...detail, model_used: 'selected-physical-model', response: { marker: 'selected-raw-marker' } },
    }))
    await page.goto(`${origin}/#requests-explorer?org=A`)
    await page.addScriptTag({ content: script })
    await page.getByRole('row').filter({ hasText: 'list-second' }).click()
    const drawer = page.getByRole('dialog')
    await expect(drawer).toContainText('selected-physical-model')
    await expect(drawer).not.toContainText('list-first')
    await expect(page).toHaveURL(/row_key=18/)
    const raw = drawer.locator('details').filter({ hasText: 'Raw record JSON' })
    await raw.locator('summary').click()
    await expect(raw.locator('pre')).toBeVisible()
    await expect(raw.locator('pre')).toContainText('selected-raw-marker')
    assert.deepEqual(calls, ['GET /api/organizations/A/requests/r1?row_key=18'])
    await expect(drawer.getByTestId('request-exchange')).toBeVisible()
    await page.getByRole('checkbox', { name: /privacy/i }).check()
    await expect(raw).toHaveCount(0)
    await expect(drawer).not.toContainText('selected-raw-marker')
    await expect(drawer.getByTestId('request-exchange')).toHaveCount(0)
    const actualModel = drawer.locator('dt', { hasText: 'Model (actual)' }).locator('xpath=..')
    await expect(actualModel).toContainText('selected-physical-model')
    await expect(actualModel).not.toContainText('list-first')
  })

  test('root disclosure reads the selected row only after a grant, and close discards it', async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    await prepareInspector(page, true)
    const log: string[] = []
    let grantBody: unknown
    let grantHeader: string | undefined
    await page.route('**/auth/csrf', route => route.fulfill({ json: { csrf_token: 'csrf' } }))
    await page.route('**/api/root/payload-grants', route => {
      log.push(route.request().method())
      grantBody = route.request().postDataJSON()
      return route.fulfill(grantIssued(TOKEN))
    })
    await page.route('**/api/organizations/A/requests/r1?scope=payload.read_originals&row_key=17', route => {
      log.push(route.request().method())
      grantHeader = route.request().headers()['x-request-payload-grant']
      return route.fulfill({ json: { ...detail, upstream_request: original, upstream_response: 'raw response' } })
    })
    await openInspector(page)
    const exchange = page.getByTestId('request-exchange')
    await expect(exchange).toBeVisible()
    await expect(exchange.locator('dl')).toHaveCount(0)
    assert.deepEqual(log, [])
    await exchange.getByRole('button').click()
    await expect(exchange.getByTestId('upstream-request-body')).toHaveText(JSON.stringify(original))
    await expect(exchange.locator('dd').nth(1)).toHaveText('question two')
    await expect(exchange.getByTestId('exchange-answer-status')).toHaveText('Partial capture · capture_limit')
    await expect(exchange.getByTestId('exchange-answer')).toContainText('served answer')
    await expect(exchange.locator('details pre')).toHaveText('raw response')
    await expect(exchange.locator('li pre')).toHaveText('recorded args')
    await exchange.getByRole('button', { name: 'Close' }).click()
    await expect(exchange.locator('dl')).toHaveCount(0)
    assert.deepEqual(log, ['POST', 'GET'])
    assert.deepEqual(grantBody, { org_id: 'A', request_id: 'r1', scope: 'payload.read_originals', ttl_seconds: 60 })
    assert.equal(grantHeader, TOKEN)
    await page.getByRole('checkbox', { name: /privacy/i }).check()
    await expect(exchange).toHaveCount(0)
  })

  test('wire numbers remain exact on detail and audited exchange, then disappear on close', async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    await prepareInspector(page, true)
    await page.route('**/requests/r1?row_key=17', route => route.fulfill({
      contentType: 'application/json', body: `${JSON.stringify(detail).slice(0, -1)},"response":{"id":18446744073709551615}}`,
    }))
    await allowCsrf(page)
    await page.route(GRANT_URL, route => route.fulfill(grantIssued(TOKEN)))
    await page.route(SCOPED_URL, route => {
      assert.equal(route.request().headers()['x-request-payload-grant'], TOKEN)
      return route.fulfill({ contentType: 'application/json',
        body: `${JSON.stringify(detail).slice(0, -1)},"upstream_request":[18446744073709551615,-9223372036854775808],"upstream_response":{"id":18446744073709551615}}`,
      })
    })
    await openInspector(page)
    const dialog = page.getByRole('dialog')
    const raw = dialog.locator('details').filter({ hasText: 'Raw record JSON' }).locator('pre')
    await expect(raw).toContainText('18446744073709551615')
    await expect(raw).not.toContainText('18446744073709552000')
    const exchange = page.getByTestId('request-exchange')
    await exchange.getByRole('button').click()
    await expect(exchange.getByTestId('upstream-request-body')).toHaveText('[18446744073709551615,-9223372036854775808]')
    await expect(exchange.locator('details pre')).toHaveText('{"id":18446744073709551615}')
    await exchange.getByRole('button', { name: 'Close' }).click()
    await expect(exchange.locator('dl')).toHaveCount(0)
    assert.deepEqual(await page.evaluate(() => [localStorage, sessionStorage].map(s => JSON.stringify(s)).filter(s => s.includes('18446744073709551615'))), [])
  })

  test('question uses the final user turn or the exact captured fallback', async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    const cases = [
      { raw: '{"messages":[{"role":"user","content":"old"},{"role":"assistant","content":"answer"},{"role":"user","content":"final"}]}', expected: 'final' },
      { raw: '{"messages":[{"role":"user","content":"stale"},{"role":"user","content":[{"type":"image"}]}]}', expected: '{"messages":[{"role":"user","content":"stale"},{"role":"user","content":[{"type":"image"}]}]}' },
      { raw: '{"n":18446744073709551615', expected: '{"n":18446744073709551615' },
      { raw: '{ "n": 18446744073709551615 }', expected: '{ "n": 18446744073709551615 }' },
      { raw: '', expected: '—' },
    ]
    await prepareInspector(page, true)
    await allowCsrf(page)
    await page.route(GRANT_URL, route => route.fulfill(grantIssued(TOKEN)))
    let raw = ''
    await page.route(SCOPED_URL, route => route.fulfill({ json: { ...detail, upstream_request: raw } }))
    await openInspector(page)
    const exchange = page.getByTestId('request-exchange')
    for (const entry of cases) {
      raw = entry.raw
      await exchange.getByRole('button').click()
      await expect(exchange.locator('dd').nth(1)).toHaveText(entry.expected)
      await expect(exchange.getByTestId('upstream-request-body')).toHaveText(entry.raw)
      await exchange.getByRole('button', { name: 'Close' }).click()
    }
  })

  test('detail fields prefer recorded invocations and privacy hides content but keeps answer status', async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    await prepareInspector(page, false)
    await openInspector(page)
    const fields = page.getByRole('dialog').locator('dl').first()
    await expect(fields).toContainText('recorded-call')
    await expect(fields).not.toContainText('envelope-call')
    await expect(fields).toContainText('served answer')
    await expect(fields).toContainText('No stored snapshot')
    await expect(fields.getByTestId('request-exchange')).toHaveCount(0)
    await page.getByRole('checkbox', { name: /privacy/i }).check()
    await expect(fields).not.toContainText('recorded-call')
    await expect(fields).not.toContainText('served answer')
    await expect(fields).toContainText('Partial capture · capture_limit')
    await expect(fields).toContainText('•••')
  })

  test('Retry page replaces the stale document and preserves its route', async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    let documents = 0
    await page.route(`${origin}/`, route => route.fulfill({ contentType: 'text/html', body: `<p>Document ${++documents}</p>` }))
    await page.goto(`${origin}/#stale`)
    await page.addScriptTag({ content: script })
    await page.getByRole('alert').getByRole('button', { name: 'Retry page' }).click()
    await expect(page.locator('body')).toHaveText('Document 2')
    assert.equal(page.url(), `${origin}/#stale`)
  })

  test('a refused issuance for a shared request id (409) names the refusal and reads no payload', async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    await prepareInspector(page, true)
    const calls = recordPayloadCalls(page)
    await allowCsrf(page)
    await page.route('**/api/root/payload-grants', route => route.fulfill({ status: 409, json: { error: AMBIGUOUS } }))
    await openInspector(page)
    const exchange = page.getByTestId('request-exchange')
    await exchange.getByRole('button').click()
    const notice = exchange.getByRole('alert')
    await expect(notice).toHaveText(AMBIGUOUS_COPY)
    await expect(exchange).not.toContainText('API error')
    // One refused issuance: no scoped read, no row-less or sibling read, no retry.
    assert.deepEqual(calls, [META_READ, GRANT_ISSUE])
    await expect(exchange.locator('dl')).toHaveCount(0)
    await expect(page.getByTestId('upstream-request-body')).toHaveCount(0)
    // Only the stored originals are withheld; the processed answer stays visible.
    await expect(page.getByRole('dialog')).toContainText('served answer')
    await expect(page.getByRole('dialog')).toContainText('Model answer (served)')
    await expect(page.getByRole('dialog')).not.toContainText('question one')
    await expect(exchange.getByRole('button')).toHaveText('Show request body and response (audited)')
  })

  test('a refused redemption for disabled retention (403) shows no payload and never exposes the grant', async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    await prepareInspector(page, true)
    const calls = recordPayloadCalls(page)
    const token = TOKEN
    const consoleText: string[] = []
    page.on('console', message => consoleText.push(message.text()))
    await allowCsrf(page)
    await page.route('**/api/root/payload-grants', route => route.fulfill(grantIssued(token)))
    let sentHeader: string | undefined
    await page.route('**/api/organizations/A/requests/r1?scope=payload.read_originals&row_key=17', route => {
      sentHeader = route.request().headers()['x-request-payload-grant']
      return route.fulfill({ status: 403, json: { error: RETENTION_DISABLED } })
    })
    await openInspector(page)
    const exchange = page.getByTestId('request-exchange')
    await exchange.getByRole('button').click()
    const notice = exchange.getByRole('alert')
    await expect(notice).toHaveText(RETENTION_COPY)
    await expect(exchange).not.toContainText('API error')
    // The grant went only into the redemption header; one attempt, no retry.
    assert.equal(sentHeader, token)
    assert.deepEqual(calls, [META_READ, GRANT_ISSUE, SCOPED_READ])
    await expect(exchange.locator('dl')).toHaveCount(0)
    await expect(page.getByTestId('upstream-request-body')).toHaveCount(0)
    const exposed = await page.evaluate((secret: string) => [
      document.documentElement.outerHTML, location.href,
      ...[localStorage, sessionStorage].map(store => JSON.stringify(store)),
    ].filter(text => text.includes(secret)), token)
    assert.deepEqual(exposed, [], 'the grant token must stay out of the page, URL and browser storage')
    assert.deepEqual(consoleText.filter(text => text.includes(token)), [])
    // Only the stored originals are withheld; the processed answer stays visible.
    await expect(page.getByRole('dialog')).toContainText('served answer')
    await expect(page.getByRole('dialog')).toContainText('Model answer (served)')
    await expect(page.getByRole('dialog')).not.toContainText('question one')
  })

  for (const refusal of REFUSALS) {
    test(`a refusal for a row without a processed snapshot (${refusal.name}) shows no manufactured or raw body`, async t => {
      const page = await browser.newPage()
      t.after(() => page.close())
      await prepareInspector(page, true, bareRow)
      const calls = recordPayloadCalls(page)
      await allowCsrf(page)
      await page.route('**/api/root/payload-grants', route => route.fulfill(refusal.issue))
      await page.route('**/api/organizations/A/requests/r1?scope=payload.read_originals&row_key=17', route => {
        assert.equal(route.request().headers()['x-request-payload-grant'], TOKEN)
        return route.fulfill({ status: 403, json: { error: RETENTION_DISABLED } })
      })
      await openInspector(page)
      const drawer = page.getByRole('dialog')
      const exchange = page.getByTestId('request-exchange')
      await exchange.getByRole('button').click()
      await expect(exchange.getByRole('alert')).toHaveText(refusal.copy)
      await expect(exchange).not.toContainText('API error')
      assert.deepEqual(calls, refusal.reads)
      await expect(exchange.locator('dl')).toHaveCount(0)
      await expect(page.getByTestId('upstream-request-body')).toHaveCount(0)
      // No body is invented for the missing snapshot, and no raw original leaks.
      await expect(drawer).toContainText('No stored snapshot')
      await expect(drawer).not.toContainText('Model answer (served)')
      await expect(drawer).not.toContainText('recorded-call')
      await expect(drawer).not.toContainText('question one')
      await expect(drawer).not.toContainText('raw response')
    })
  }

  test('a disclosed body is discarded on a row switch and a refused sibling never shows it', async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    await prepareInspector(page, true)
    await page.route('**/requests/r1?row_key=18', route => route.fulfill({ json: detail }))
    const calls = recordPayloadCalls(page)
    await allowCsrf(page)
    // A second stored row starts carrying the correlation after the first disclosure.
    let carriers = 1
    await page.route('**/api/root/payload-grants', route => {
      if (carriers > 1) return route.fulfill({ status: 409, json: { error: AMBIGUOUS } })
      return route.fulfill(grantIssued(TOKEN))
    })
    await page.route('**/api/organizations/A/requests/r1?scope=payload.read_originals&row_key=17', route => {
      assert.equal(route.request().headers()['x-request-payload-grant'], TOKEN)
      return route.fulfill({ json: { ...detail, upstream_request: original, upstream_response: 'raw response' } })
    })
    await openInspector(page)
    const exchange = page.getByTestId('request-exchange')
    await exchange.getByRole('button').click()
    await expect(exchange.getByTestId('upstream-request-body')).toHaveText(JSON.stringify(original))
    carriers = 2
    await page.evaluate(() => { location.hash = '#requests-explorer?org=A&inspect=request:r1&row_key=18' })
    await expect(page.locator('body')).not.toContainText('question two')
    await expect(exchange).toBeVisible()
    await expect(exchange).not.toContainText('question two')
    await expect(exchange.locator('dl')).toHaveCount(0)
    await exchange.getByRole('button').click()
    await expect(exchange.getByRole('alert')).toHaveText(AMBIGUOUS_COPY)
    await expect(page.getByTestId('request-exchange')).not.toContainText('question two')
    await expect(exchange.locator('dl')).toHaveCount(0)
    assert.deepEqual(calls, [
      META_READ, GRANT_ISSUE, SCOPED_READ,
      'GET /api/organizations/A/requests/r1?row_key=18', GRANT_ISSUE,
    ])
  })

  // A malformed 2xx body: Chromium's parse error quotes about ten characters
  // around the offending token, so a ten-character canary placed exactly on
  // it would surface verbatim in any error text the inspector echoed.
  const CANARY = 'Canary9d41'
  const malformed = (field: string) => ({
    status: 200, contentType: 'application/json', body: `{"${field}":${CANARY}}`,
  })
  const MALFORMED_ANSWERS = [
    { name: 'scoped read', field: 'upstream_request' },
    { name: 'grant issuance', field: 'payload_grant' },
  ]
  for (const part of MALFORMED_ANSWERS) {
    const issuanceFails = part.field === 'payload_grant'
    test(`a malformed ${part.name} response shows fixed copy and quotes none of its text`, async t => {
      const page = await browser.newPage()
      t.after(() => page.close())
      const consoleText: string[] = []
      page.on('console', message => consoleText.push(message.text()))
      const calls = recordPayloadCalls(page)
      await prepareInspector(page, true)
      await allowCsrf(page)
      await page.route(GRANT_URL, route => route.fulfill(issuanceFails ? malformed(part.field) : grantIssued(TOKEN)))
      if (!issuanceFails) await page.route(SCOPED_URL, route => route.fulfill(malformed(part.field)))
      await openInspector(page)
      const exchange = page.getByTestId('request-exchange')
      await exchange.getByRole('button').click()
      await expect(exchange.getByRole('alert')).toHaveText(FAILED_COPY)
      await expect(exchange.locator('dl')).toHaveCount(0)
      assert.deepEqual(calls, issuanceFails ? [META_READ, GRANT_ISSUE] : [META_READ, GRANT_ISSUE, SCOPED_READ])
      assert.deepEqual(await leaked(page, CANARY), [], 'response text must never reach a surface the operator reads')
      assert.deepEqual(consoleText.filter(text => text.includes(CANARY)), [], 'response text must never reach the console')
    })
  }

  // A malformed success is unavailable, not evidence that the selected row is missing.
  const OUTSIDE_THE_SHAPE = [
    { name: 'a null timestamp', row: { ...detail, created_at: null } },
    { name: 'a missing timestamp', row: { ...bareRow, created_at: undefined } },
    { name: 'a string status code', row: { ...detail, status_code: '200' } },
    { name: 'a pipeline label whose value is not text', row: { ...detail, labels: { 'ci.pipeline_url': 1 } } },
    { name: 'a tool list that is not a list', row: { ...detail, tool_call_invocations: 'none' } },
    { name: 'a scalar body', row: 'row' },
  ]
  for (const outside of OUTSIDE_THE_SHAPE) {
    test(`a detail answer outside its documented shape (${outside.name}) is unavailable, never missing`, async t => {
      const page = await browser.newPage()
      t.after(() => page.close())
      const pageErrors: string[] = []
      page.on('pageerror', error => pageErrors.push(String(error)))
      await prepareInspector(page, true, outside.row)
      await page.route('**/api/organizations/A/policy-decisions?*', route => route.fulfill({
        json: decisionPage([decision('malformed-detail-independent-decision')]),
      }))
      await openInspector(page)
      const drawer = page.getByRole('dialog')
      await expect(drawer).toContainText(DETAIL_UNAVAILABLE_TITLE)
      await expect(drawer).toContainText(DETAIL_UNAVAILABLE_COPY)
      await expect(drawer).not.toContainText(MISSING_ROW_TITLE)
      await expect(drawer).not.toContainText('recorded-call')
      await expect(drawer).not.toContainText('served answer')
      await expect(drawer.getByTestId('request-exchange')).toHaveCount(0)
      const preview = page.getByTestId('inspector-policy-decisions')
      await expect(preview).toContainText('malformed-detail-independent-decision @v3')
      await expect(preview.getByTestId('inspector-decision-row')).toHaveCount(1)
      assert.deepEqual(pageErrors, [], 'a malformed answer must not throw inside the page')
    })
  }

  // A stored scalar sample is a fact: the inspector shows the JSON text it
  // holds, where an empty sample says that none was captured.
  test('a stored scalar sample renders as its JSON text and an absent one as not captured', async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    await prepareInspector(page, false, { ...bareRow, upstream_request: 0, upstream_response: false, response: 42 })
    await openInspector(page)
    const fields = page.getByRole('dialog').locator('dl').first()
    const value = (label: string) => fields.locator('dt', { hasText: label }).locator('xpath=following-sibling::dd[1]')
    await expect(value('Sent to model (actual)')).toHaveText('0')
    await expect(value('Model response (truncated)')).toHaveText('false')
    await expect(value('Stored request snapshot (prompt redacted)')).toHaveText('42')
  })

  // Sent blank, a grant would reach the server as "no grant" and be answered
  // by the ordinary un-audited detail read: that read must never be issued.
  test('an issued grant that is empty stops before the scoped read', async t => {
    const page = await browser.newPage()
    t.after(() => page.close())
    const calls = recordPayloadCalls(page)
    await prepareInspector(page, true)
    await allowCsrf(page)
    await page.route(GRANT_URL, route => route.fulfill(grantIssued('')))
    await page.route(SCOPED_URL, route => route.fulfill({ json: { ...detail, upstream_request: original } }))
    await openInspector(page)
    const exchange = page.getByTestId('request-exchange')
    await exchange.getByRole('button').click()
    await expect(exchange.getByRole('alert')).toHaveText(FAILED_COPY)
    assert.deepEqual(calls, [META_READ, GRANT_ISSUE])
    await expect(exchange.locator('dl')).toHaveCount(0)
    await expect(page.getByTestId('upstream-request-body')).toHaveCount(0)
    await expect(page.getByRole('dialog')).not.toContainText('question one')
  })

  // The stored snapshot is never presented as the served answer, and a
  // partial or truncated capture keeps saying so.
  const SNAPSHOT = 'legacy-snapshot-is-not-the-served-answer'
  const ANSWER_STATES = [
    { name: 'partial and truncated', view: { status: 'partial', reason: 'capture_limit', truncated: true, content: 'served answer' },
      status: 'Partial capture · capture_limit · truncated at capture limit', text: 'served answer' },
    { name: 'complete', view: { status: 'complete', content: 'served answer' }, status: 'Complete', text: 'served answer' },
    { name: 'an envelope without text', view: { status: 'complete', content: '' }, status: 'Complete', text: '' },
    { name: 'a legacy row without the envelope', view: undefined, status: '', text: '' },
  ]
  for (const state of ANSWER_STATES) {
    test(`the audited exchange keeps the served answer's capture status (${state.name})`, async t => {
      const page = await browser.newPage()
      t.after(() => page.close())
      const envelope = state.view ? { response_view: state.view } : {}
      const calls = await disclose(page, { ...bareRow, ...envelope, response: SNAPSHOT, upstream_request: original })
      const exchange = page.getByTestId('request-exchange')
      await expect(exchange.getByTestId('upstream-request-body')).toHaveText(JSON.stringify(original))
      const content = exchange.getByTestId('exchange-answer-content')
      if (state.view) {
        await expect(exchange.getByTestId('exchange-answer-status')).toHaveText(state.status)
        if (state.text) await expect(content).toHaveText(state.text)
        else await expect(content).toHaveCount(0)
      } else {
        await expect(exchange.getByTestId('exchange-answer-absent')).toHaveText('served answer not recorded (legacy row)')
        await expect(content).toHaveCount(0)
      }
      await expect(exchange).not.toContainText(SNAPSHOT)
      assert.deepEqual(calls, [META_READ, GRANT_ISSUE, SCOPED_READ])
    })
  }
})
