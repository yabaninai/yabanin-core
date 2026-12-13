import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createServer } from 'node:http'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const src = join(dirname(fileURLToPath(import.meta.url)), '..')
const winFrom = '2026-09-01T00:00:00Z'
const winTo = '2026-09-08T00:00:00Z'
const harness = `
import React from 'react'
import { createRoot } from 'react-dom/client'
import ${JSON.stringify(join(src, 'i18n/index.ts'))}
import { BoardPanelCard } from ${JSON.stringify(join(src, 'components/astra/BoardPanelCard.tsx'))}
import { bindPanelResult, drillPanelPoint, panelDrillReady } from ${JSON.stringify(join(src, 'lib/boardPanels.ts'))}
import { resolveBoard, explorerHash } from ${JSON.stringify(join(src, 'lib/boards.ts'))}
const win = { from: '2026-09-01T00:00:00Z', to: '2026-09-08T00:00:00Z' }
const resolved = resolveBoard('reliability', ['git.repo'], { team: '', repo: 'a "quoted" repo', issue: '' })[0]
const panel = { id: 'test', titleKey: 'analytics.title', hidden: false, slower: false, query: {
  metrics: ['requests'], groupBy: ['label:issue', 'model'], granularity: 'none', filter: resolved.query.filter, top: 20, chart: 'bar'
} }
const result = { query: { filter: resolved.query.filter }, source: 'raw', columns: [
  { name: 'label:issue', type: 'string' }, { name: 'model', type: 'string' }, { name: 'requests', type: 'number' }
], rows: [['PAY / 1', 'gpt', 3]], totals: { requests: 3 }, coverage: {}, truncated: false }
if (new URLSearchParams(location.search).has('collision')) result.rows.push(['PAY', '1 / gpt', 2])
if (new URLSearchParams(location.search).has('bad')) result.rows[0][1] = \`both ' and "\`
if (new URLSearchParams(location.search).has('unsupported')) result.query.filter = 'team = team-a'
if (new URLSearchParams(location.search).has('overflow')) result.query.filter = 'label.git.repo = ' + 'a'.repeat(1950)
if (new URLSearchParams(location.search).has('unfiltered')) result.query.filter = ''
if (new URLSearchParams(location.search).has('or')) result.query.filter = 'status >= 400 or model = other'
if (new URLSearchParams(location.search).has('unsupported') || new URLSearchParams(location.search).has('overflow') || new URLSearchParams(location.search).has('unfiltered') || new URLSearchParams(location.search).has('or')) panel.query.filter = result.query.filter
if (new URLSearchParams(location.search).has('missing')) delete result.query.filter
bindPanelResult(result, { org: 'org-a', ...win, filter: panel.query.filter }, panel)
function App() {
  const [scope, setScope] = React.useState({ org: 'org-a', ...win })
  const ready = panelDrillReady(panel, result, { ...scope, filter: panel.query.filter })
  return <><button data-testid="switch" onClick={() => setScope({ org: 'org-b', ...win })}>switch</button>
  <BoardPanelCard panel={panel} result={result}
    explorerHref={ready ? explorerHash(scope.org, win.from, win.to, panel, { extraFilter: resolved.query.filter }) : undefined} metricFmt={{locale:'en', currency:'USD'}}
    onPointClick={drillPanelPoint(panel, result, scope.org, win)} /></>
}
createRoot(document.getElementById('root')).render(<App />)
`

