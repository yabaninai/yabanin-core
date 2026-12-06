import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createServer } from 'node:http'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const src = join(dirname(fileURLToPath(import.meta.url)), '..')
const harness = `
import React from 'react'
import { createRoot } from 'react-dom/client'
import ${JSON.stringify(join(src, 'i18n/index.ts'))}
import { analyticsResultDrillYql } from ${JSON.stringify(join(src, 'lib/analyticsDrill.ts'))}
import { rowDrillYql, pointDrillYql } from ${JSON.stringify(join(src, 'lib/analyticsQuery.ts'))}
import { explorerLink } from ${JSON.stringify(join(src, 'lib/explorerLink.ts'))}
const filter = 'status >= 400'
const result = { query: { filter }, columns: [
  { name: 'time', type: 'time' }, { name: 'model', type: 'string' }, { name: 'requests', type: 'number' }
], rows: [['2026-09-02T00:00:00Z', 'model-a', 3]] }
const params = { from: '2026-09-01T00:00:00Z', to: '2026-09-08T00:00:00Z', granularity: 'day' }
const mismatch = new URLSearchParams(location.search).has('mismatch')
const applied = mismatch ? 'status >= 500' : filter
const row = analyticsResultDrillYql(result, applied, rowDrillYql(result, result.rows[0], params))
const point = analyticsResultDrillYql(result, applied, pointDrillYql(result, 'model-a · requests', result.rows[0][0], params, true))
function App() { return <>
  {row && <a data-testid="row" href={explorerLink({org:'org-a', from:params.from, to:params.to, yql:row})}>row</a>}
  {point && <button data-testid="point" onClick={() => { location.hash = explorerLink({org:'org-a', from:params.from, to:params.to, yql:point}) }}>point</button>}
</> }
createRoot(document.getElementById('root')).render(<App />)
`

const mountedPageHarness = `
import React from 'react'
import { createRoot } from 'react-dom/client'
import ${JSON.stringify(join(src, 'i18n/index.ts'))}
import { AnalyticsExplorerPage } from ${JSON.stringify(join(src, 'pages/AnalyticsExplorerPage.tsx'))}
import { useGlobalScope } from ${JSON.stringify(join(src, 'lib/globalScope.ts'))}
const result = {
  query: { metrics: ['requests'], group_by: ['model'], granularity: 'none', from: '2026-09-01T00:00:00Z', to: '2026-09-08T00:00:00Z', tz: '', top: 20, filter: 'status >= 400' },
  source: 'raw', columns: [{name:'model', type:'string'}, {name:'requests', type:'number'}],
  rows: [['model-a', 3]], totals: {requests:3}, coverage: {unpriced_requests:0, unpriced_share:null, legacy_rows:0},
  truncated: false, generated_at: '2026-09-08T00:00:00Z'
}
window.fetch = async (input) => {
  const url = String(input)
  let body = []
  if (url.includes('/analytics/query?')) {
    const q = new URL(url, location.origin).searchParams
    if (q.get('org_id') === 'org-b' || q.get('from') === '2026-09-02T00:00:00Z') { window.__pending = true; return new Promise(() => {}) }
    body = { ...result, query: { ...result.query, filter: location.search.includes('mismatch') ? 'status >= 400' : (q.get('filter') || '') } }
  }
  else if (url.includes('/analytics/savings?')) body = { top_models_by_cost: [] }
  else if (url.includes('/organizations?')) body = { data: [], pagination: {page:1,page_size:20,total:0,total_pages:0} }
  else if (url.includes('/api/me')) body = { id:'user-a', is_root:true, permissions:[] }
  return new Response(JSON.stringify(body), {status:200, headers:{'content-type':'application/json'}})
}
function App() {
  const scope = useGlobalScope()
  window.__scope = { from: scope.from, to: scope.to }
  return <><button data-testid="switch-scope" onClick={() => scope.setOrg('org-b')}>switch</button>
    <button data-testid="switch-window" onClick={() => scope.setRange('2026-09-02T00:00:00Z', '2026-09-08T00:00:00Z')}>window</button><AnalyticsExplorerPage /></>
}
setTimeout(() => createRoot(document.getElementById('root')).render(<App />), location.search.includes('preset') ? 1200 : 0)
`