const mountedBoard = `
import React from 'react'
import { createRoot } from 'react-dom/client'
import ${JSON.stringify(join(src, 'i18n/index.ts'))}
import { DashboardsPage } from ${JSON.stringify(join(src, 'pages/DashboardsPage.tsx'))}
import { AnalyticsExplorerPage } from ${JSON.stringify(join(src, 'pages/AnalyticsExplorerPage.tsx'))}
import { useGlobalScope } from ${JSON.stringify(join(src, 'lib/globalScope.ts'))}
window.__queries = []
window.fetch = async input => {
  const url = new URL(String(input), location.origin)
  let body = []
  if (url.pathname.endsWith('/analytics/query')) {
    const q = url.searchParams
    window.__queries.push({ page: location.hash.split('?')[0], query: url.searchParams.toString() })
    if (q.get('org_id') === 'org-b' || q.get('from') === '2026-09-02T00:00:00Z') { window.__pending = true; return new Promise(() => {}) }
    body = { query: { metrics: ['cost_usd'], group_by: ['agent'], granularity: 'none', from:q.get('from'), to:q.get('to'), tz:'', top:20, filter:q.get('filter') || '' },
      source:'raw', columns:[{name:'agent',type:'string'},{name:'cost_usd',type:'number'}], rows:[['agent-a', 3]], totals:{cost_usd:3},
      coverage:{unpriced_requests:0,unpriced_share:null,legacy_rows:0}, truncated:false, generated_at:'2026-09-08T00:00:00Z' }
    if (q.get('granularity') === 'day' && !q.get('group_by')) {
      body.columns = [{name:'bucket',type:'time'}, {name:'cost_usd',type:'number'}]
      body.rows = [['2026-09-03T00:00:00Z', 3], ['2026-09-04T00:00:00Z', 4]]
    }
  } else if (url.pathname.endsWith('/analytics/label-keys')) body = [{key:'ci.system'}]
  else if (url.pathname.includes('/organizations/')) body = { id:'org-a', issue_url_template:'' }
  else if (url.pathname.endsWith('/me')) body = { id:'root', is_root:true, permissions:[] }
  return new Response(JSON.stringify(body), {status:200,headers:{'content-type':'application/json'}})
}
function App() {
  const scope = useGlobalScope()
  const [hash, setHash] = React.useState(location.hash)
  React.useEffect(() => { const update = () => setHash(location.hash); window.addEventListener('hashchange', update); return () => window.removeEventListener('hashchange', update) }, [])
  return <><button data-testid="switch-scope" onClick={() => scope.setOrg('org-b')}>switch</button>
    <button data-testid="switch-window" onClick={() => scope.setRange('2026-09-02T00:00:00Z', '2026-09-08T00:00:00Z')}>window</button>{hash.startsWith('#analytics?') ? <AnalyticsExplorerPage /> : <DashboardsPage />}</>
}
createRoot(document.getElementById('root')).render(<App />)
`