test('rendered analytics row and point drills retain result filters and scope; stale filters fail closed', async () => {
  const esbuild = await import('esbuild')
  const bundle = await esbuild.build({ stdin: { contents: harness, resolveDir: src, loader: 'tsx' }, bundle: true, write: false, format: 'iife', platform: 'browser' })
  const server = createServer((req, res) => {
    if (req.url?.startsWith('/bundle.js')) { res.setHeader('content-type', 'text/javascript'); res.end(bundle.outputFiles[0].text); return }
    res.setHeader('content-type', 'text/html')
    res.end('<!doctype html><html><body><div id="root"></div><script src="/bundle.js"></script></body></html>')
  })
  await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve))
  const address = server.address()
  assert.ok(address && typeof address !== 'string')
  const { chromium } = await import('@playwright/test')
  const browser = await chromium.launch()
  try {
    const page = await browser.newPage()
    const origin = `http://127.0.0.1:${address.port}`
    await page.goto(origin)
    const href = await page.getByTestId('row').getAttribute('href')
    const row = new URLSearchParams(href!.split('?')[1])
    assert.equal(row.get('org'), 'org-a')
    assert.equal(row.get('from'), '2026-09-01T00:00:00Z')
    assert.equal(row.get('to'), '2026-09-08T00:00:00Z')
    assert.equal(row.get('query'), '(status >= 400) and ((model = model-a AND created >= 2026-09-02T00:00:00Z) AND created < 2026-09-03T00:00:00Z)')
    await page.getByTestId('point').click()
    const point = new URLSearchParams((await page.evaluate(() => location.hash)).split('?')[1])
    assert.equal(point.get('query'), row.get('query'))
    await page.goto(`${origin}/?mismatch=1`)
    assert.equal(await page.getByTestId('row').count(), 0)
    assert.equal(await page.getByTestId('point').count(), 0)
  } finally {
    await browser.close()
    await new Promise<void>((resolve, reject) => server.close(err => err ? reject(err) : resolve()))
  }
})

test('mounted Analytics Explorer wires row and point actions to applied result filters', async () => {
  const esbuild = await import('esbuild')
  const bundle = await esbuild.build({ stdin: { contents: mountedPageHarness, resolveDir: src, loader: 'tsx' }, bundle: true, write: false, format: 'iife', platform: 'browser' })
  const server = createServer((req, res) => {
    if (req.url?.startsWith('/bundle.js')) { res.setHeader('content-type', 'text/javascript'); res.end(bundle.outputFiles[0].text); return }
    res.setHeader('content-type', 'text/html')
    res.end('<!doctype html><html><body><div id="root" style="width:1200px"></div><script src="/bundle.js"></script></body></html>')
  })
  await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve))
  const address = server.address()
  assert.ok(address && typeof address !== 'string')
  const { chromium } = await import('@playwright/test')
  const browser = await chromium.launch()
  try {
    const page = await browser.newPage()
    const origin = `http://127.0.0.1:${address.port}`
    await page.goto(`${origin}/?preset=1#analytics?org=org-a&period=7d&m=requests&g=model&gran=none&chart=bar`)
    const presetLink = page.locator('a[href^="#requests-explorer?"]').first()
    await presetLink.waitFor()
    const presetQuery = new URLSearchParams((await presetLink.getAttribute('href'))!.split('?')[1])
    const presetScope = await page.evaluate(() => (window as unknown as { __scope: { from: string; to: string } }).__scope)
    assert.equal(presetQuery.get('from'), presetScope.from)
    assert.equal(presetQuery.get('to'), presetScope.to)
    const scope = '#analytics?org=org-a&from=2026-09-01T00%3A00%3A00Z&to=2026-09-08T00%3A00%3A00Z&m=requests&g=model&gran=none&chart=bar&f=status%20%3E%3D%20400'
    await page.goto(`${origin}/${scope}`)
    const rowLink = page.locator('a[href^="#requests-explorer?"]').first()
    await rowLink.waitFor()
    const rowQuery = new URLSearchParams((await rowLink.getAttribute('href'))!.split('?')[1])
    assert.equal(rowQuery.get('org'), 'org-a')
    assert.equal(rowQuery.get('from'), '2026-09-01T00:00:00Z')
    assert.equal(rowQuery.get('to'), '2026-09-08T00:00:00Z')
    assert.equal(rowQuery.get('query'), '(status >= 400) and ((model = model-a AND created >= 2026-09-01T00:00:00Z) AND created < 2026-09-08T00:00:00Z)')
    await page.locator('.recharts-bar-rectangle path').first().click()
    const pointQuery = new URLSearchParams((await page.evaluate(() => location.hash)).split('?')[1])
    assert.equal(pointQuery.get('query'), rowQuery.get('query'))
    assert.equal(pointQuery.get('org'), 'org-a')
    assert.equal(pointQuery.get('from'), '2026-09-01T00:00:00Z')
    assert.equal(pointQuery.get('to'), '2026-09-08T00:00:00Z')

    await page.goto(`${origin}/${scope}`)
    await page.locator('a[href^="#requests-explorer?"]').first().waitFor()
    await page.getByTestId('switch-scope').click()
    await page.waitForFunction(() => (window as unknown as { __pending?: boolean }).__pending === true)
    assert.equal(await page.locator('a[href^="#requests-explorer?"]').count(), 0)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.match(await page.evaluate(() => location.hash), /^#analytics\?/)

    await page.goto(`${origin}/?window=1${scope}`)
    await page.locator('a[href^="#requests-explorer?"]').first().waitFor()
    await page.getByTestId('switch-window').click()
    await page.waitForFunction(() => (window as unknown as { __pending?: boolean }).__pending === true)
    assert.equal(await page.locator('a[href^="#requests-explorer?"]').count(), 0)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.match(await page.evaluate(() => location.hash), /^#analytics\?/)

    const orFilter = 'status >= 400 or model = other'
    await page.goto(`${origin}/?or=1${scope.replace('status%20%3E%3D%20400', encodeURIComponent(orFilter))}`)
    const orLink = page.locator('a[href^="#requests-explorer?"]').first()
    await orLink.waitFor()
    const orQuery = new URLSearchParams((await orLink.getAttribute('href'))!.split('?')[1])
    assert.equal(orQuery.get('org'), 'org-a')
    assert.equal(orQuery.get('from'), '2026-09-01T00:00:00Z')
    assert.equal(orQuery.get('to'), '2026-09-08T00:00:00Z')
    assert.equal(orQuery.get('query'), '(status >= 400 OR model = other) and ((model = model-a AND created >= 2026-09-01T00:00:00Z) AND created < 2026-09-08T00:00:00Z)')

    const longFilter = `label.issue = ${'a'.repeat(1950)}`
    await page.goto(`${origin}/?long=1${scope.replace('status%20%3E%3D%20400', encodeURIComponent(longFilter))}`)
    await page.locator('.recharts-bar-rectangle path').first().waitFor()
    assert.equal(await page.locator('a[href^="#requests-explorer?"]').count(), 0)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.match(await page.evaluate(() => location.hash), /^#analytics\?/)

    await page.goto(`${origin}/?mismatch=1#analytics?org=org-a&from=2026-09-01T00%3A00%3A00Z&to=2026-09-08T00%3A00%3A00Z&m=requests&g=model&gran=none&chart=bar&f=status%20%3E%3D%20500`)
    await page.locator('.recharts-bar-rectangle path').first().waitFor()
    assert.equal(await page.locator('a[href^="#requests-explorer?"]').count(), 0)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.match(await page.evaluate(() => location.hash), /^#analytics\?/)
  } finally {
    await browser.close()
    await new Promise<void>((resolve, reject) => server.close(err => err ? reject(err) : resolve()))
  }
})