test('rendered board bar preserves its source tuple and refuses collisions', async () => {
  const esbuild = await import('esbuild')
  const bundle = await esbuild.build({ stdin: { contents: harness, resolveDir: src, loader: 'tsx' }, bundle: true, write: false, format: 'iife', platform: 'browser' })
  const server = createServer((req, res) => {
    if (req.url?.startsWith('/bundle.js')) { res.setHeader('content-type', 'text/javascript'); res.end(bundle.outputFiles[0].text); return }
    res.setHeader('content-type', 'text/html')
    res.end('<!doctype html><html><body><div id="root" style="width:1000px"></div><script src="/bundle.js"></script></body></html>')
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
    const href = await page.locator('a[href^="#analytics?"]').getAttribute('href')
    assert.equal(new URLSearchParams(href!.split('?')[1]).get('f'), `label.git.repo = 'a "quoted" repo'`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    const hash = await page.evaluate(() => location.hash)
    const query = new URLSearchParams(hash.split('?')[1])
    assert.equal(query.get('org'), 'org-a')
    assert.equal(query.get('query'), `(label.git.repo = 'a "quoted" repo') and (((label.issue = "PAY / 1" AND model = gpt) AND created >= 2026-09-01T00:00:00Z) AND created < 2026-09-08T00:00:00Z)`)
    assert.equal(query.get('from'), winFrom)
    assert.equal(query.get('to'), winTo)
    await page.goto(`${origin}/?collision=1`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.equal(await page.evaluate(() => location.hash), '')
    await page.goto(`${origin}/?bad=1`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.equal(await page.evaluate(() => location.hash), '')
    await page.goto(`${origin}/?unsupported=1`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.equal(await page.evaluate(() => location.hash), '')
    await page.goto(`${origin}/?overflow=1`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.equal(await page.evaluate(() => location.hash), '')
    await page.goto(`${origin}/?missing=1`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.equal(await page.evaluate(() => location.hash), '')
    await page.goto(`${origin}/?unfiltered=1`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.match(await page.evaluate(() => location.hash), /^#requests-explorer\?/)
    await page.goto(`${origin}/?or=1`)
    await page.locator('.recharts-bar-rectangle path').first().click()
    const orQuery = new URLSearchParams((await page.evaluate(() => location.hash)).split('?')[1])
    assert.equal(orQuery.get('org'), 'org-a')
    assert.equal(orQuery.get('from'), winFrom)
    assert.equal(orQuery.get('to'), winTo)
    assert.equal(orQuery.get('query'), '(status >= 400 OR model = other) and (((label.issue = "PAY / 1" AND model = gpt) AND created >= 2026-09-01T00:00:00Z) AND created < 2026-09-08T00:00:00Z)')
    await page.goto(origin)
    await page.getByTestId('switch').click()
    assert.equal(await page.locator('a[href^="#analytics?"]').count(), 0)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.equal(await page.evaluate(() => location.hash), '')
  } finally {
    await browser.close()
    await new Promise<void>((resolve, reject) => server.close(err => err ? reject(err) : resolve()))
  }
})

test('mounted dashboard disables retained panel drills during same-filter organization switch', async () => {
  const esbuild = await import('esbuild')
  const bundle = await esbuild.build({ stdin: { contents: mountedBoard, resolveDir: src, loader: 'tsx' }, bundle: true, write: false, format: 'iife', platform: 'browser' })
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
    const scope = '#dashboards?board=budgets&org=org-a&from=2026-09-01T00%3A00%3A00Z&to=2026-09-08T00%3A00%3A00Z&f=label.git.repo%20%3D%20repo-a'
    await page.goto(`http://127.0.0.1:${address.port}/${scope}`)
    const chart = page.locator('.recharts-bar-rectangle path').first()
    await chart.waitFor()
    await chart.click()
    const query = new URLSearchParams((await page.evaluate(() => location.hash)).split('?')[1])
    assert.equal(query.get('org'), 'org-a')
    assert.equal(query.get('from'), winFrom)
    assert.equal(query.get('to'), winTo)
    assert.equal(query.get('query'), '(label.git.repo = repo-a) and ((agent = agent-a AND created >= 2026-09-01T00:00:00Z) AND created < 2026-09-08T00:00:00Z)')
    await page.goto(`http://127.0.0.1:${address.port}/?switch=1${scope}`)
    await page.locator('.recharts-bar-rectangle path').first().waitFor()
    await page.getByTestId('switch-scope').click()
    await page.waitForFunction(() => (window as unknown as { __pending?: boolean }).__pending === true)
    assert.equal(await page.locator('a[href^="#analytics?"]').count(), 0)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.match(await page.evaluate(() => location.hash), /^#dashboards\?/)
    await page.goto(`http://127.0.0.1:${address.port}/?window=1${scope}`)
    await page.locator('.recharts-bar-rectangle path').first().waitFor()
    await page.getByTestId('switch-window').click()
    await page.waitForFunction(() => (window as unknown as { __pending?: boolean }).__pending === true)
    assert.equal(await page.locator('a[href^="#analytics?"]').count(), 0)
    await page.locator('.recharts-bar-rectangle path').first().click()
    assert.match(await page.evaluate(() => location.hash), /^#dashboards\?/)
    const global = `label.issue = "${'é'.repeat(982)}a" OR label.issue = z`
    assert.equal(Buffer.byteLength(global), 2000)
    const boardHash = `#dashboards?board=budgets&org=org-a&from=${encodeURIComponent(winFrom)}&to=${encodeURIComponent(winTo)}&f=`
    const boardOrigin = `http://127.0.0.1:${address.port}/`
    await page.goto(`${boardOrigin}?boundary=1${boardHash}${encodeURIComponent(global)}`)
    const analytics = page.locator('a[href^="#analytics?"]').first()
    await analytics.waitFor()
    assert.equal(new URLSearchParams((await analytics.getAttribute('href'))!.split('?')[1]).get('f'), global)
    const over = global.replace('a" OR', 'aa" OR')
    assert.equal(Buffer.byteLength(over), 2001)
    await page.goto(`${boardOrigin}?boundary=2${boardHash}${encodeURIComponent(over)}`)
    await page.getByText(/invalid_filter/).first().waitFor()
    assert.equal(await page.locator('.recharts-bar-rectangle path').count(), 0)
    assert.equal(await page.evaluate(() => (window as unknown as { __queries: unknown[] }).__queries.length), 0)
    assert.equal(await page.locator('a[href^="#analytics?"]').count(), 0)
    await page.goto(`${boardOrigin}?boundary=3${boardHash}${encodeURIComponent(global)}`)
    await page.locator('a[href^="#analytics?"]').first().waitFor()
    for (const filter of ['label.git.repo = repo-a', 'label.git.repo = repo-a OR label.issue = issue-b']) {
      await page.goto(`${boardOrigin}?parity=${encodeURIComponent(filter)}${boardHash}${encodeURIComponent(filter)}`)
      const link = page.locator('a[href^="#analytics?"]').last()
      await link.waitFor()
      const captures = () => page.evaluate(() => (window as unknown as { __queries: { page: string; query: string }[] }).__queries)
      const boardQueries = (await captures()).filter(q => q.page === '#dashboards').map(q => new URLSearchParams(q.query))
      assert.ok(boardQueries.length >= 2)
      assert.deepEqual(new Set(boardQueries.map(q => q.get('group_by'))), new Set(['team', 'agent']))
      for (const q of boardQueries) assert.equal(q.get('filter'), filter)
      if (filter.includes(' OR ')) {
        await page.locator('.recharts-bar-rectangle path').first().click()
        const point = new URLSearchParams((await page.evaluate(() => location.hash)).split('?')[1])
        assert.equal(point.get('query'), '(label.git.repo = repo-a OR label.issue = issue-b) and ((agent = agent-a AND created >= 2026-09-01T00:00:00Z) AND created < 2026-09-08T00:00:00Z)')
        await page.goto(`${boardOrigin}?parity=return${boardHash}${encodeURIComponent(filter)}`)
        await link.waitFor()
      }
      await link.click()
      await page.waitForFunction(() => (window as unknown as { __queries: { page: string }[] }).__queries.some(q => q.page === '#analytics'))
      const dest = (await captures()).find(q => q.page === '#analytics')!
      assert.equal(new URLSearchParams(dest.query).get('filter'), filter)
    }
    await page.goto(`${boardOrigin}?unsupported=1${boardHash}${encodeURIComponent('team = team-a')}`)
    await page.getByText(/invalid_filter/).first().waitFor()
    assert.equal(await page.evaluate(() => (window as unknown as { __queries: unknown[] }).__queries.length), 0)
    assert.equal(await page.locator('.recharts-bar-rectangle path, a[href^="#analytics?"]').count(), 0)
    for (const filter of [`label.${'a'.repeat(64)} = x`, 'created >= -24h', 'created_at < "now"']) {
      await page.goto(`${boardOrigin}?refuse=${encodeURIComponent(filter)}${boardHash}${encodeURIComponent(filter)}`)
      await page.getByText(/invalid_filter/).first().waitFor()
      assert.equal(await page.evaluate(() => (window as unknown as { __queries: unknown[] }).__queries.length), 0)
      assert.equal(await page.locator('a[href^="#analytics?"]').count(), 0)
    }
    for (const filter of [`label.${'a'.repeat(63)} = x`, 'model = "-24h"', 'created >= 2026-09-01T00:00:00Z']) {
      await page.goto(`${boardOrigin}?valid=${encodeURIComponent(filter)}${boardHash}${encodeURIComponent(filter)}`)
      await page.locator('a[href^="#analytics?"]').first().waitFor()
      assert.ok((await page.evaluate(() => (window as unknown as { __queries: unknown[] }).__queries.length)) > 0)
    }
    const ciFilter = 'label.git.repo = repo-a OR label.issue = issue-b'
    const ciHash = boardHash.replace('board=budgets', 'board=ci') + encodeURIComponent(ciFilter)
    const ciRequest = '(label.ci.system is not empty) and (label.git.repo = repo-a OR label.issue = issue-b)'
    const ciExpected = 'label.ci.system is not empty AND (label.git.repo = repo-a OR label.issue = issue-b)'
    await page.goto(`${boardOrigin}?ci=1${ciHash}`)
    const ciLink = page.locator('a[href^="#analytics?"]').first()
    await ciLink.waitFor()
    assert.equal(new URLSearchParams((await ciLink.getAttribute('href'))!.split('?')[1]).get('f'), ciExpected)
    const ciQueries = await page.evaluate(() => (window as unknown as { __queries: { query: string }[] }).__queries)
    assert.ok(ciQueries.some(q => new URLSearchParams(q.query).get('filter') === ciRequest))
    await page.locator('.recharts-bar-rectangle path').first().click()
    const ciPoint = new URLSearchParams((await page.evaluate(() => location.hash)).split('?')[1])
    assert.equal(ciPoint.get('query'), `(${ciExpected}) and (created >= 2026-09-03T00:00:00Z AND created < 2026-09-04T00:00:00Z)`)
    await page.goto(`${boardOrigin}?ci=return${ciHash}`)
    await ciLink.click()
    await page.waitForFunction(() => (window as unknown as { __queries: { page: string }[] }).__queries.some(q => q.page === '#analytics'))
    const ciDestination = await page.evaluate(() => (window as unknown as { __queries: { page: string; query: string }[] }).__queries.find(q => q.page === '#analytics')!)
    assert.equal(new URLSearchParams(ciDestination.query).get('filter'), ciExpected)
  } finally {
    await browser.close()
    await new Promise<void>((resolve, reject) => server.close(err => err ? reject(err) : resolve()))
  }
})
